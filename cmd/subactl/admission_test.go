package main

import (
	"context"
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
)

const gb = int64(1) << 30

// model is subactld as dispatch sees it, for tests in a synctest bubble:
// a parent with a fixed budget that never oversells, children that run
// for a fixed time, and counts of every request. Memory held by anything
// else, a sibling or the outside world, is taken with hold.
type model struct {
	mu       sync.Mutex
	budget   int64
	used     int64
	next     int
	leases   map[api.LeaseID]*modelLease
	shrunk   bool // the host is below the reserve line
	subs     []chan api.Event
	acquires []time.Time
	avails   int
	// run says how long a task's attempt runs and how it ends.
	run    func(task string, attempt int, l api.Lease) (time.Duration, api.Termination)
	starts []modelStart
	tries  map[string]int
}

type modelLease struct {
	ls   api.Lease
	task string
	done chan api.Termination
	term *api.Termination
}

type modelStart struct {
	task   string
	at     time.Time
	memory int64
}

func newModel(budget int64) *model {
	return &model{budget: budget, leases: map[api.LeaseID]*modelLease{}, tries: map[string]int{},
		run: func(string, int, api.Lease) (time.Duration, api.Termination) {
			return 5 * time.Second, api.Termination{Code: api.CodeCompleted}
		}}
}

// hold takes mem of the budget now and gives it back after d.
func (m *model) hold(mem int64, d time.Duration) {
	m.mu.Lock()
	m.used += mem
	m.mu.Unlock()
	time.AfterFunc(d, func() {
		m.mu.Lock()
		m.used -= mem
		m.mu.Unlock()
		m.publish(api.Event{Type: "TERMINATED"})
	})
}

func (m *model) setShrunk(v bool) {
	m.mu.Lock()
	m.shrunk = v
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

func (m *model) Acquire(_ context.Context, req api.AcquireRequest) (api.Lease, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.acquires = append(m.acquires, time.Now())
	if m.shrunk {
		return api.Lease{}, &api.Error{Code: api.ErrRejected, Reason: api.ReasonCapacityShrunk, Message: "shrunk"}
	}
	if req.Envelope.Memory > m.budget-m.used {
		return api.Lease{}, &api.Error{Code: api.ErrRejected, Reason: api.ReasonParentBudget, Message: "no room"}
	}
	m.used += req.Envelope.Memory
	m.next++
	ls := api.Lease{ID: api.LeaseID(fmt.Sprintf("ls_%d", m.next)), Envelope: req.Envelope}
	m.leases[ls.ID] = &modelLease{ls: ls, done: make(chan api.Termination, 1)}
	return ls, nil
}

func (m *model) Available(context.Context, api.LeaseID, ...string) (api.Available, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.avails++
	return api.Available{Suggest: map[string]api.Suggestion{"worker": {Memory: 2 * gb}}}, nil
}

func (m *model) Lease(context.Context, api.LeaseID) (api.Lease, error) {
	return api.Lease{ID: "ls_parent", Envelope: api.Envelope{Memory: m.budget}}, nil
}

func (m *model) Host(context.Context) (api.Host, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return api.Host{BelowReserve: m.shrunk}, nil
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

func (m *model) end(id api.LeaseID, term api.Termination) {
	m.mu.Lock()
	l := m.leases[id]
	if l.term != nil {
		m.mu.Unlock()
		return
	}
	term.Lease, term.Limit = id, l.ls.Envelope.Memory
	l.term = &term
	m.used -= l.ls.Envelope.Memory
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
		case e := <-c:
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
				time.AfterFunc(2*time.Second, func() { m.setShrunk(true) })
				time.AfterFunc(40*time.Second, func() { m.setShrunk(false) })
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
