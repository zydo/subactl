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
	"math"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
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

// dispatchAPI is what dispatch asks of subactld; *client.Client is one.
type dispatchAPI interface {
	Acquire(ctx context.Context, req api.AcquireRequest) (api.Lease, error)
	Available(ctx context.Context, id api.LeaseID, kinds ...string) (api.Available, error)
	Lease(ctx context.Context, id api.LeaseID) (api.Lease, error)
	Host(ctx context.Context) (api.Host, error)
	Spawn(ctx context.Context, id api.LeaseID, req api.SpawnRequest) (api.SpawnResponse, error)
	WaitChildren(ctx context.Context, id api.LeaseID, req api.WaitChildrenRequest) (api.WaitChildrenResponse, error)
	Kill(ctx context.Context, id api.LeaseID, opts ...api.KillRequest) (api.Termination, error)
	Events(ctx context.Context, fn func(api.Event) error) error
}

// dispatcher runs every task as a child lease, as many at once as there
// is room for. It is the loop a planner would otherwise write itself: an
// agent that starts children one per turn leaves its memory idle between
// turns.
//
// One loop owns the queue and admits tasks in input order. When the task
// at the head does not fit, at most backfill later tasks are admitted
// past it, then nothing until it is: a large task, or one retried with
// more memory, is not starved by small ones taking every freed byte. The
// loop asks subactld for room only when something may have freed some (a
// child of its own ended, a lease ended or shrank, or a backoff timer
// fired), never once per waiting task.
type dispatcher struct {
	api      dispatchAPI
	out      io.Writer
	parent   api.LeaseID
	kind     string
	memory   int64 // 0: subactl suggest, asked once per attempt
	growTo   int64
	wall     time.Duration
	output   int64
	retries  int
	max      int // 0: no cap besides memory
	backfill int
	headWait time.Duration // 0: the head waits for room forever
	argv     []string
	outDir   string
}

// The backoff between asks for room when nothing has signalled any.
const (
	backoffMin = time.Second
	backoffMax = 10 * time.Second
)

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
	backfill := fs.Int("backfill", 4, "tasks are started in input order; when the next one does not fit, start at most this many later ones past it, then wait for it")
	headWait := fs.Duration("head-wait", 10*time.Minute, "end the next task as unschedulable when it has not fitted for this long, counting only the time it would not fit even if this dispatch's own children ended, and go on with the rest (0 waits forever)")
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
	if *maxN < 0 || *retries < 0 || *backfill < 0 || *headWait < 0 {
		return 2, errors.New("--max, --retries, --backfill and --head-wait cannot be negative")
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
		api: c.api, out: c.out, parent: api.LeaseID(*parent), kind: *kind, memory: memory.n, growTo: growTo.n,
		wall: *wall, output: output.n, retries: *retries, max: *maxN, backfill: *backfill, headWait: *headWait,
		argv: argv, outDir: *outDir,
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

// job is one task in the queue: its place in the input, and what the
// next attempt asks for.
type job struct {
	idx      int
	task     string
	label    string
	attempts int
	memory   int64 // asked for by the next attempt; 0: the suggestion
	size     int64 // the next attempt's size once known; 0: not yet
	checked  bool  // whether it was checked to fit the parent at all
	// afterNet: it ended 503; it is not started again until the host has
	// recovered.
	afterNet bool
	result   taskResult
}

// ended is an attempt that ran to its end.
type ended struct {
	j     *job
	lease api.LeaseID
	term  *api.Termination
	err   *api.Error
}

func (d *dispatcher) run(ctx context.Context, tasks []string) []taskResult {
	labels := taskLabels(tasks)
	queue := make([]*job, len(tasks))
	for i, t := range tasks {
		queue[i] = &job{idx: i, task: t, label: labels[i], memory: d.memory, result: taskResult{Task: t}}
	}
	return d.runJobs(ctx, queue)
}

// runJobs runs the queue, in input order, to its end.
func (d *dispatcher) runJobs(ctx context.Context, queue []*job) []taskResult {
	results := make([]taskResult, len(queue))
	finish := func(j *job) {
		results[j.idx] = j.result
		d.record(j.label, j.result)
	}

	// Whatever may have freed room wakes the loop; wakes that come while
	// it is busy are one.
	wake := make(chan struct{}, 1)
	signal := func() {
		select {
		case wake <- struct{}{}:
		default:
		}
	}
	// The end of a child of its own is heard from that child's attempt,
	// not from the event: woken by the event, the loop could give the room
	// to the next task before a retry of the one that ended is back in
	// the queue.
	var oursMu sync.Mutex
	ours := map[api.LeaseID]int64{} // the children running, and their limits
	evctx, stopEvents := context.WithCancel(ctx)
	defer stopEvents()
	go func() {
		// A stream that ends while dispatch runs (subactld restarted, say)
		// is opened again, after 1s doubling to 10s.
		wait := backoffMin
		for {
			_ = d.api.Events(evctx, func(e api.Event) error {
				wait = backoffMin
				switch e.Type {
				case "TERMINATED", "RESIZED":
					oursMu.Lock()
					_, own := ours[e.Lease]
					if own && e.Type == "RESIZED" {
						// One of ours grew or shrank: what it holds changes,
						// but its own end still comes from its attempt.
						if m, ok := e.Data["memory"].(float64); ok && m > 0 {
							ours[e.Lease] = int64(m)
						}
					}
					oursMu.Unlock()
					if !own {
						signal()
					}
				}
				return nil
			})
			select {
			case <-evctx.Done():
				return
			case <-time.After(jitter(wait)):
			}
			wait = min(2*wait, backoffMax)
			signal() // what ended while it was closed was not heard
		}
	}()

	done := make(chan ended)
	running := 0
	a := admission{d: d}
	backoff := backoffMin
	timer := time.NewTimer(time.Hour)
	defer timer.Stop()
	for len(queue) > 0 || running > 0 {
		if ctx.Err() == nil {
			var held int64
			oursMu.Lock()
			for _, m := range ours {
				held += m
			}
			oursMu.Unlock()
			var started []admitted
			queue, started = a.pass(ctx, queue, running, held, finish)
			for _, s := range started {
				running++
				oursMu.Lock()
				ours[s.ls.ID] = s.ls.Envelope.Memory
				oursMu.Unlock()
				go func() {
					t, err := d.start(ctx, s.ls, s.j.task)
					done <- ended{j: s.j, lease: s.ls.ID, term: t, err: err}
				}()
			}
			if len(started) > 0 {
				backoff = backoffMin
			}
		}
		if len(queue) == 0 && running == 0 {
			break
		}
		if len(queue) > 0 && ctx.Err() == nil && (d.max == 0 || running < d.max) {
			wait := jitter(backoff)
			if until, ok := a.deadline(); ok {
				wait = max(0, min(wait, time.Until(until)))
			}
			timer.Reset(wait)
		} else {
			timer.Stop()
		}
		select {
		case e := <-done:
			running--
			oursMu.Lock()
			delete(ours, e.lease)
			oursMu.Unlock()
			if j := d.ended(e); j != nil {
				queue = insert(queue, j)
			} else {
				finish(e.j)
			}
		case <-wake:
		case <-timer.C:
			backoff = min(2*backoff, backoffMax)
		case <-ctx.Done():
			// The children end with ctx; what has not started never will.
			for _, j := range queue {
				j.result.Error = &api.Error{Code: "interrupted", Message: "dispatch was interrupted before the task started"}
				finish(j)
			}
			queue = nil
			for running > 0 {
				e := <-done
				running--
				e.j.result.Termination, e.j.result.Error = e.term, e.err
				finish(e.j)
			}
		}
	}
	return results
}

// ended records an attempt's end on its job and returns the job when it
// is to be tried again, or nil when this was its last attempt.
func (d *dispatcher) ended(e ended) *job {
	j := e.j
	j.result.Termination, j.result.Error = e.term, e.err
	if e.err != nil || j.attempts > d.retries {
		return nil
	}
	switch e.term.Code {
	case api.CodeOOMLeaseLimit:
		// The same request fails again: ask for half as much again as it
		// reached.
		j.memory, j.size, j.checked = max(e.term.Peak, e.term.Limit)*3/2, 0, false
		return j
	case api.CodeSafetyNet:
		// Not the task's fault: the same size, once the host has recovered.
		j.afterNet = true
		return j
	}
	return nil
}

// insert puts j back at its place in the input order.
func insert(queue []*job, j *job) []*job {
	i, _ := slices.BinarySearchFunc(queue, j.idx, func(q *job, idx int) int { return q.idx - idx })
	return slices.Insert(queue, i, j)
}

// jitter is d give or take a fifth, so that dispatchers started together
// do not ask together.
func jitter(d time.Duration) time.Duration {
	return d*4/5 + rand.N(d*2/5+1)
}

// admission decides, in one pass over the queue, what to start now.
type admission struct {
	d *dispatcher
	// head is the task at the head when the last pass ended, and passed
	// how many later tasks were started past it while it waited.
	head, passed int
	// since is when the head was first refused for want of room; zero
	// while it has not been.
	since time.Time
}

// setHead makes the task at idx the head.
func (a *admission) setHead(idx int) {
	if idx != a.head {
		a.head, a.passed, a.since = idx, 0, time.Time{}
	}
}

// deadline is when the head is to be given up, if it is waiting.
func (a *admission) deadline() (time.Time, bool) {
	if a.since.IsZero() || a.d.headWait == 0 {
		return time.Time{}, false
	}
	return a.since.Add(a.d.headWait), true
}

type admitted struct {
	j  *job
	ls api.Lease
}

// pass starts what fits, in input order, and returns the queue without
// what started or failed for good. It asks for no size larger than or
// equal to one already refused in the pass, so that a queue of tasks that
// do not fit costs one request, not one per task.
func (a *admission) pass(ctx context.Context, queue []*job, running int, held int64, finish func(*job)) ([]*job, []admitted) {
	d := a.d
	var started []admitted
	refused := int64(math.MaxInt64)
	var host *api.Host // asked at most once per pass
	recovered := func() bool {
		if host == nil {
			h, err := d.api.Host(ctx)
			if err != nil {
				h = api.Host{CapacityShrunk: true} // unknown: keep waiting
			}
			host = &h
		}
		return !host.CapacityShrunk && !host.BelowReserve
	}
	// The parent's room and the suggestion, asked at most once per pass.
	// ours is what this dispatch held when it was asked: its running
	// children, and what this pass had already admitted, which the
	// answer counts too.
	var av *api.Available
	var ours int64
	asked := false
	room := func() *api.Available {
		if !asked {
			asked = true
			if a, err := d.api.Available(ctx, d.parentOrSelf(), d.kind); err == nil {
				av = &a
				ours = held
				for _, s := range started {
					ours += s.ls.Envelope.Memory
				}
			}
		}
		return av
	}
	suggest := func() int64 {
		if r := room(); r != nil {
			return r.Suggest[d.kind].Memory
		}
		return 0
	}
	for i := 0; i < len(queue); {
		a.setHead(queue[0].idx)
		if i > 0 && a.passed >= d.backfill {
			break
		}
		if d.max > 0 && running+len(started) >= d.max {
			break
		}
		j := queue[i]
		if j.afterNet {
			if !recovered() {
				// Later tasks may still be asked for past it. That cannot
				// start more while the host is short: below the reserve
				// line allocation is normally above the effective capacity
				// too (capacity_shrunk), which subactld refuses, and that
				// refusal ends the pass.
				i++
				continue
			}
			j.afterNet = false
		}
		if j.size == 0 {
			// Once per attempt: the suggestion it gets is the one it keeps
			// while it waits.
			j.size = j.memory
			if j.size == 0 {
				j.size = suggest()
			}
			if j.size == 0 {
				// No suggestion now (subactld did not answer, or has none):
				// as if there were no room. It is asked again next pass.
				i++
				continue
			}
		}
		if j.size >= refused {
			i++
			continue
		}
		ls, err := d.api.Acquire(ctx, d.request(j.size))
		if err != nil {
			if ctx.Err() != nil {
				return queue, started
			}
			ae := asAPIError(err)
			if ae.Code != api.ErrRejected || !waitable(ae.Reason) || a.never(ctx, j, ae) {
				j.attempts++
				j.result.Attempts, j.result.Termination, j.result.Error = j.attempts, nil, ae
				queue = slices.Delete(queue, i, i+1)
				finish(j)
				continue
			}
			refused = j.size
			if ae.Reason == api.ReasonCapacityShrunk {
				refused = 0 // nothing is admitted while it lasts; it passes
			} else if i == 0 && d.headWait > 0 {
				// The head found no room. If it would fit once this
				// dispatch's own children end, they will free it: no
				// waiting counts. If it would not, leases outside dispatch
				// hold the room, maybe for good: after --head-wait of that
				// it is given up.
				if r := room(); r != nil {
					others := max(0, r.MemoryAllocated-ours)
					if j.size > r.MemoryLimit-r.MemorySelf-others {
						if a.since.IsZero() {
							a.since = time.Now()
						} else if until, _ := a.deadline(); !time.Now().Before(until) {
							j.attempts++
							j.result.Attempts, j.result.Termination, j.result.Error = j.attempts, nil, a.unschedulable(j, *r, ours)
							queue = slices.Delete(queue, 0, 1)
							finish(j)
							refused = int64(math.MaxInt64) // the next head is asked for afresh
							continue
						}
					} else {
						a.since = time.Time{}
					}
				}
			}
			i++
			continue
		}
		// j.size stays: a task retried after 503 asks for the same again;
		// one retried after 413 gets a new size (see ended).
		j.attempts++
		j.result.Attempts = j.attempts
		if i == 0 {
			a.passed = 0
		} else {
			a.passed++
		}
		queue = slices.Delete(queue, i, i+1)
		started = append(started, admitted{j: j, ls: ls})
	}
	if len(queue) > 0 {
		a.setHead(queue[0].idx)
	}
	return queue, started
}

// unschedulable is the error of a head given up after --head-wait: its
// size against what the parent has and who holds it.
func (a *admission) unschedulable(j *job, av api.Available, held int64) *api.Error {
	return &api.Error{Code: "unschedulable", Message: fmt.Sprintf(
		"%s would not fit for %v even once this dispatch's children ended: %s has an envelope of %s with %s kept for itself; "+
			"its children hold %s, %s of it this dispatch's and %s other leases' (--head-wait)",
		api.FormatBytes(j.size), a.d.headWait, av.Lease, api.FormatBytes(av.MemoryLimit), api.FormatBytes(av.MemorySelf),
		api.FormatBytes(av.MemoryAllocated), api.FormatBytes(min(held, av.MemoryAllocated)), api.FormatBytes(max(0, av.MemoryAllocated-held)))}
}

// never reports, the first time a task is refused for its parent's
// budget, whether it asks for more than the parent can ever give, in
// which case waiting would not help; it says so in ae.
func (a *admission) never(ctx context.Context, j *job, ae *api.Error) bool {
	if ae.Reason != api.ReasonParentBudget || j.checked {
		return false
	}
	j.checked = true
	p, err := a.d.api.Lease(ctx, a.d.parentOrSelf())
	if err != nil || j.size <= p.Envelope.Memory-p.Envelope.MemorySelf {
		return false
	}
	ae.Message = fmt.Sprintf("a child of %s can never get %s: its envelope is %s, of which %s is kept for itself; %s",
		p.ID, api.FormatBytes(j.size), api.FormatBytes(p.Envelope.Memory), api.FormatBytes(p.Envelope.MemorySelf), ae.Message)
	return true
}

func (d *dispatcher) request(mem int64) api.AcquireRequest {
	req := api.AcquireRequest{Parent: d.parent, Kind: d.kind, Envelope: api.Envelope{Memory: mem, Wall: int64(d.wall / time.Second), Output: d.output}}
	if d.growTo > mem {
		req.OnNearLimit = &api.OnNearLimit{GrowTo: d.growTo}
	}
	return req
}

func (d *dispatcher) parentOrSelf() api.LeaseID {
	if d.parent != "" {
		return d.parent
	}
	return api.Self
}

// start runs the task in the lease it was given and waits for it to end.
func (d *dispatcher) start(ctx context.Context, ls api.Lease, task string) (*api.Termination, *api.Error) {
	cwd, _ := os.Getwd()
	if _, err := d.api.Spawn(ctx, ls.ID, api.SpawnRequest{Argv: taskArgv(d.argv, task), Env: os.Environ(), Dir: cwd}); err != nil {
		_, _ = d.api.Kill(context.Background(), ls.ID)
		return nil, asAPIError(err)
	}
	res, err := d.api.WaitChildren(ctx, ls.ID, api.WaitChildrenRequest{Self: true})
	if err != nil || len(res.Results) == 0 {
		// Interrupted, or the daemon went away: a child of dispatch is
		// not left running without it.
		_, _ = d.api.Kill(context.Background(), ls.ID)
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
	fmt.Fprintf(d.out, "%s\n", line)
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
// short, safe name, otherwise a shortened form with a hash. A label
// already taken, by a repeated task or by one whose own name looks like a
// numbered repeat, gets the first free number. Labels are compared
// without case, as macOS compares file names.
func taskLabels(tasks []string) []string {
	out := make([]string, len(tasks))
	taken := map[string]bool{}
	for i, t := range tasks {
		l := unsafeChars.ReplaceAllString(t, "-")
		if l != t || len(l) > 40 || strings.HasPrefix(l, ".") {
			h := fnv.New32a()
			h.Write([]byte(t))
			l = fmt.Sprintf("%s-%08x", strings.Trim(l[:min(len(l), 32)], "-."), h.Sum32())
		}
		label := l
		for n := 2; taken[strings.ToLower(label)]; n++ {
			label = fmt.Sprintf("%s-%d", l, n)
		}
		taken[strings.ToLower(label)] = true
		out[i] = label
	}
	return out
}
