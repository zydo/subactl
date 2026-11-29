package bench

import (
	"os"
	"strings"
	"syscall"
	"time"
)

// External is what became of the external interference process in one
// run: the scenario's hog, which on a real machine is the user's IDE or
// browser, a process the user does not want to lose.
type External struct {
	// Killed is set when it ended by a signal before the bench ended it,
	// in practice the kernel's OOM killer; Signal names the signal.
	Killed bool   `json:"killed"`
	Signal string `json:"signal,omitempty"`
	// ExitCode is its exit status when it exited on its own.
	ExitCode int `json:"exit_code"`
	// EndedAt is when it ended, in seconds since the lead started.
	EndedAt float64 `json:"ended_at"`
	// ByBench is set when the bench ended it at the end of the run, still
	// holding its memory: neither killed nor finished.
	ByBench bool `json:"by_bench,omitempty"`
	// OOMKill is oom_kill in its leaf's memory.events.local: how many of
	// its processes an OOM killer ended.
	OOMKill int64 `json:"oom_kill"`
	// OOMScoreAdj is the oom_score_adj it ran with.
	OOMScoreAdj int `json:"oom_score_adj"`
}

// externalFate reads the fate of the hog from its process state once
// Wait has returned. start is when the lead started, ended when Wait
// returned, and benchDone whether the bench was already ending the run.
func externalFate(st *os.ProcessState, start, ended time.Time, benchDone bool) External {
	e := External{EndedAt: ended.Sub(start).Seconds()}
	if st == nil {
		return e
	}
	ws, ok := st.Sys().(syscall.WaitStatus)
	switch {
	case ok && ws.Signaled() && benchDone:
		e.ByBench, e.Signal = true, ws.Signal().String()
	case ok && ws.Signaled():
		e.Killed, e.Signal = true, ws.Signal().String()
	default:
		e.ExitCode = st.ExitCode()
	}
	return e
}

// OOMKill is one kill by an OOM killer, as the kernel logs it.
type OOMKill struct {
	T float64 `json:"t"` // seconds since the lead started, as read
	// OOMMemcg is the cgroup whose limit was hit, TaskMemcg the cgroup of
	// the process killed, as the kernel prints them: from the root of the
	// whole hierarchy, so inside a container they have a prefix.
	OOMMemcg  string `json:"oom_memcg"`
	TaskMemcg string `json:"task_memcg"`
	Task      string `json:"task"`
	PID       int    `json:"pid"`
}

// parseOOMKill reads the kernel's one-line summary of an OOM kill, e.g.
//
//	oom-kill:constraint=CONSTRAINT_MEMCG,nodemask=(null),cpuset=/,mems_allowed=0,oom_memcg=/a/b,task_memcg=/a/b/c,task=hog,pid=12,uid=0
//
// and reports whether the line is one.
func parseOOMKill(line string) (OOMKill, bool) {
	_, rest, ok := strings.Cut(line, "oom-kill:")
	if !ok {
		return OOMKill{}, false
	}
	var k OOMKill
	for f := range strings.SplitSeq(rest, ",") {
		key, v, _ := strings.Cut(f, "=")
		switch key {
		case "oom_memcg":
			k.OOMMemcg = v
		case "task_memcg":
			k.TaskMemcg = v
		case "task":
			k.Task = v
		case "pid":
			k.PID = atoi(v)
		}
	}
	return k, k.OOMMemcg != ""
}

func atoi(s string) int {
	n := 0
	for _, c := range s {
		if c < '0' || c > '9' {
			return n
		}
		n = n*10 + int(c-'0')
	}
	return n
}

// ChamberKills counts the kills by the chamber's own cap, by the leaf of
// the process killed: the external process, or the agents.
type ChamberKills struct {
	External int `json:"external"`
	Agents   int `json:"agents"`
}

// chamberKills counts, of the kills logged, those whose limit was the
// chamber's own (a cgroup path ending in /name) and where each victim was.
func chamberKills(kills []OOMKill, name string) ChamberKills {
	var c ChamberKills
	for _, k := range kills {
		if !strings.HasSuffix(k.OOMMemcg, "/"+name) {
			continue
		}
		if strings.Contains(k.TaskMemcg+"/", "/"+name+"/external/") {
			c.External++
		} else {
			c.Agents++
		}
	}
	return c
}
