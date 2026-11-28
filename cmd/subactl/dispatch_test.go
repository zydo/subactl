package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zydo/subactl/api"
	"github.com/zydo/subactl/internal/backend"
)

// workers plays the children of a dispatch on the fake backend. The last
// argument is the task: "oom" goes over its limit on its first attempt,
// "crash" exits 1, anything else succeeds after a moment.
type workers struct {
	f       *backend.Fake
	mu      sync.Mutex
	running int
	peak    int
	argv    map[string][]string
	limits  map[string][]int64
}

func (w *workers) onSpawn(lease api.LeaseID, cmd backend.Cmd) {
	if len(cmd.Argv) == 0 || cmd.Argv[0] != "worker" {
		return // the lead
	}
	task := cmd.Argv[len(cmd.Argv)-1]
	w.mu.Lock()
	w.running++
	w.peak = max(w.peak, w.running)
	w.argv[task] = cmd.Argv
	w.limits[task] = append(w.limits[task], w.f.Limits(lease).Memory)
	first := len(w.limits[task]) == 1
	w.mu.Unlock()
	time.Sleep(30 * time.Millisecond)
	w.mu.Lock()
	w.running--
	w.mu.Unlock()
	switch {
	case task == "oom" && first:
		w.f.OOM(lease)
	case task == "crash":
		w.f.Exit(lease, backend.ExitStatus{Code: 1})
	default:
		w.f.Exit(lease, backend.ExitStatus{})
	}
}

func dispatchHarness(t *testing.T) (harness, *workers, string) {
	w := &workers{argv: map[string][]string{}, limits: map[string][]int64{}}
	socket, f := daemonOnSocket(t, func(f *backend.Fake) { f.OnSpawn = w.onSpawn })
	w.f = f
	h := harness{t: t, socket: socket}
	if os.Getuid() == 0 {
		h.uid = []string{"--uid", "1000"}
	}
	var lead api.Lease
	h.ok(&lead, append(append([]string{"run", "--wait=false"}, h.uid...), "--memory", "3G", "--", "agent")...)
	return h, w, string(lead.ID)
}

func writeTasks(t *testing.T, lines ...string) string {
	p := filepath.Join(t.TempDir(), "tasks.txt")
	if err := os.WriteFile(p, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func readResult(t *testing.T, dir, label string) taskResult {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, label+".json"))
	if err != nil {
		t.Fatal(err)
	}
	var r taskResult
	if err := json.Unmarshal(data, &r); err != nil {
		t.Fatal(err)
	}
	return r
}

// Every task runs, no more at once than the lead's memory allows, each
// with the task in place of {}; each result is in its own file and on a
// line of stdout.
func TestDispatchFillsMemory(t *testing.T) {
	h, w, lead := dispatchHarness(t)
	out := t.TempDir()
	tasks := writeTasks(t, "a", "b", "# a comment", "", "c", "d", "e", "f")
	code, stdout, stderr := h.cli("dispatch", "--parent", lead, "--memory", "1G", "--out", out, "--from", tasks, "--", "worker", "--in={}.md", "{}")
	if code != 0 {
		t.Fatalf("exit %d\n%s\n%s", code, stdout, stderr)
	}
	if n := strings.Count(stdout, "\n"); n != 6 {
		t.Errorf("%d lines on stdout, want one per task:\n%s", n, stdout)
	}
	if w.peak > 3 || w.peak < 2 {
		t.Errorf("at most %d ran at once; the lead has room for 3", w.peak)
	}
	if got := w.argv["a"]; !reflect.DeepEqual(got, []string{"worker", "--in=a.md", "a"}) {
		t.Errorf("the command of task a: %v", got)
	}
	for _, task := range []string{"a", "b", "c", "d", "e", "f"} {
		if r := readResult(t, out, task); !r.ok() || r.Attempts != 1 || r.Termination.Kind != "worker" {
			t.Errorf("%s: %+v", task, r)
		}
	}
}

// A task over its limit is tried again with more memory; one that crashed
// is not; the exit status says not all of them succeeded.
func TestDispatchRetries(t *testing.T) {
	h, w, lead := dispatchHarness(t)
	out := t.TempDir()
	code, stdout, stderr := h.cli("dispatch", "--parent", lead, "--memory", "1G", "--out", out, "--from", writeTasks(t, "oom", "crash"), "--", "worker")
	if code != 3 {
		t.Fatalf("exit %d, want 3\n%s\n%s", code, stdout, stderr)
	}
	oom := readResult(t, out, "oom")
	if !oom.ok() || oom.Attempts != 2 {
		t.Errorf("oom: %+v", oom)
	}
	if l := w.limits["oom"]; len(l) != 2 || l[1] <= l[0] {
		t.Errorf("oom's limits over its attempts: %v", l)
	}
	if crash := readResult(t, out, "crash"); crash.Attempts != 1 || crash.Termination == nil || crash.Termination.Code != api.CodeExternalAbort {
		t.Errorf("crash: %+v", crash)
	}
	// Without retries the first 413 is the result.
	w.mu.Lock()
	w.limits = map[string][]int64{}
	w.mu.Unlock()
	out = t.TempDir()
	h.cli("dispatch", "--parent", lead, "--memory", "1G", "--retries", "0", "--out", out, "--from", writeTasks(t, "oom"), "--", "worker")
	if r := readResult(t, out, "oom"); r.Attempts != 1 || r.Termination.Code != api.CodeOOMLeaseLimit {
		t.Errorf("oom without retries: %+v", r)
	}
}

// A task that can never fit is reported at once instead of waiting
// forever; the others run.
func TestDispatchNeverFits(t *testing.T) {
	h, _, lead := dispatchHarness(t)
	out := t.TempDir()
	done := make(chan int)
	go func() {
		code, _, _ := h.cli("dispatch", "--parent", lead, "--memory", "4G", "--out", out, "--from", writeTasks(t, "big"), "--", "worker")
		done <- code
	}()
	select {
	case code := <-done:
		if code != 3 {
			t.Fatalf("exit %d, want 3", code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("dispatch waited for room that can never be there")
	}
	if r := readResult(t, out, "big"); r.Error == nil || r.Error.Reason != api.ReasonParentBudget || !strings.Contains(r.Error.Message, "can never get") {
		t.Errorf("big: %+v", r)
	}
}

func TestTaskArgvAndLabels(t *testing.T) {
	if got := taskArgv([]string{"w", "--in={}.md", "{}"}, "t1"); !reflect.DeepEqual(got, []string{"w", "--in=t1.md", "t1"}) {
		t.Errorf("taskArgv with {}: %v", got)
	}
	if got := taskArgv([]string{"w", "-v"}, "t1"); !reflect.DeepEqual(got, []string{"w", "-v", "t1"}) {
		t.Errorf("taskArgv without {}: %v", got)
	}
	labels := taskLabels([]string{"pkg-a", "pkg-a", "fix the dialog/tests", strings.Repeat("x", 50), "..hidden"})
	if labels[0] != "pkg-a" || labels[1] != "pkg-a-2" {
		t.Errorf("repeated tasks: %v", labels)
	}
	for _, l := range labels[2:] {
		if strings.ContainsAny(l, "/ ") || len(l) > 41 || strings.HasPrefix(l, ".") {
			t.Errorf("unsafe label %q", l)
		}
	}
}

// --detach returns at once with where to look, and the dispatch it left
// behind runs every task to its end.
func TestDispatchDetach(t *testing.T) {
	h, _, lead := dispatchHarness(t)
	bin := filepath.Join(t.TempDir(), "subactl")
	if out, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	out := t.TempDir()
	cmd := exec.Command(bin, "--socket", h.socket, "dispatch", "--detach", "--parent", lead, "--memory", "1G", "--wall", "5m",
		"--out", out, "--from", writeTasks(t, "a", "b", "c", "d"), "--", "worker", "{}")
	began := time.Now()
	stdout, err := cmd.Output()
	if err != nil {
		t.Fatalf("%v: %s", err, stdout)
	}
	var started struct {
		Pid   int    `json:"pid"`
		Tasks int    `json:"tasks"`
		Log   string `json:"log"`
	}
	if err := json.Unmarshal(stdout, &started); err != nil || started.Pid == 0 || started.Tasks != 4 {
		t.Fatalf("detach printed %s (%v)", stdout, err)
	}
	if d := time.Since(began); d > 2*time.Second {
		t.Errorf("detach took %v to return", d)
	}
	deadline := time.Now().Add(10 * time.Second)
	for _, task := range []string{"a", "b", "c", "d"} {
		for {
			if _, err := os.Stat(filepath.Join(out, task+".json")); err == nil {
				break
			}
			if time.Now().After(deadline) {
				log, _ := os.ReadFile(started.Log)
				t.Fatalf("no result for %s; the log:\n%s", task, log)
			}
			time.Sleep(20 * time.Millisecond)
		}
		if r := readResult(t, out, task); !r.ok() || r.Termination.Limit != 1<<30 {
			t.Errorf("%s: %+v", task, r)
		}
	}
}
