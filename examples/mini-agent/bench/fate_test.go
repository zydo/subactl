package bench

import (
	"os/exec"
	"syscall"
	"testing"
	"time"
)

// A hog the kernel SIGKILLs is recorded as killed, with the time it
// ended; one that finishes, as not killed; one the bench ends, as neither.
func TestExternalFate(t *testing.T) {
	start := time.Now()
	hog := exec.Command("sleep", "30")
	if err := hog.Start(); err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond)
	if err := hog.Process.Signal(syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	_ = hog.Wait()
	ended := time.Now()
	e := externalFate(hog.ProcessState, start, ended, false)
	if !e.Killed || e.Signal != "killed" || e.ByBench {
		t.Fatalf("a SIGKILLed hog: %+v, want killed by SIGKILL", e)
	}
	if want := ended.Sub(start).Seconds(); e.EndedAt < 0.2 || e.EndedAt > want {
		t.Fatalf("ended at %.2fs, want between 0.2 and %.2f", e.EndedAt, want)
	}
	if e := externalFate(hog.ProcessState, start, ended, true); e.Killed || !e.ByBench {
		t.Fatalf("killed by the bench at the end: %+v", e)
	}

	done := exec.Command("true")
	if err := done.Run(); err != nil {
		t.Fatal(err)
	}
	if e := externalFate(done.ProcessState, start, time.Now(), false); e.Killed || e.ByBench || e.ExitCode != 0 {
		t.Fatalf("a hog that finished: %+v", e)
	}
}

func TestChamberKills(t *testing.T) {
	lines := []string{
		// The chamber's cap, the hog.
		"[  362.1] oom-kill:constraint=CONSTRAINT_MEMCG,nodemask=(null),cpuset=/,mems_allowed=0,oom_memcg=/system.slice/docker-1.scope/subactl-bench/a4-17-1,task_memcg=/system.slice/docker-1.scope/subactl-bench/a4-17-1/external,task=bench,pid=811,uid=0",
		// The chamber's cap, an agent in a worker's _self.
		"oom-kill:constraint=CONSTRAINT_MEMCG,nodemask=(null),cpuset=/,mems_allowed=0,oom_memcg=/subactl-bench/a4-17-1,task_memcg=/subactl-bench/a4-17-1/user/scopes/w1/_self,task=node,pid=900,uid=1000",
		// A worker's own limit: not the chamber's.
		"oom-kill:constraint=CONSTRAINT_MEMCG,nodemask=(null),cpuset=/,mems_allowed=0,oom_memcg=/subactl-bench/a4-17-1/user/scopes/w1,task_memcg=/subactl-bench/a4-17-1/user/scopes/w1/_self,task=node,pid=901,uid=1000",
		// Another chamber whose name has this one as a prefix.
		"oom-kill:constraint=CONSTRAINT_MEMCG,nodemask=(null),cpuset=/,mems_allowed=0,oom_memcg=/subactl-bench/a4-17-10,task_memcg=/subactl-bench/a4-17-10/external,task=bench,pid=902,uid=0",
		"Memory cgroup out of memory: Killed process 811 (bench)",
	}
	var kills []OOMKill
	for _, l := range lines {
		if k, ok := parseOOMKill(l); ok {
			kills = append(kills, k)
		}
	}
	if len(kills) != 4 || kills[0].Task != "bench" || kills[0].PID != 811 {
		t.Fatalf("parsed %+v", kills)
	}
	if c := chamberKills(kills, "a4-17-1"); c != (ChamberKills{External: 1, Agents: 1}) {
		t.Fatalf("chamber kills %+v, want 1 external and 1 agent", c)
	}
}
