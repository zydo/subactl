package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"regexp"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/zydo/subactl/api"
	"github.com/zydo/subactl/internal/ledger"
)

const gb = int64(1) << 30

// model is subactld as dispatch sees it, for tests in a synctest bubble.
// Admission is the daemon's own ledger: the parent is a lead lease in it,
// every Acquire, refusal and release goes through it. Only what is not the
// ledger's is simulated: time, how long a child runs and how it ends, the
// event stream, the suggestion, and the safety net's below-reserve state.
type model struct {
	led    *ledger.Ledger
	parent api.LeaseID

	mu       sync.Mutex
	next     int
	leases   map[api.LeaseID]*modelLease
	below    bool // the host is below the reserve line
	subs     []chan api.Event
	acquires []time.Time
	avails   int
	// availFails is how many Available calls fail before they succeed,
	// and suggestion what a successful one suggests.
	availFails int
	suggestion int64
	// run says how long a task's attempt runs and how it ends.
	run    func(task string, attempt int, l api.Lease) (time.Duration, api.Termination)
	starts []modelStart
	tries  map[string]int
}

type modelLease struct {
	ls   api.Lease
	task string
	done chan api.Termination
}

type modelStart struct {
	task   string
	at     time.Time
	memory int64
}

// newModel is a host of 64G with one running lead of the given budget,
// the parent dispatch starts its children under.
func newModel(budget int64) *model {
	m := &model{led: ledger.New(64 * gb), parent: "ls_parent", leases: map[api.LeaseID]*modelLease{},
		tries: map[string]int{}, suggestion: 2 * gb,
		run: func(string, int, api.Lease) (time.Duration, api.Termination) {
			return 5 * time.Second, api.Termination{Code: api.CodeCompleted}
		}}
	if _, err := m.led.Acquire(ledger.Params{ID: m.parent, Kind: "lead", Envelope: api.Envelope{Memory: budget}}); err != nil {
		panic(err)
	}
	if err := m.led.Running(m.parent); err != nil {
		panic(err)
	}
	return m
}

// admit takes a child lease of the parent from the ledger.
func (m *model) admit(kind string, env api.Envelope) (api.Lease, error) {
	m.mu.Lock()
	m.next++
	id := api.LeaseID(fmt.Sprintf("ls_%d", m.next))
	m.mu.Unlock()
	ls, err := m.led.Acquire(ledger.Params{ID: id, Parent: m.parent, Kind: kind, Envelope: env})
	if err != nil {
		var rej *ledger.Rejection
		if errors.As(err, &rej) {
			return api.Lease{}, &api.Error{Code: api.ErrRejected, Reason: rej.Reason, Message: rej.Message}
		}
		return api.Lease{}, err
	}
	if err := m.led.Running(id); err != nil {
		return api.Lease{}, err
	}
	return ls, nil
}

// release ends a lease in the ledger.
func (m *model) release(id api.LeaseID, term api.Termination) {
	m.led.BeginReap(id, term.Code)
	_ = m.led.Finish(id, term)
}

// hold starts a sibling of dispatch's children, outside dispatch, with mem
// for d.
func (m *model) hold(mem int64, d time.Duration) {
	ls, err := m.admit("sibling", api.Envelope{Memory: mem})
	if err != nil {
		panic(err)
	}
	time.AfterFunc(d, func() {
		m.release(ls.ID, api.Termination{Code: api.CodeCompleted})
		m.publish(api.Event{Type: "TERMINATED", Lease: ls.ID})
	})
}

// shrink makes the host short: the ledger's capacity falls below what is
// allocated (capacity_shrunk), and memory is below the reserve line.
func (m *model) shrink(v bool) {
	if v {
		m.led.SetEffectiveCapacity(1)
	} else {
		m.led.SetEffectiveCapacity(64 * gb)
	}
	m.mu.Lock()
	m.below = v
	m.mu.Unlock()
}

func (m *model) publish(e api.Event) {
	m.mu.Lock()
	subs := append([]chan api.Event(nil), m.subs...)
	m.mu.Unlock()
	for _, c := range subs {
		select {
		case c <- e:
		default:
		}
	}
}

// grow raises a child's limit in the ledger, as --grow-to does on
// NEAR_LIMIT, and says so on the event stream as subactld does.
func (m *model) grow(id api.LeaseID, to int64) {
	ls, err := m.led.Resize(id, api.EnvelopePatch{Memory: &to}, 0)
	if err != nil {
		panic(err)
	}
	m.publish(api.Event{Type: "RESIZED", Lease: id, Data: map[string]any{"memory": float64(ls.Envelope.Memory)}})
}

// leaseOf is the lease of a task's latest attempt.
func (m *model) leaseOf(task string) api.LeaseID {
	m.mu.Lock()
	defer m.mu.Unlock()
	for id, l := range m.leases {
		if l.task == task {
			return id
		}
	}
	return ""
}

// dropStreams ends every event stream now open, as a daemon restart would.
func (m *model) dropStreams() {
	m.mu.Lock()
	subs := m.subs
	m.subs = nil
	m.mu.Unlock()
	for _, c := range subs {
		close(c)
	}
}

func (m *model) Acquire(_ context.Context, req api.AcquireRequest) (api.Lease, error) {
	m.mu.Lock()
	m.acquires = append(m.acquires, time.Now())
	m.mu.Unlock()
	ls, err := m.admit(req.Kind, req.Envelope)
	if err != nil {
		return ls, err
	}
	m.mu.Lock()
	m.leases[ls.ID] = &modelLease{ls: ls, done: make(chan api.Termination, 1)}
	m.mu.Unlock()
	return ls, nil
}

func (m *model) Available(_ context.Context, id api.LeaseID, _ ...string) (api.Available, error) {
	m.mu.Lock()
	m.avails++
	fail := m.availFails > 0
	if fail {
		m.availFails--
	}
	suggestion := m.suggestion
	m.mu.Unlock()
	if fail {
		return api.Available{}, errors.New("subactld is not answering")
	}
	if id == api.Self {
		id = m.parent
	}
	av, _ := m.led.Available(id)
	av.Suggest = map[string]api.Suggestion{"worker": {Memory: suggestion}}
	return av, nil
}

func (m *model) Lease(_ context.Context, id api.LeaseID) (api.Lease, error) {
	if id == api.Self {
		id = m.parent
	}
	ls, _ := m.led.Get(id)
	return ls, nil
}

func (m *model) Host(context.Context) (api.Host, error) {
	eff, alloc, shrunk := m.led.Totals()
	m.mu.Lock()
	defer m.mu.Unlock()
	return api.Host{EffectiveCapacity: eff, Allocated: alloc, CapacityShrunk: shrunk, BelowReserve: m.below}, nil
}

func (m *model) Spawn(_ context.Context, id api.LeaseID, req api.SpawnRequest) (api.SpawnResponse, error) {
	m.mu.Lock()
	l := m.leases[id]
	task := req.Argv[len(req.Argv)-1]
	l.task = task
	m.tries[task]++
	attempt := m.tries[task]
	m.starts = append(m.starts, modelStart{task: task, at: time.Now(), memory: l.ls.Envelope.Memory})
	m.mu.Unlock()
	d, term := m.run(task, attempt, l.ls)
	time.AfterFunc(d, func() { m.end(id, term) })
	return api.SpawnResponse{}, nil
}

// end ends a child of dispatch, once.
func (m *model) end(id api.LeaseID, term api.Termination) {
	if ls, ok := m.led.Get(id); !ok || ls.State == api.StateReaped {
		return
	}
	term.Lease = id
	if term.Limit == 0 {
		ls, _ := m.led.Get(id)
		term.Limit = ls.Envelope.Memory
	}
	m.release(id, term)
	m.mu.Lock()
	l := m.leases[id]
	m.mu.Unlock()
	l.done <- term
	m.publish(api.Event{Type: "TERMINATED", Lease: id})
}

func (m *model) WaitChildren(ctx context.Context, id api.LeaseID, _ api.WaitChildrenRequest) (api.WaitChildrenResponse, error) {
	m.mu.Lock()
	l := m.leases[id]
	m.mu.Unlock()
	select {
	case t := <-l.done:
		return api.WaitChildrenResponse{Results: []api.Termination{t}}, nil
	case <-ctx.Done():
		return api.WaitChildrenResponse{}, ctx.Err()
	}
}

func (m *model) Kill(_ context.Context, id api.LeaseID, _ ...api.KillRequest) (api.Termination, error) {
	m.end(id, api.Termination{Code: api.CodeExternalAbort})
	return api.Termination{}, nil
}

func (m *model) Events(ctx context.Context, fn func(api.Event) error) error {
	c := make(chan api.Event, 64)
	m.mu.Lock()
	m.subs = append(m.subs, c)
	m.mu.Unlock()
	for {
		select {
		case e, ok := <-c:
			if !ok {
				return errors.New("the event stream ended")
			}
			if err := fn(e); err != nil {
				return err
			}
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func (m *model) startsOf(task string) []modelStart {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []modelStart
	for _, s := range m.starts {
		if s.task == task {
			out = append(out, s)
		}
	}
	return out
}

func modelDispatcher(t *testing.T, m *model, memory int64, backfill int) *dispatcher {
	return &dispatcher{api: m, out: io.Discard, kind: "worker", memory: memory, retries: 1,
		backfill: backfill, argv: []string{"worker"}, outDir: t.TempDir()}
}

func numbered(prefix string, n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = fmt.Sprintf("%s%d", prefix, i+1)
	}
	return out
}

// AC1.1: a large task at the head is not starved by small ones. Something
// else holds half the budget for a while, so the 6G task cannot start;
// at most --backfill small ones start past it, and it starts as soon as
// the half comes back, before the rest of the small ones.
func TestDispatchHeadNotStarved(t *testing.T) {
	for _, k := range []int{0, 4} {
		t.Run(fmt.Sprintf("backfill %d", k), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				m := newModel(10 * gb)
				m.hold(5*gb, 20*time.Second)
				m.run = func(task string, _ int, _ api.Lease) (time.Duration, api.Termination) {
					return 5 * time.Second, api.Termination{Code: api.CodeCompleted}
				}
				d := modelDispatcher(t, m, gb, k)
				began := time.Now()
				tasks := append([]string{"big"}, numbered("small", 50)...)
				jobs := make([]*job, len(tasks))
				for i, task := range tasks {
					jobs[i] = &job{idx: i, task: task, label: task, memory: gb, result: taskResult{Task: task}}
				}
				jobs[0].memory = 6 * gb
				results := d.runJobs(t.Context(), jobs)
				big := m.startsOf("big")
				if len(big) != 1 {
					t.Fatalf("big started %d times", len(big))
				}
				before := 0
				for _, s := range m.starts {
					if s.task != "big" && s.at.Before(big[0].at) {
						before++
					}
				}
				if before > k {
					t.Errorf("%d small tasks started before the big one; at most --backfill %d may", before, k)
				}
				if got := big[0].at.Sub(began); got > 21*time.Second {
					t.Errorf("the big task started %v in, though room for it came back at 20s", got)
				}
				for _, r := range results {
					if !r.ok() {
						t.Errorf("%s: %+v", r.Task, r)
					}
				}
			})
		})
	}
}

// AC1.2: a task that ended 413 goes back to its place in the queue: with
// no backfill, nothing that was behind it starts before its retry.
func TestDispatchRetryKeepsPlace(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := newModel(3 * gb)
		m.run = func(task string, attempt int, l api.Lease) (time.Duration, api.Termination) {
			if task == "oom" && attempt == 1 {
				return time.Second, api.Termination{Code: api.CodeOOMLeaseLimit, Peak: l.Envelope.Memory}
			}
			return 5 * time.Second, api.Termination{Code: api.CodeCompleted}
		}
		d := modelDispatcher(t, m, gb, 0)
		results := d.run(t.Context(), append([]string{"oom"}, numbered("t", 10)...))
		oom := m.startsOf("oom")
		if len(oom) != 2 || oom[1].memory != 3*gb/2 {
			t.Fatalf("oom's attempts: %+v", oom)
		}
		failed := oom[0].at.Add(time.Second)
		for _, s := range m.starts {
			if s.task != "oom" && !s.at.Before(failed) && s.at.Before(oom[1].at) {
				t.Errorf("%s started at %v, after oom failed and before its retry at %v", s.task, s.at, oom[1].at)
			}
		}
		if r := results[0]; !r.ok() || r.Attempts != 2 {
			t.Errorf("oom: %+v", r)
		}
	})
}

// AC1.3: 200 tasks that cannot fit cost one request per wake, not one per
// task: over 30 seconds the daemon hears a handful of Acquires, and with
// --memory unset a handful of Availables, never one per waiting task.
func TestDispatchQuietWhileWaiting(t *testing.T) {
	for _, memory := range []int64{2 * gb, 0} {
		t.Run(fmt.Sprintf("memory %d", memory), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				m := newModel(10 * gb)
				m.hold(9*gb, time.Hour)
				d := modelDispatcher(t, m, memory, 4)
				ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
				defer cancel()
				results := d.run(ctx, numbered("t", 200))
				m.mu.Lock()
				acquires, avails := len(m.acquires), m.avails
				m.mu.Unlock()
				// The backoff doubles from 1s to 10s: asks at about 0, 1, 3,
				// 7, 15 and 25 seconds. Allow for the jitter.
				if acquires > 8 {
					t.Errorf("%d Acquires in 30s for 200 waiting tasks; want one per backoff tick", acquires)
				}
				if memory == 0 && avails > acquires {
					t.Errorf("%d Availables for %d Acquires; the suggestion is asked once per pass at most", avails, acquires)
				}
				for _, r := range results {
					if r.Error == nil || r.Error.Code != "interrupted" {
						t.Fatalf("%s: %+v, want interrupted before it started", r.Task, r)
					}
				}
			})
		})
	}
}

// AC1.4: a task ended by the safety net is not asked for again while the
// host is below the reserve line; once it recovers, it is retried at the
// same size.
func TestDispatchWaitsOutTheSafetyNet(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := newModel(4 * gb)
		m.run = func(task string, attempt int, l api.Lease) (time.Duration, api.Termination) {
			if attempt == 1 {
				time.AfterFunc(time.Second, func() { m.shrink(true) }) // short before the net acts, as in subactld
				time.AfterFunc(40*time.Second, func() { m.shrink(false) })
				return 2 * time.Second, api.Termination{Code: api.CodeSafetyNet}
			}
			return 5 * time.Second, api.Termination{Code: api.CodeCompleted}
		}
		d := modelDispatcher(t, m, gb, 4)
		began := time.Now()
		results := d.run(t.Context(), []string{"net"})
		m.mu.Lock()
		for _, at := range m.acquires {
			if d := at.Sub(began); d > 2*time.Second && d < 40*time.Second {
				t.Errorf("Acquire %v in, while the host was below the reserve line", d)
			}
		}
		m.mu.Unlock()
		net := m.startsOf("net")
		if len(net) != 2 || net[1].memory != gb || net[1].at.Sub(began) < 40*time.Second {
			t.Fatalf("attempts of net: %+v", net)
		}
		if r := results[0]; !r.ok() || r.Attempts != 2 {
			t.Errorf("net: %+v", r)
		}
	})
}

// AC1.5: labels are unique, without case, and safe for any list of tasks.
func TestTaskLabelsUnique(t *testing.T) {
	pieces := []string{"foo", "Foo", "foo-2", "foo-3", "FOO-2", "a/b", "a-b", "a b", ".x", "-", "",
		"x-00000000", strings.Repeat("y", 45), strings.Repeat("y", 40), "über", "t-2-2"}
	safe := regexp.MustCompile(`^[A-Za-z0-9._-]+$`)
	r := rand.New(rand.NewPCG(1, 2))
	for range 2000 {
		tasks := make([]string, 1+r.IntN(12))
		for i := range tasks {
			tasks[i] = pieces[r.IntN(len(pieces))]
			if r.IntN(3) == 0 {
				tasks[i] += pieces[r.IntN(len(pieces))]
			}
		}
		labels := taskLabels(tasks)
		seen := map[string]bool{}
		for i, l := range labels {
			low := strings.ToLower(l)
			if seen[low] {
				t.Fatalf("label %q repeats for %q", l, tasks)
			}
			seen[low] = true
			if l != "" && (!safe.MatchString(l) || strings.HasPrefix(l, ".")) {
				t.Fatalf("unsafe label %q for task %q", l, tasks[i])
			}
		}
	}
	if got := taskLabels([]string{"foo", "foo", "foo-2"}); got[0] != "foo" || got[1] != "foo-2" || got[2] == "foo-2" {
		t.Errorf("foo, foo, foo-2: %q", got)
	}
}

// A head that can never fit, because a sibling outside dispatch holds the
// parent's room for good, is given up after --head-wait with an error
// that says why, and the queue goes on.
func TestDispatchHeadWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := newModel(10 * gb)
		m.hold(6*gb, time.Hour)
		d := modelDispatcher(t, m, gb, 2)
		d.headWait = time.Minute
		tasks := append([]string{"big"}, numbered("small", 20)...)
		jobs := make([]*job, len(tasks))
		for i, task := range tasks {
			jobs[i] = &job{idx: i, task: task, label: task, memory: gb, result: taskResult{Task: task}}
		}
		jobs[0].memory = 6 * gb
		began := time.Now()
		results := d.runJobs(t.Context(), jobs)
		if took := time.Since(began); took > 30*time.Minute {
			t.Fatalf("the run took %v: the big task held the queue", took)
		}
		big := results[0]
		if big.Error == nil || big.Error.Code != "unschedulable" {
			t.Fatalf("big: %+v, want unschedulable", big)
		}
		for _, want := range []string{"6GiB would not fit for 1m0s", "an envelope of 10GiB", "0B kept for itself", "6GiB other leases'"} {
			if !strings.Contains(big.Error.Message, want) {
				t.Errorf("the error %q does not say %q", big.Error.Message, want)
			}
		}
		// It was given up at about a minute: the next small task started then.
		var after []time.Duration
		for _, s := range m.starts {
			after = append(after, s.at.Sub(began))
		}
		if len(after) < 3 || after[2] < time.Minute || after[2] > time.Minute+2*time.Second {
			t.Errorf("starts at %v: two small ones past the head (--backfill 2), the third once it is given up at 1m", after)
		}
		for _, r := range results[1:] {
			if !r.ok() {
				t.Errorf("%s: %+v", r.Task, r)
			}
		}
		if len(m.startsOf("big")) != 0 {
			t.Error("big started")
		}
	})
}

// The event stream is opened again when it ends while dispatch runs: a
// sibling that ends after the drop still wakes the loop, well before the
// backoff timer would.
func TestDispatchEventsReconnect(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := newModel(10 * gb)
		m.hold(9*gb, 5*time.Second)
		time.AfterFunc(2*time.Second, m.dropStreams)
		d := modelDispatcher(t, m, 2*gb, 4)
		began := time.Now()
		results := d.run(t.Context(), []string{"t1"})
		s := m.startsOf("t1")
		if len(s) != 1 {
			t.Fatalf("t1 started %d times", len(s))
		}
		// The timer asks at about 0, 1, 3 and 7s; the sibling ends at 5s.
		if at := s[0].at.Sub(began); at < 5*time.Second || at > 5500*time.Millisecond {
			t.Errorf("t1 started %v in; the sibling's end at 5s should have woken the loop", at)
		}
		if !results[0].ok() {
			t.Errorf("t1: %+v", results[0])
		}
	})
}

// A failed suggestion is no room for now, not the task's failure: every
// task waits and is asked for again.
func TestDispatchSuggestionFails(t *testing.T) {
	for _, zero := range []bool{false, true} {
		t.Run(fmt.Sprintf("zero %v", zero), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				m := newModel(10 * gb)
				m.availFails = 3
				if zero {
					// No error, but no suggestion either, for a while.
					m.availFails, m.suggestion = 0, 0
					time.AfterFunc(5*time.Second, func() {
						m.mu.Lock()
						m.suggestion = 2 * gb
						m.mu.Unlock()
					})
				}
				d := modelDispatcher(t, m, 0, 4)
				results := d.run(t.Context(), numbered("t", 8))
				for _, r := range results {
					if !r.ok() || r.Attempts != 1 {
						t.Errorf("%s: %+v", r.Task, r)
					}
				}
			})
		})
	}
}

// A head that would fit once dispatch's own children end is not given up,
// however long they take: only time blocked by other leases counts.
func TestDispatchHeadWaitsForOwnChildren(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := newModel(10 * gb)
		m.run = func(task string, _ int, _ api.Lease) (time.Duration, api.Termination) {
			return 15 * time.Minute, api.Termination{Code: api.CodeCompleted}
		}
		d := modelDispatcher(t, m, gb, 0)
		d.headWait = time.Minute
		tasks := append(numbered("small", 4), "big")
		jobs := make([]*job, len(tasks))
		for i, task := range tasks {
			jobs[i] = &job{idx: i, task: task, label: task, memory: gb, result: taskResult{Task: task}}
		}
		jobs[4].memory = 7 * gb // 10G - 4 x 1G of ours: fits once they end
		began := time.Now()
		results := d.runJobs(t.Context(), jobs)
		if r := results[4]; !r.ok() {
			t.Fatalf("big: %+v, want it run once the small ones ended", r)
		}
		if s := m.startsOf("big"); len(s) != 1 || s[0].at.Sub(began) < 15*time.Minute || s[0].at.Sub(began) > 15*time.Minute+2*time.Second {
			t.Errorf("big started at %v, want at about 15m when the small ones end", s)
		}
	})
}

// held follows our children's growth: after one of ours grows by
// --grow-to, the unschedulable message counts the growth as ours.
func TestDispatchHeldFollowsGrowth(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := newModel(10 * gb)
		m.hold(6*gb, time.Hour)
		m.run = func(task string, _ int, _ api.Lease) (time.Duration, api.Termination) {
			return 30 * time.Minute, api.Termination{Code: api.CodeCompleted}
		}
		d := modelDispatcher(t, m, gb, 0)
		d.headWait = time.Minute
		jobs := []*job{
			{idx: 0, task: "grower", label: "grower", memory: gb, result: taskResult{Task: "grower"}},
			{idx: 1, task: "big", label: "big", memory: 5 * gb, result: taskResult{Task: "big"}},
		}
		time.AfterFunc(10*time.Second, func() { m.grow(m.leaseOf("grower"), 2*gb) })
		results := d.runJobs(t.Context(), jobs)
		big := results[1]
		if big.Error == nil || big.Error.Code != "unschedulable" {
			t.Fatalf("big: %+v, want unschedulable", big)
		}
		if want := "its children hold 8GiB, 2GiB of it this dispatch's and 6GiB other leases'"; !strings.Contains(big.Error.Message, want) {
			t.Errorf("the error %q does not say %q", big.Error.Message, want)
		}
	})
}

// What a pass admits before the head is refused counts as ours: the
// parent's answer already includes it, so it must not be taken for other
// leases' and start the head's timer.
func TestDispatchHeadWaitCountsThisPass(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := newModel(10 * gb)
		m.hold(3*gb, time.Hour) // a sibling: 7G is left for this dispatch
		d := modelDispatcher(t, m, gb, 0)
		d.headWait = time.Minute
		queue := []*job{
			{idx: 0, task: "a", label: "a", memory: gb, result: taskResult{Task: "a"}},
			{idx: 1, task: "b", label: "b", memory: gb, result: taskResult{Task: "b"}},
			// Fits once a and b end: 10G - 3G of the sibling's.
			{idx: 2, task: "big", label: "big", memory: 7 * gb, result: taskResult{Task: "big"}},
		}
		a := admission{d: d, head: -1}
		queue, started := a.pass(t.Context(), queue, 0, 0, func(*job) {})
		if len(started) != 2 || len(queue) != 1 || queue[0].task != "big" {
			t.Fatalf("the pass started %d and left %d; want a and b started, big waiting", len(started), len(queue))
		}
		if !a.since.IsZero() {
			t.Error("the head's timer started, though it fits once this pass's own admissions end")
		}
	})
}
