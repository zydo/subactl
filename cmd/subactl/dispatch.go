package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"hash/fnv"
	"io"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/zydo/subactl/api"
)

// envDetached marks the dispatcher that "dispatch --detach" started, so
// that it does not detach again.
const envDetached = "SUBACTL_DISPATCH_DETACHED"

// taskResult is what dispatch records for one task: how its last attempt
// ended, or why it never started.
type taskResult struct {
	Task        string           `json:"task"`
	Attempts    int              `json:"attempts"`
	Termination *api.Termination `json:"termination,omitempty"`
	Error       *api.Error       `json:"error,omitempty"`
}

func (r taskResult) ok() bool {
	return r.Termination != nil && r.Termination.Code >= 200 && r.Termination.Code < 300
}

// dispatcher runs every task as a child lease, as many at once as there
// is room for. It is the loop a planner would otherwise write itself: an
// agent that starts children one per turn leaves its memory idle between
// turns.
type dispatcher struct {
	c        *cli
	parent   api.LeaseID
	kind     string
	memory   int64 // 0: ask subactl suggest on every attempt
	growTo   int64
	wall     time.Duration
	output   int64
	retries  int
	argv     []string
	outDir   string
	slots    chan struct{} // nil: no cap besides memory
	room     *notifier
	mu       sync.Mutex
	running  map[api.LeaseID]bool
	printing sync.Mutex
}

func (c *cli) dispatch(ctx context.Context, args []string) (int, error) {
	fs := c.flags("dispatch")
	from := fs.String("from", "", "file with one task per line (- reads stdin); blank lines and # comments are skipped")
	kind := fs.String("kind", "worker", "kind of the children; groups history for suggestions")
	var memory, growTo, output sizeFlag
	fs.Var(&memory, "memory", "memory limit of each child (default: subactl suggest KIND, asked again for every attempt)")
	fs.Var(&growTo, "grow-to", "on NEAR_LIMIT, grow a child's limit up to this size if there is room")
	fs.Var(&output, "output", "stdout and stderr limit of each child, e.g. 100M")
	wall := fs.Duration("wall", 0, "wall-time limit of each child, e.g. 30m (0 is unlimited)")
	maxN := fs.Int("max", 0, "at most this many children at once (0: as many as memory allows)")
	retries := fs.Int("retries", 1, "times to retry a task that ended 413 (with more memory) or 503 (at the same size)")
	outDir := fs.String("out", "", "directory for one TASK.json per task (default: $SUBACTL_SCRATCH/results)")
	parent := fs.String("parent", "", "lease to start the children under (default: your own)")
	detach := fs.Bool("detach", false, "run in the background, in a session of its own, and return at once; the log is OUT/dispatch.log")
	if err := fs.Parse(args); err != nil {
		return 2, err
	}
	argv := fs.Args()
	if len(argv) == 0 {
		return 2, errors.New("no command given; usage: subactl dispatch [flags] --from FILE -- CMD ARGS ({} is the task)")
	}
	if *from == "" {
		return 2, errors.New("--from is required: a file with one task per line, or - for stdin")
	}
	if *maxN < 0 || *retries < 0 {
		return 2, errors.New("--max and --retries cannot be negative")
	}
	tasks, err := readTasks(*from)
	if err != nil {
		return 2, err
	}
	if *outDir == "" {
		scratch := os.Getenv("SUBACTL_SCRATCH")
		if scratch == "" {
			return 2, errors.New("--out is required outside a lease, where there is no $SUBACTL_SCRATCH")
		}
		*outDir = filepath.Join(scratch, "results")
	}
	if err := os.MkdirAll(*outDir, 0o755); err != nil {
		return 1, err
	}
	if *detach && os.Getenv(envDetached) == "" {
		return c.detachDispatch(fs, tasks, *outDir)
	}

	d := &dispatcher{
		c: c, parent: api.LeaseID(*parent), kind: *kind, memory: memory.n, growTo: growTo.n,
		wall: *wall, output: output.n, retries: *retries, argv: argv, outDir: *outDir,
		room: newNotifier(), running: map[api.LeaseID]bool{},
	}
	if *maxN > 0 {
		d.slots = make(chan struct{}, *maxN)
	}
	results := d.run(ctx, tasks)
	if ctx.Err() != nil {
		return 130, errors.New("interrupted; the children dispatch started were killed")
	}
	for _, r := range results {
		if !r.ok() {
			return 3, nil
		}
	}
	return 0, nil
}

// readTasks reads one task per line.
func readTasks(from string) ([]string, error) {
	var r io.Reader = os.Stdin
	if from != "-" {
		f, err := os.Open(from)
		if err != nil {
			return nil, err
		}
		defer f.Close()
		r = f
	}
	var tasks []string
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line != "" && !strings.HasPrefix(line, "#") {
			tasks = append(tasks, line)
		}
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	if len(tasks) == 0 {
		return nil, fmt.Errorf("%s has no tasks", from)
	}
	return tasks, nil
}

// detachDispatch starts the same dispatch again in a session of its own,
// with the tasks in a file, and returns at once. In a session of its own
// it survives a tool that, when a command times out, kills the command's
// process group; it stays in the caller's lease all the same.
func (c *cli) detachDispatch(fs *flag.FlagSet, tasks []string, outDir string) (int, error) {
	tasksFile := filepath.Join(outDir, "tasks.txt")
	if err := os.WriteFile(tasksFile, []byte(strings.Join(tasks, "\n")+"\n"), 0o644); err != nil {
		return 1, err
	}
	args := []string{"--socket", c.socket, "dispatch", "--from", tasksFile}
	fs.Visit(func(f *flag.Flag) {
		if f.Name != "from" && f.Name != "detach" {
			args = append(args, "--"+f.Name+"="+f.Value.String())
		}
	})
	args = append(append(args, "--"), fs.Args()...)
	self, err := os.Executable()
	if err != nil {
		return 1, err
	}
	logPath := filepath.Join(outDir, "dispatch.log")
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return 1, err
	}
	defer logFile.Close()
	cmd := exec.Command(self, args...)
	cmd.Env = append(os.Environ(), envDetached+"=1")
	cmd.Stdout, cmd.Stderr = logFile, logFile
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return 1, err
	}
	c.print(map[string]any{"pid": cmd.Process.Pid, "tasks": len(tasks), "out": outDir, "log": logPath})
	return 0, cmd.Process.Release()
}

func (d *dispatcher) run(ctx context.Context, tasks []string) []taskResult {
	labels := taskLabels(tasks)
	results := make([]taskResult, len(tasks))
	var wg sync.WaitGroup
	for i, task := range tasks {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r := d.runTask(ctx, task)
			results[i] = r
			d.record(labels[i], r)
		}()
	}
	wg.Wait()
	return results
}

// runTask runs one task to its end, retrying as --retries allows.
func (d *dispatcher) runTask(ctx context.Context, task string) taskResult {
	r := taskResult{Task: task}
	if d.slots != nil {
		select {
		case d.slots <- struct{}{}:
			defer func() { <-d.slots }()
		case <-ctx.Done():
			r.Error = &api.Error{Code: "interrupted", Message: "dispatch was interrupted before the task started"}
			return r
		}
	}
	memory := d.memory
	for {
		r.Attempts++
		t, err := d.attempt(ctx, task, memory)
		r.Termination, r.Error = t, err
		if err != nil || r.Attempts > d.retries {
			return r
		}
		switch t.Code {
		case api.CodeOOMLeaseLimit:
			// The same request fails again: ask for half as much again
			// as it reached.
			memory = max(t.Peak, t.Limit) * 3 / 2
		case api.CodeSafetyNet:
			// Not the task's fault: the same size, once there is room.
		default:
			return r
		}
	}
}

// attempt starts the task once and waits for it to end. While there is
// no room it waits for one of the dispatcher's children to end, or a
// little while, and asks again: subactl does not queue.
func (d *dispatcher) attempt(ctx context.Context, task string, memory int64) (*api.Termination, *api.Error) {
	for {
		mem := memory
		if mem == 0 {
			if a, err := d.c.api.Available(ctx, d.parentOrSelf(), d.kind); err == nil {
				mem = a.Suggest[d.kind].Memory
			}
		}
		req := api.AcquireRequest{Parent: d.parent, Kind: d.kind, Envelope: api.Envelope{Memory: mem, Wall: int64(d.wall / time.Second), Output: d.output}}
		if d.growTo > mem {
			req.OnNearLimit = &api.OnNearLimit{GrowTo: d.growTo}
		}
		room := d.room.wait()
		ls, err := d.c.api.Acquire(ctx, req)
		if err != nil {
			if ctx.Err() != nil {
				return nil, &api.Error{Code: "interrupted", Message: "dispatch was interrupted before the task started"}
			}
			ae := asAPIError(err)
			if ae.Code != api.ErrRejected || !waitable(ae.Reason) {
				return nil, ae
			}
			// More than the parent can ever give: waiting would not help.
			if ae.Reason == api.ReasonParentBudget {
				if p, err := d.c.api.Lease(ctx, d.parentOrSelf()); err == nil && mem > p.Envelope.Memory-p.Envelope.MemorySelf {
					ae.Message = fmt.Sprintf("a child of %s can never get %s: its envelope is %s, of which %s is kept for itself; %s",
						p.ID, api.FormatBytes(mem), api.FormatBytes(p.Envelope.Memory), api.FormatBytes(p.Envelope.MemorySelf), ae.Message)
					return nil, ae
				}
			}
			select {
			case <-room:
			case <-time.After(time.Second + rand.N(2*time.Second)):
			case <-ctx.Done():
			}
			continue
		}
		return d.start(ctx, ls, task)
	}
}

func (d *dispatcher) parentOrSelf() api.LeaseID {
	if d.parent != "" {
		return d.parent
	}
	return api.Self
}

func (d *dispatcher) start(ctx context.Context, ls api.Lease, task string) (*api.Termination, *api.Error) {
	d.mu.Lock()
	d.running[ls.ID] = true
	d.mu.Unlock()
	defer func() {
		d.mu.Lock()
		delete(d.running, ls.ID)
		d.mu.Unlock()
		d.room.signal()
	}()
	cwd, _ := os.Getwd()
	if _, err := d.c.api.Spawn(ctx, ls.ID, api.SpawnRequest{Argv: taskArgv(d.argv, task), Env: os.Environ(), Dir: cwd}); err != nil {
		_, _ = d.c.api.Kill(context.Background(), ls.ID)
		return nil, asAPIError(err)
	}
	res, err := d.c.api.WaitChildren(ctx, ls.ID, api.WaitChildrenRequest{Self: true})
	if err != nil || len(res.Results) == 0 {
		// Interrupted, or the daemon went away: a child of dispatch is
		// not left running without it.
		_, _ = d.c.api.Kill(context.Background(), ls.ID)
		if ctx.Err() != nil {
			return nil, &api.Error{Code: "interrupted", Message: "dispatch was interrupted; the task was killed"}
		}
		return nil, asAPIError(err)
	}
	return &res.Results[0], nil
}

// record writes the task's result to its file and a line to stdout.
func (d *dispatcher) record(label string, r taskResult) {
	if data, err := json.MarshalIndent(r, "", "  "); err == nil {
		_ = os.WriteFile(filepath.Join(d.outDir, label+".json"), append(data, '\n'), 0o644)
	}
	line, _ := json.Marshal(r)
	d.printing.Lock()
	defer d.printing.Unlock()
	fmt.Fprintf(d.c.out, "%s\n", line)
}

// waitable reports whether a refusal means "no room right now".
func waitable(reason string) bool {
	switch reason {
	case api.ReasonParentBudget, api.ReasonMemBudget, api.ReasonCapacityShrunk:
		return true
	}
	return false
}

func asAPIError(err error) *api.Error {
	var ae *api.Error
	if errors.As(err, &ae) {
		return ae
	}
	if err == nil {
		return &api.Error{Code: api.ErrInternal, Message: "no result"}
	}
	return &api.Error{Code: api.ErrInternal, Message: err.Error()}
}

// taskArgv puts the task in the command: in place of every {}, or as the
// last argument when there is none.
func taskArgv(argv []string, task string) []string {
	out := make([]string, 0, len(argv)+1)
	found := false
	for _, a := range argv {
		if strings.Contains(a, "{}") {
			a, found = strings.ReplaceAll(a, "{}", task), true
		}
		out = append(out, a)
	}
	if !found {
		out = append(out, task)
	}
	return out
}

var unsafeChars = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

// taskLabels names each task's result file: the task itself when it is a
// short, safe name, otherwise a shortened form with a hash; repeated
// tasks are numbered.
func taskLabels(tasks []string) []string {
	out := make([]string, len(tasks))
	seen := map[string]int{}
	for i, t := range tasks {
		l := unsafeChars.ReplaceAllString(t, "-")
		if l != t || len(l) > 40 || strings.HasPrefix(l, ".") {
			h := fnv.New32a()
			h.Write([]byte(t))
			l = fmt.Sprintf("%s-%08x", strings.Trim(l[:min(len(l), 32)], "-."), h.Sum32())
		}
		if n := seen[l]; n > 0 {
			out[i] = fmt.Sprintf("%s-%d", l, n+1)
		} else {
			out[i] = l
		}
		seen[l]++
	}
	return out
}

// notifier wakes every waiter at once when it is signalled.
type notifier struct {
	mu sync.Mutex
	ch chan struct{}
}

func newNotifier() *notifier { return &notifier{ch: make(chan struct{})} }

func (n *notifier) wait() <-chan struct{} {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.ch
}

func (n *notifier) signal() {
	n.mu.Lock()
	defer n.mu.Unlock()
	close(n.ch)
	n.ch = make(chan struct{})
}
