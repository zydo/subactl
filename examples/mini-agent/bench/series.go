// Package bench runs a scenario inside a blast chamber and measures it.
//
// The chamber is an outer cgroup with a hard memory cap. The without
// group is designed to exhaust memory; the cap keeps that inside the
// chamber so the machine survives and the data is complete.
package bench

import (
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"time"
)

// Sample is one reading of the chamber, taken every second.
type Sample struct {
	T        float64 `json:"t"`         // seconds since the lead started
	WS       int64   `json:"ws"`        // working set of the whole chamber, bytes
	AgentsWS int64   `json:"agents_ws"` // working set of the agent tree only
	Pids     int64   `json:"pids"`
	OOMKills int64   `json:"oom_kills"` // processes killed for memory anywhere in the chamber, cumulative
	CapHits  int64   `json:"cap_hits"`  // times the chamber's own cap was hit, cumulative
	// Workers is how many upgrade workers were running, counted by task;
	// nil in series recorded before it was.
	Workers *int `json:"workers,omitempty"`
}

// Summary holds the metrics of one run, named as in the design.
type Summary struct {
	Group         string  `json:"group"`
	Run           int     `json:"run"`
	Scenario      string  `json:"scenario"`
	ChamberBytes  int64   `json:"chamber_bytes"`
	MemBasis      string  `json:"mem_basis"`
	HostPeakWS    float64 `json:"host_peak_ws"`    // GiB
	HostOOM       int64   `json:"host_oom"`        // times the chamber's own cap was hit: the stand-in for a host OOM
	OOMKills      int64   `json:"oom_kills"`       // processes killed for memory anywhere in the chamber, leases' own limits included
	Meltdown      bool    `json:"meltdown"`        // the chamber stopped responding and was killed
	OrphansAfter  int     `json:"orphans_after"`   // processes left 60s after the end
	LeakedWSAfter float64 `json:"leaked_ws_after"` // GiB of working set still charged to the agents' cgroup then
	// What memory the agents' cgroup still holds 60s after the end, in
	// GiB: memory.current; of it the anonymous memory (what processes
	// still hold; the rest is mostly page cache, which the kernel takes
	// back when it needs to) and the shared memory (tmpfs and shm files,
	// which outlive their processes); and the files the lead's user left
	// in /dev/shm and a tmpfs /tmp. Nil in runs made before they were
	// measured.
	MemCurrentAfter *float64 `json:"mem_current_after,omitempty"`
	// How many upgrade workers ran at once, the mean over the run's
	// seconds and the most; nil in runs made before they were counted.
	WorkersMean   *float64 `json:"workers_mean,omitempty"`
	WorkersMax    *int     `json:"workers_max,omitempty"`
	AnonAfter     *float64 `json:"anon_after,omitempty"`
	ShmemAfter    *float64 `json:"shmem_after,omitempty"`
	ShmFilesAfter *float64 `json:"shm_files_after,omitempty"`
	Completion    float64  `json:"completion"` // share of packages upgraded
	Packages      int      `json:"packages"`
	WorkLost      int      `json:"work_lost"` // subtasks killed and redone
	UtilMean      float64  `json:"util_mean"` // mean agent working set / chamber size
	SafetyNet     int      `json:"safety_net_count"`
	Makespan      float64  `json:"makespan"` // minutes
	LeadExit      int      `json:"lead_exit"`
	// Codes counts the leases that ended in this run by termination code
	// (groups B and C).
	Codes map[string]int `json:"codes,omitempty"`
	// WarnedBeforeNet says, for a run in which the safety net fired,
	// whether planners had been sent CAPACITY_SHRUNK before the first
	// lease was terminated. It is absent when the net did not fire.
	WarnedBeforeNet *bool `json:"warned_before_net,omitempty"`
	// External is what became of the external interference process, in
	// runs that have one; ChamberKills, which processes the chamber's own
	// cap killed, from the kernel's log. Nil in runs made before they were
	// recorded.
	External     *External     `json:"external,omitempty"`
	ChamberKills *ChamberKills `json:"chamber_kills,omitempty"`
	// Under subactl: the reserve line subactld ran with, in bytes, and
	// what a shrunk capacity refused (--shrunk-refuses). Nil and empty in
	// runs made before they were recorded.
	Reserve       *int64   `json:"reserve,omitempty"`
	ShrunkRefuses string   `json:"shrunk_refuses,omitempty"`
	OrphanSample  []string `json:"orphan_sample,omitempty"` // a few command lines
}

const gib = float64(1 << 30)

// Summarize fills the series-derived metrics of s.
func Summarize(s *Summary, series []Sample) {
	var sum, workers float64
	counted := 0
	for _, x := range series {
		if x.Workers != nil {
			counted++
			workers += float64(*x.Workers)
			if s.WorkersMax == nil || *x.Workers > *s.WorkersMax {
				n := *x.Workers
				s.WorkersMax = &n
			}
		}
		if g := float64(x.WS) / gib; g > s.HostPeakWS {
			s.HostPeakWS = g
		}
		sum += float64(x.AgentsWS)
		s.HostOOM = max(s.HostOOM, x.CapHits)
		s.OOMKills = max(s.OOMKills, x.OOMKills)
	}
	if len(series) > 0 && s.ChamberBytes > 0 {
		s.UtilMean = sum / float64(len(series)) / float64(s.ChamberBytes)
	}
	if counted > 0 {
		m := workers / float64(counted)
		s.WorkersMean = &m
	}
}

// SeriesWriter appends samples to a JSONL file.
type SeriesWriter struct {
	f   *os.File
	enc *json.Encoder
	All []Sample
}

// NewSeriesWriter creates the file.
func NewSeriesWriter(path string) (*SeriesWriter, error) {
	f, err := os.Create(path)
	if err != nil {
		return nil, err
	}
	return &SeriesWriter{f: f, enc: json.NewEncoder(f)}, nil
}

// Add records one sample.
func (w *SeriesWriter) Add(s Sample) {
	w.All = append(w.All, s)
	_ = w.enc.Encode(s)
}

// Close closes the file.
func (w *SeriesWriter) Close() error { return w.f.Close() }

// Hog allocates memory up to bytes over ramp, holds it for hold, then
// returns. It is the external interference: a process that is not an agent.
// A non-zero oomScoreAdj is set first: -1000 makes it a process the
// kernel's OOM killer never takes, as the user's IDE should be. Zero
// leaves what it inherited.
func Hog(bytes int64, ramp, hold time.Duration, oomScoreAdj int) {
	if oomScoreAdj != 0 {
		if err := os.WriteFile("/proc/self/oom_score_adj", []byte(strconv.Itoa(oomScoreAdj)), 0o644); err != nil {
			fmt.Fprintf(os.Stderr, "hog: oom_score_adj %d: %v\n", oomScoreAdj, err)
			os.Exit(1)
		}
	}
	const chunk = 16 << 20
	n := int(bytes / chunk)
	held := make([][]byte, 0, n)
	pause := time.Duration(0)
	if n > 0 {
		pause = ramp / time.Duration(n)
	}
	for range n {
		buf := make([]byte, chunk)
		for j := 0; j < len(buf); j += 4096 {
			buf[j] = 1
		}
		held = append(held, buf)
		time.Sleep(pause)
	}
	time.Sleep(hold)
	_ = held
}
