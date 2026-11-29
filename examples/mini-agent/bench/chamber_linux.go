package bench

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/zydo/subactl/examples/mini-agent/agent"
)

const cgroupRoot = "/sys/fs/cgroup"

// chamber is the outer cgroup of one run:
//
//	<base>/<name>/           memory.max = the chamber size
//	<base>/<name>/agents/    the lead and everything it starts
//	<base>/<name>/external/  the interference process, not an agent
//	<base>/<name>/probe/     the watchdog's liveness probe
type chamber struct {
	dir string
}

func write(path, value string) error {
	return os.WriteFile(path, []byte(value), 0o644)
}

// enable turns on the memory and pids controllers for the children of dir.
func enable(dir string) error {
	return write(filepath.Join(dir, "cgroup.subtree_control"), "+memory +pids")
}

// prepareRoot makes sure children of the cgroup root get the controllers.
// On a host the root cgroup may hold processes and still delegate. Inside a
// container the "root" is an ordinary cgroup, which may not delegate while
// it holds processes, so they are moved to a leaf first.
func prepareRoot() error {
	err := enable(cgroupRoot)
	if err == nil || !errors.Is(err, syscall.EBUSY) {
		return err
	}
	leaf := filepath.Join(cgroupRoot, "bench-init")
	if err := os.MkdirAll(leaf, 0o755); err != nil {
		return err
	}
	// A process that is in the middle of exiting cannot be moved and still
	// counts until it is gone, so this is tried for a few seconds.
	for attempt := 0; ; attempt++ {
		data, rerr := os.ReadFile(filepath.Join(cgroupRoot, "cgroup.procs"))
		if rerr != nil {
			return rerr
		}
		for _, pid := range strings.Fields(string(data)) {
			_ = write(filepath.Join(leaf, "cgroup.procs"), pid) // a pid may have exited
		}
		if err = enable(cgroupRoot); err == nil || !errors.Is(err, syscall.EBUSY) || attempt >= 50 {
			return err
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func newChamber(base, name string, bytes int64) (*chamber, error) {
	if _, err := os.Stat(filepath.Join(cgroupRoot, "cgroup.controllers")); err != nil {
		return nil, fmt.Errorf("cgroup v2 is not mounted at %s: %w", cgroupRoot, err)
	}
	if err := prepareRoot(); err != nil {
		return nil, fmt.Errorf("enable controllers at the cgroup root: %w", err)
	}
	if err := os.MkdirAll(base, 0o755); err != nil {
		return nil, err
	}
	if err := enable(base); err != nil {
		return nil, err
	}
	c := &chamber{dir: filepath.Join(base, name)}
	if err := os.Mkdir(c.dir, 0o755); err != nil {
		return nil, err
	}
	if err := write(filepath.Join(c.dir, "memory.max"), strconv.FormatInt(bytes, 10)); err != nil {
		return nil, err
	}
	// Without swap the cap is a cap on real memory. Not every kernel has
	// the swap controller, so a failure here is not fatal.
	_ = write(filepath.Join(c.dir, "memory.swap.max"), "0")
	if err := enable(c.dir); err != nil {
		return nil, err
	}
	for _, leaf := range []string{"agents", "external", "probe", "holder"} {
		if err := os.Mkdir(filepath.Join(c.dir, leaf), 0o755); err != nil {
			return nil, err
		}
	}
	return c, nil
}

// start runs cmd inside a leaf of the chamber from its first instruction.
func (c *chamber) start(leaf string, cmd *exec.Cmd) error {
	f, err := os.Open(filepath.Join(c.dir, leaf))
	if err != nil {
		return err
	}
	defer f.Close()
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.UseCgroupFD = true
	cmd.SysProcAttr.CgroupFD = int(f.Fd())
	return cmd.Start()
}

func readInt(path string) int64 {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	n, _ := strconv.ParseInt(strings.TrimSpace(string(data)), 10, 64)
	return n
}

// stat reads one key of a flat-keyed cgroup file such as memory.stat.
func stat(path, key string) int64 {
	f, err := os.Open(path)
	if err != nil {
		return 0
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if k, v, ok := strings.Cut(sc.Text(), " "); ok && k == key {
			n, _ := strconv.ParseInt(v, 10, 64)
			return n
		}
	}
	return 0
}

// workingSet is memory.current minus inactive file cache: the design's
// working_set basis.
func workingSet(dir string) int64 {
	return max(readInt(filepath.Join(dir, "memory.current"))-stat(filepath.Join(dir, "memory.stat"), "inactive_file"), 0)
}

func (c *chamber) sample(t time.Duration, agents, mode string) Sample {
	return Sample{
		T:        t.Seconds(),
		WS:       workingSet(c.dir),
		AgentsWS: workingSet(filepath.Join(c.dir, agents)),
		Pids:     readInt(filepath.Join(c.dir, "pids.current")),
		OOMKills: stat(filepath.Join(c.dir, "memory.events"), "oom_kill"),
		// The local file counts only what this cgroup's own limit caused:
		// a lease killed at its own limit inside the chamber is not a hit.
		CapHits: stat(filepath.Join(c.dir, "memory.events.local"), "oom"),
		Workers: c.workers(agents, mode),
	}
}

// workers counts the upgrade workers running in a leaf and below: the
// distinct --task upgrade:... of the mini-agent processes there that run
// as agents. In A2 to A4 a supervisor carries its child's task too, and
// waits with it for a slot; only the child, which runs with
// MINI_AGENT_WRAPPED=1, counts. So do workers under subactl, which run
// with it as well. Group A has no supervisors: every mini-agent counts.
func (c *chamber) workers(leaf string, mode string) *int {
	tasks := map[string]bool{}
	for _, pid := range c.pids(leaf) {
		data, err := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid))
		if err != nil {
			continue
		}
		if mode != "without" {
			env, _ := os.ReadFile(fmt.Sprintf("/proc/%d/environ", pid))
			if !strings.Contains("\x00"+string(env), "\x00MINI_AGENT_WRAPPED=1\x00") {
				continue
			}
		}
		args := strings.Split(strings.TrimRight(string(data), "\x00"), "\x00")
		if len(args) == 0 || filepath.Base(args[0]) != "mini-agent" {
			continue
		}
		for i, a := range args {
			task := ""
			if a == "--task" && i+1 < len(args) {
				task = args[i+1]
			} else if v, ok := strings.CutPrefix(a, "--task="); ok {
				task = v
			}
			if strings.HasPrefix(task, "upgrade:") {
				tasks[task] = true
			}
		}
	}
	n := len(tasks)
	return &n
}

// pids lists every process in a leaf and the cgroups below it.
func (c *chamber) pids(leaf string) []int {
	var out []int
	_ = filepath.WalkDir(filepath.Join(c.dir, leaf), func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.Name() != "cgroup.procs" {
			return nil
		}
		data, _ := os.ReadFile(path)
		for _, f := range strings.Fields(string(data)) {
			if pid, err := strconv.Atoi(f); err == nil {
				out = append(out, pid)
			}
		}
		return nil
	})
	return out
}

// destroy kills everything in the chamber and removes it.
func (c *chamber) destroy() error {
	_ = write(filepath.Join(c.dir, "cgroup.kill"), "1")
	deadline := time.Now().Add(30 * time.Second)
	for readInt(filepath.Join(c.dir, "pids.current")) > 0 && time.Now().Before(deadline) {
		time.Sleep(100 * time.Millisecond)
	}
	// Remove child cgroups deepest first, then the chamber itself.
	var dirs []string
	_ = filepath.WalkDir(c.dir, func(path string, d fs.DirEntry, err error) error {
		if err == nil && d.IsDir() {
			dirs = append(dirs, path)
		}
		return nil
	})
	var last error
	for i := len(dirs) - 1; i >= 0; i-- {
		if err := os.Remove(dirs[i]); err != nil {
			last = err
		}
	}
	return last
}

// terminationCodes counts, from subactld's audit log, the leases that
// ended since a given time, by code.
func terminationCodes(dir string, since time.Time) map[string]int {
	out := map[string]int{}
	files, _ := filepath.Glob(filepath.Join(dir, "*.jsonl"))
	for _, name := range files {
		f, err := os.Open(name)
		if err != nil {
			continue
		}
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 0, 64<<10), 4<<20)
		for sc.Scan() {
			var r struct {
				At          time.Time `json:"at"`
				Type        string    `json:"type"`
				Termination *struct {
					Code int `json:"code"`
				} `json:"termination"`
			}
			if json.Unmarshal(sc.Bytes(), &r) == nil && r.Type == "terminate" && r.Termination != nil && !r.At.Before(since) {
				out[strconv.Itoa(r.Termination.Code)]++
			}
		}
		f.Close()
	}
	return out
}

// warnedBeforeNet compares, in the audit log, the first warning that
// memory is below the reserve line with the first safety-net termination.
func warnedBeforeNet(dir string, since time.Time) *bool {
	var warned, killed time.Time
	files, _ := filepath.Glob(filepath.Join(dir, "*.jsonl"))
	for _, name := range files {
		f, err := os.Open(name)
		if err != nil {
			continue
		}
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 0, 64<<10), 4<<20)
		for sc.Scan() {
			var r struct {
				At    time.Time `json:"at"`
				Type  string    `json:"type"`
				Event *struct {
					Type string         `json:"type"`
					Data map[string]any `json:"data"`
				} `json:"event"`
				Termination *struct {
					Code int `json:"code"`
				} `json:"termination"`
			}
			if json.Unmarshal(sc.Bytes(), &r) != nil || r.At.Before(since) {
				continue
			}
			first := func(t *time.Time) {
				if t.IsZero() || r.At.Before(*t) {
					*t = r.At
				}
			}
			switch {
			case r.Event != nil && r.Event.Type == "CAPACITY_SHRUNK" && r.Event.Data["reason"] == "below_reserve":
				first(&warned)
			case r.Type == "terminate" && r.Termination != nil && r.Termination.Code == 503:
				first(&killed)
			}
		}
		f.Close()
	}
	if killed.IsZero() {
		return nil
	}
	ok := !warned.IsZero() && warned.Before(killed)
	return &ok
}

func cmdline(pid int) string {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid))
	if err != nil {
		return ""
	}
	s := strings.TrimSpace(string(bytes.ReplaceAll(data, []byte{0}, []byte{' '})))
	if len(s) > 120 {
		s = s[:120] + "…"
	}
	return s
}

// Run plays one scenario in a fresh chamber and returns its metrics. It
// must run as root, to create the chamber.
func Run(o Options) (*Summary, error) {
	sc := o.Scenario
	if err := os.MkdirAll(o.OutDir, 0o755); err != nil {
		return nil, err
	}
	runDir := filepath.Join(o.OutDir, "run")
	if err := os.MkdirAll(runDir, 0o755); err != nil {
		return nil, err
	}
	// The lead runs as an ordinary user and must own its run directory.
	if err := os.Chown(runDir, o.UID, o.GID); err != nil {
		return nil, err
	}
	name := fmt.Sprintf("%s-%d-%d", strings.ToLower(o.Group), os.Getpid(), o.RunIndex)
	ch, err := newChamber(o.Base, name, o.ChamberBytes)
	if err != nil {
		return nil, err
	}
	defer ch.destroy() // on early returns; a second call is harmless
	series, err := NewSeriesWriter(filepath.Join(o.OutDir, "series.jsonl"))
	if err != nil {
		return nil, err
	}
	defer series.Close()
	leadLog, err := os.Create(filepath.Join(o.OutDir, "lead.log"))
	if err != nil {
		return nil, err
	}
	defer leadLog.Close()

	cred := &syscall.Credential{Uid: uint32(o.UID), Gid: uint32(o.GID)}
	env := append(os.Environ(), "SUBACTL_EXPERIMENT="+name, "HOME="+o.Home)
	// Without subactl the lead and everything it starts live in one leaf.
	// With it, subactld owns a base cgroup inside the chamber and takes the
	// chamber for the machine; only the lead's holder sits outside the base.
	agents, leadLeaf := "agents", "agents"
	var stopDaemon func()
	if o.Mode == "with" {
		agents, leadLeaf = "subactl", "holder"
		sock := filepath.Join(o.OutDir, "subactl.sock")
		dlog, err := os.Create(filepath.Join(o.OutDir, "subactld.log"))
		if err != nil {
			return nil, err
		}
		defer dlog.Close()
		dargs := []string{"--socket", sock, "--socket-group", o.SocketGroup,
			"--cgroup", filepath.Join(ch.dir, agents), "--capacity-cgroup", ch.dir,
			"--reserve", strconv.FormatInt(o.Reserve, 10), "--state", o.StateDir}
		if o.ShrunkRefuses != "" {
			dargs = append(dargs, "--shrunk-refuses", o.ShrunkRefuses)
		}
		daemon := exec.Command(filepath.Join(o.BinDir, "subactld"), dargs...)
		daemon.Stdout, daemon.Stderr = dlog, dlog
		if err := daemon.Start(); err != nil {
			return nil, fmt.Errorf("start subactld: %w", err)
		}
		// Stopping the daemon reaps every lease; the chamber is removed after.
		stopDaemon = sync.OnceFunc(func() {
			_ = daemon.Process.Signal(syscall.SIGTERM)
			_ = daemon.Wait()
		})
		defer stopDaemon()
		for i := 0; ; i++ {
			if _, err := os.Stat(sock); err == nil {
				break
			}
			if i > 100 {
				return nil, fmt.Errorf("subactld did not come up; see %s", dlog.Name())
			}
			time.Sleep(100 * time.Millisecond)
		}
		adaptive := "0"
		if o.Adaptive {
			adaptive = "1"
		}
		env = append(env, "SUBACTL_SOCK="+sock, "MINI_AGENT_ADAPTIVE="+adaptive, "PATH="+o.BinDir+":"+os.Getenv("PATH"))
		if o.LeadMax {
			// What subactld admits on this chamber, as subactl host says.
			out, err := exec.Command(filepath.Join(o.BinDir, "subactl"), "--socket", sock, "host").Output()
			var h struct {
				EffectiveCapacity int64 `json:"effective_capacity"`
			}
			if err != nil || json.Unmarshal(out, &h) != nil || h.EffectiveCapacity <= 0 {
				return nil, fmt.Errorf("subactl host for the lead's envelope: %v: %s", err, out)
			}
			o.Log("%s run %d: the lead gets subactld's effective capacity, %.2fGiB", o.Group, o.RunIndex, float64(h.EffectiveCapacity)/gib)
			env = append(env, "MINI_AGENT_LEAD_MEMORY="+strconv.FormatInt(h.EffectiveCapacity, 10))
		}
	}
	if o.Cap > 0 {
		env = append(env, "MINI_AGENT_CAP="+strconv.Itoa(o.Cap))
	}
	switch o.Mode {
	case "cap":
		if o.Cap == 0 {
			env = append(env, "MINI_AGENT_CAP=4")
		}
	case "scope", "capscope":
		// A cgroup subtree delegated to the lead's user, as systemd gives
		// one to a user session: the lead in one leaf, a cgroup per worker
		// beside it. Moving a process between them needs write access at
		// their common ancestor, which is why the lead is inside it too.
		agents, leadLeaf = "user", "user/lead"
		if err := delegate(ch.dir, o.UID, o.GID); err != nil {
			return nil, fmt.Errorf("delegate a cgroup to the lead: %w", err)
		}
		env = append(env, "MINI_AGENT_SCOPE_BASE="+filepath.Join(ch.dir, "user", "scopes"))
	}
	args := []string{"--mode", o.Mode, "--scenario", o.ScenarioPath, "--run-dir", runDir}
	if o.Brain == "real" {
		args = append(args, "--brain", "real", "--provider", o.Provider)
	}
	lead := exec.Command(o.MiniAgent, args...)
	lead.Dir, lead.Env = o.WorkDir, env
	lead.Stdout, lead.Stderr = leadLog, leadLog
	lead.SysProcAttr = &syscall.SysProcAttr{Credential: cred, Setsid: true}
	start := time.Now()
	if err := ch.start(leadLeaf, lead); err != nil {
		return nil, fmt.Errorf("start the lead: %w", err)
	}
	o.Log("%s run %d: lead started (pid %d) in %s, capped at %.1fGiB", o.Group, o.RunIndex, lead.Process.Pid, ch.dir, float64(o.ChamberBytes)/gib)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var wg sync.WaitGroup
	var meltdown atomic.Bool

	// The kernel's log of OOM kills, from now on: which limit each kill
	// was for and whose process it took.
	var kills []OOMKill
	var killsMu sync.Mutex
	if kmsg, err := os.OpenFile("/dev/kmsg", os.O_RDONLY|syscall.O_NONBLOCK, 0); err != nil {
		o.Log("%s run %d: the kernel log cannot be read (%v); OOM kills are not attributed", o.Group, o.RunIndex, err)
	} else if _, err := kmsg.Seek(0, io.SeekEnd); err != nil {
		kmsg.Close()
		o.Log("%s run %d: the kernel log cannot be read from its end (%v); OOM kills are not attributed", o.Group, o.RunIndex, err)
	} else {
		killsLog, _ := os.Create(filepath.Join(o.OutDir, "oom-kills.jsonl"))
		enc := json.NewEncoder(killsLog)
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer killsLog.Close()
			<-ctx.Done()
			kmsg.Close() // ends the reader below
		}()
		go func() {
			buf := make([]byte, 8192)
			for {
				n, err := kmsg.Read(buf) // one record per read
				if errors.Is(err, syscall.EPIPE) {
					continue // records were overwritten before they were read
				}
				if err != nil {
					return
				}
				if k, ok := parseOOMKill(string(buf[:n])); ok {
					k.T = time.Since(start).Seconds()
					killsMu.Lock()
					kills = append(kills, k)
					_ = enc.Encode(k)
					killsMu.Unlock()
				}
			}
		}()
	}

	// Sampler: once a second, for the whole run including the settle time.
	wg.Add(1)
	go func() {
		defer wg.Done()
		tick := time.NewTicker(time.Second)
		defer tick.Stop()
		for {
			series.Add(ch.sample(time.Since(start), agents, o.Mode))
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
			}
		}
	}()

	// Watchdog: a trivial process must be able to run inside the chamber.
	// If none has for 60 seconds, the chamber has melted down: kill it.
	wg.Add(1)
	go func() {
		defer wg.Done()
		lastOK := time.Now()
		for {
			select {
			case <-ctx.Done():
				return
			case <-time.After(5 * time.Second):
			}
			pctx, pcancel := context.WithTimeout(ctx, 10*time.Second)
			probe := exec.CommandContext(pctx, "/bin/true")
			if err := ch.start("probe", probe); err == nil && probe.Wait() == nil {
				lastOK = time.Now()
			}
			pcancel()
			if ctx.Err() == nil && time.Since(lastOK) > 60*time.Second {
				meltdown.Store(true)
				o.Log("%s run %d: the chamber has not responded for 60s; killing it (meltdown)", o.Group, o.RunIndex)
				_ = write(filepath.Join(ch.dir, "cgroup.kill"), "1")
				return
			}
		}
	}()

	// External interference: a process that is not an agent takes a share
	// of the chamber for a while. What becomes of it is recorded.
	var external *External
	var externalMu sync.Mutex
	if sc.InterferenceFor > 0 && sc.InterferenceShare > 0 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			select {
			case <-ctx.Done():
				return
			case <-time.After(sc.InterferenceAt):
			}
			bytes := int64(float64(o.ChamberBytes) * sc.InterferenceShare)
			hog := exec.CommandContext(ctx, o.Self, "hog", "--bytes", strconv.FormatInt(bytes, 10),
				"--ramp", sc.InterferenceRamp.String(), "--hold", sc.InterferenceFor.String(),
				"--oom-score-adj", strconv.Itoa(sc.InterferenceOOMScoreAdj))
			o.Log("%s run %d: external interference of %.1fGiB begins (oom_score_adj %d)", o.Group, o.RunIndex, float64(bytes)/gib, sc.InterferenceOOMScoreAdj)
			if err := ch.start("external", hog); err != nil {
				o.Log("%s run %d: the external process did not start: %v", o.Group, o.RunIndex, err)
				return
			}
			_ = hog.Wait()
			e := externalFate(hog.ProcessState, start, time.Now(), ctx.Err() != nil)
			e.OOMKill = stat(filepath.Join(ch.dir, "external", "memory.events.local"), "oom_kill")
			e.OOMScoreAdj = sc.InterferenceOOMScoreAdj
			if e.Killed {
				o.Log("%s run %d: the external process was killed (%s) at %.0fs", o.Group, o.RunIndex, e.Signal, e.EndedAt)
			}
			externalMu.Lock()
			external = &e
			externalMu.Unlock()
		}()
	}

	// The lead ends itself at the scenario's duration. Twice that plus a
	// margin means it is stuck.
	done := make(chan error, 1)
	go func() { done <- lead.Wait() }()
	sum := &Summary{Group: o.Group, Run: o.RunIndex, Scenario: filepath.Base(o.ScenarioPath), ChamberBytes: o.ChamberBytes, MemBasis: "working_set"}
	if o.Mode == "with" {
		reserve := o.Reserve
		sum.Reserve, sum.ShrunkRefuses = &reserve, o.ShrunkRefuses
		if sum.ShrunkRefuses == "" {
			sum.ShrunkRefuses = "all"
		}
	}
	select {
	case err := <-done:
		if err != nil {
			sum.LeadExit = 1
			var ee *exec.ExitError
			if errors.As(err, &ee) {
				sum.LeadExit = ee.ExitCode()
			}
		}
	case <-time.After(2*sc.Duration + 5*time.Minute):
		meltdown.Store(true)
		_ = write(filepath.Join(ch.dir, "cgroup.kill"), "1")
		<-done
		sum.LeadExit = -1
	}
	sum.Makespan = time.Since(start).Minutes()
	o.Log("%s run %d: lead ended after %.1f min (exit %d); observing for %v", o.Group, o.RunIndex, sum.Makespan, sum.LeadExit, o.Settle)

	// What is still running after the settle time was left behind.
	time.Sleep(o.Settle)
	left := ch.pids(agents)
	sum.OrphansAfter = len(left)
	sum.LeakedWSAfter = float64(workingSet(filepath.Join(ch.dir, agents))) / gib
	gibs := func(n int64) *float64 { v := float64(n) / gib; return &v }
	sum.MemCurrentAfter = gibs(readInt(filepath.Join(ch.dir, agents, "memory.current")))
	sum.AnonAfter = gibs(stat(filepath.Join(ch.dir, agents, "memory.stat"), "anon"))
	sum.ShmemAfter = gibs(stat(filepath.Join(ch.dir, agents, "memory.stat"), "shmem"))
	sum.ShmFilesAfter = gibs(tmpfsBytes(o.UID, o.OutDir))
	for i, pid := range left {
		if i == 8 {
			break
		}
		sum.OrphanSample = append(sum.OrphanSample, cmdline(pid))
	}
	cancel()
	wg.Wait()
	sum.Meltdown = meltdown.Load()
	sum.External = external
	if sc.InterferenceFor > 0 && sc.InterferenceShare > 0 && external == nil {
		// It never got to start, or was still being started: say so.
		sum.External = &External{ByBench: true, EndedAt: time.Since(start).Seconds(), OOMScoreAdj: sc.InterferenceOOMScoreAdj}
	}
	killsMu.Lock()
	if fileExists(filepath.Join(o.OutDir, "oom-kills.jsonl")) {
		c := chamberKills(kills, name)
		sum.ChamberKills = &c
	}
	killsMu.Unlock()
	Summarize(sum, series.All)

	// Completion: packages whose upgrade reported ok, over all packages.
	list := exec.Command("bash", "-c", `"$TASK_DIR/list.sh" | head -n "${MAX_PACKAGES:-1000}"`)
	list.Dir = o.WorkDir
	list.Env = append(append(env, sc.TaskEnv("", 0)...), "TASK_DIR="+filepath.Join(runDir, "task"), "RUN_DIR="+runDir)
	if out, err := list.Output(); err == nil {
		sum.Packages = len(strings.Fields(string(out)))
	}
	ok := 0
	for _, r := range (agent.Registry{Dir: runDir}).Results() {
		if strings.HasPrefix(r.Task, "upgrade:") && r.Status == "ok" {
			ok++
		}
	}
	if sum.Packages > 0 {
		sum.Completion = float64(ok) / float64(sum.Packages)
	}
	// Work lost: subagents that were killed and whose task had to be redone.
	logs, _ := filepath.Glob(filepath.Join(runDir, "work", "*", "transcript.log"))
	for _, l := range logs {
		data, _ := os.ReadFile(l)
		sum.WorkLost += strings.Count(string(data), "usage limit: killed subagent")
	}

	// What subactld recorded: how each lease of this run ended. A lease
	// ended by its own limit (413) or by the safety net (503) is work that
	// has to be done again.
	if stopDaemon != nil {
		stopDaemon() // flushes the audit log
		sum.Codes = terminationCodes(filepath.Join(o.StateDir, "audit"), start)
		sum.SafetyNet = sum.Codes["503"]
		sum.WarnedBeforeNet = warnedBeforeNet(filepath.Join(o.StateDir, "audit"), start)
		sum.WorkLost += sum.Codes["413"] + sum.Codes["503"]
	}

	// The task may have things to clean up outside the run directory. Its
	// processes must be gone first, or they keep writing there.
	if err := ch.destroy(); err != nil {
		o.Log("chamber %s was not fully removed: %v", ch.dir, err)
	}
	if teardown := filepath.Join(runDir, "task", "teardown.sh"); fileExists(teardown) {
		td := exec.Command(teardown)
		td.Env = append(list.Env, "RUN_ID="+name)
		td.SysProcAttr = &syscall.SysProcAttr{Credential: cred}
		if out, err := td.CombinedOutput(); err != nil {
			o.Log("teardown failed: %v: %s", err, strings.TrimSpace(string(out)))
		}
	}

	data, _ := json.MarshalIndent(sum, "", "  ")
	if err := os.WriteFile(filepath.Join(o.OutDir, "summary.json"), data, 0o644); err != nil {
		return nil, err
	}
	return sum, nil
}

// delegate gives the user a cgroup subtree in the chamber, user/, with a
// leaf for the lead and a parent for the workers' cgroups, the files a
// delegatee may write chowned to it, as systemd does with Delegate=yes.
func delegate(chamber string, uid, gid int) error {
	user := filepath.Join(chamber, "user")
	for _, d := range []string{user, filepath.Join(user, "lead"), filepath.Join(user, "scopes")} {
		if err := os.Mkdir(d, 0o755); err != nil {
			return err
		}
		for _, f := range []string{"", "cgroup.procs", "cgroup.threads", "cgroup.subtree_control"} {
			if err := os.Chown(filepath.Join(d, f), uid, gid); err != nil {
				return err
			}
		}
	}
	for _, d := range []string{user, filepath.Join(user, "scopes")} {
		if err := enable(d); err != nil {
			return err
		}
	}
	return nil
}

// tmpfsBytes is how much the user's files take in /dev/shm and, if it is
// a tmpfs, /tmp: memory that no process holds and no cgroup removal frees.
// The bench's own directory is not counted.
func tmpfsBytes(uid int, skip string) int64 {
	dirs := []string{"/dev/shm"}
	if mounts, err := os.ReadFile("/proc/mounts"); err == nil {
		for line := range strings.SplitSeq(string(mounts), "\n") {
			if f := strings.Fields(line); len(f) > 2 && f[1] == "/tmp" && f[2] == "tmpfs" {
				dirs = append(dirs, "/tmp")
			}
		}
	}
	var total int64
	for _, dir := range dirs {
		_ = filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return nil
			}
			if d.IsDir() && path == skip {
				return filepath.SkipDir
			}
			if !d.Type().IsRegular() {
				return nil
			}
			if info, err := d.Info(); err == nil {
				if st, ok := info.Sys().(*syscall.Stat_t); ok && int(st.Uid) == uid {
					total += st.Blocks * 512
				}
			}
			return nil
		})
	}
	return total
}
