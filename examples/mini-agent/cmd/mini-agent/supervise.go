package main

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"syscall"
	"time"

	"github.com/zydo/subactl/examples/mini-agent/scenarios"
	"github.com/zydo/subactl/examples/mini-agent/scope"
)

// The baselines between "without" (no limits at all) and "with"
// (subactl). Each child agent is run under a small supervisor, the outer
// mini-agent, the way a harness without subactl would do it at its best:
//
//   - cap: at most MINI_AGENT_CAP of the lead's children at once (default
//     4), each in a process group of its own. The cap is on the lead's
//     children only: a worker waiting for its own fixer must not hold the
//     slot that fixer waits for. When a child ends, or is killed, the
//     supervisor kills its process group and the process group of every
//     command its bash tool ran. What left those groups (setsid, a daemon)
//     is not found.
//   - scope: each child in a cgroup of its own (package scope), with the
//     scenario's fixed envelope for its kind as memory.max, as
//     "systemd-run --scope -p MemoryMax=..." gives it, and no admission:
//     as many children at once as the planner starts. A child's cgroup is
//     inside the cgroup of the agent that started it, so a worker's limit
//     holds its fixers, as a lease holds its children. When the child
//     ends the supervisor kills its cgroup, as stopping the scope would.
//   - capscope: both, the strongest harness without subactl: scope's
//     nested cgroups, and cap's slots, MINI_AGENT_CAP of them (default 3,
//     the 12GiB chamber over the 3.5GiB worker envelope). The cgroup is
//     what is killed, so what left the process groups goes too. What it
//     lacks next to subactl is the ledger: a static cap instead of
//     admission by memory, and no capacity tracking or safety net.
const (
	envCap       = "MINI_AGENT_CAP"
	envScopeBase = "MINI_AGENT_SCOPE_BASE"
	// envPgids names the file where a supervised child records the process
	// group of every bash command it runs, for its supervisor to kill.
	envPgids = "MINI_AGENT_PGIDS"
)

// agentOOMScoreAdj is what subactl's shim gives every agent: above a
// process the user started, so that an OOM kill takes an agent first.
const agentOOMScoreAdj = "200"

// agentOOMScore gives this process, and so every process it starts, the
// agents' oom_score_adj. Where there is no such file (not Linux) it does
// nothing; raising one's own score needs no privilege.
func agentOOMScore() {
	if err := os.WriteFile("/proc/self/oom_score_adj", []byte(agentOOMScoreAdj), 0o644); err != nil && !errors.Is(err, os.ErrNotExist) {
		fmt.Fprintf(os.Stderr, "mini-agent: oom_score_adj: %v\n", err)
	}
}

// supervise runs this same mini-agent command as a supervised child and
// returns its exit status.
func supervise(mode string, sc *scenarios.Scenario, self, task, runDir string, depth int) (int, error) {
	if task == "" {
		return 0, errors.New("only a child agent is supervised")
	}
	cmd := exec.Command(self, os.Args[1:]...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	cmd.Env = append(os.Environ(), envWrapped+"=1")
	capped, scoped := mode == "cap" || mode == "capscope", mode == "scope" || mode == "capscope"
	if !capped && !scoped {
		return 0, fmt.Errorf("mode %q is not supervised", mode)
	}
	if capped && holdsSlot(depth) {
		release, err := takeSlot(runDir, defaultCap(mode))
		if err != nil {
			return 0, err
		}
		defer release()
	}
	var cleanup func(*exec.Cmd)
	if scoped {
		// Inside the scope of the agent that starts it, when there is one:
		// a worker's limit holds its fixers, as a lease holds its children.
		parent, err := scope.Parent(os.Getenv(envScopeBase))
		if err != nil {
			return 0, fmt.Errorf("mode %s needs %s: %w", mode, envScopeBase, err)
		}
		dir, err := scope.New(parent, labelOf(task), scopeMemory(sc, task))
		if err != nil {
			return 0, err
		}
		if err := scope.Start(cmd, dir); err != nil {
			return 0, err
		}
		cleanup = func(*exec.Cmd) { scope.Kill(dir) }
	} else {
		pgids, err := os.CreateTemp(runDir, "pgids-")
		if err != nil {
			return 0, err
		}
		pgids.Close()
		defer os.Remove(pgids.Name())
		cmd.Env = append(cmd.Env, envPgids+"="+pgids.Name())
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		cleanup = func(c *exec.Cmd) {
			_ = syscall.Kill(-c.Process.Pid, syscall.SIGKILL)
			for _, pg := range readPgids(pgids.Name()) {
				_ = syscall.Kill(-pg, syscall.SIGKILL)
			}
		}
	}
	if cmd.Process == nil {
		if err := cmd.Start(); err != nil {
			return 0, err
		}
	}
	// A signal to the supervisor is for the child.
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, syscall.SIGTERM, syscall.SIGINT)
	go func() {
		for s := range sigs {
			_ = cmd.Process.Signal(s)
		}
	}()
	err := cmd.Wait()
	signal.Stop(sigs)
	cleanup(cmd)
	var ee *exec.ExitError
	switch {
	case err == nil:
		return 0, nil
	case errors.As(err, &ee):
		if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			return 128 + int(ws.Signal()), nil
		}
		return ee.ExitCode(), nil
	default:
		return 0, err
	}
}

// holdsSlot reports whether a supervised child at depth takes one of the
// run's slots: only the lead's children do.
func holdsSlot(depth int) bool { return depth == 1 }

// defaultCap is the number of slots when MINI_AGENT_CAP does not say.
func defaultCap(mode string) int {
	if mode == "capscope" {
		return 3
	}
	return 4
}

// scopeMemory is the memory.max of a child's cgroup: the scenario's fixed
// envelope for the task's kind, 1GiB for a kind it has none for.
func scopeMemory(sc *scenarios.Scenario, task string) int64 {
	if m := sc.Envelopes[taskKind(task)]; m > 0 {
		return m
	}
	return 1 << 30
}

// takeSlot waits for one of the run's N child slots and holds it until
// release; N is MINI_AGENT_CAP, or def. A slot is a lock on a file, so
// that it is freed when the supervisor dies however it dies.
func takeSlot(runDir string, def int) (release func(), err error) {
	n, _ := strconv.Atoi(os.Getenv(envCap))
	if n <= 0 {
		n = def
	}
	dir := filepath.Join(runDir, "slots")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	for {
		for i := range n {
			f, err := os.OpenFile(filepath.Join(dir, strconv.Itoa(i)), os.O_CREATE|os.O_RDWR, 0o644)
			if err != nil {
				return nil, err
			}
			if syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) == nil {
				return func() { f.Close() }, nil
			}
			f.Close()
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// recordPgid appends a bash command's process group to the file the
// supervisor reads, when there is one.
func recordPgid(pgid int) {
	path := os.Getenv(envPgids)
	if path == "" {
		return
	}
	if f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644); err == nil {
		fmt.Fprintln(f, pgid)
		f.Close()
	}
}

func readPgids(path string) []int {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	var out []int
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if n, err := strconv.Atoi(sc.Text()); err == nil && n > 1 {
			out = append(out, n)
		}
	}
	return out
}
