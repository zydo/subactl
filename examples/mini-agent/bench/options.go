package bench

import (
	"time"

	"github.com/zydo/subactl/examples/mini-agent/scenarios"
)

// Options describes one run.
type Options struct {
	Group        string // A, B, C or L
	RunIndex     int
	ScenarioPath string
	Scenario     *scenarios.Scenario
	Mode         string // mini-agent mode: without, with, cap, scope or capscope
	// Cap is how many of the lead's children run at once in the modes cap
	// and capscope; 0 leaves mini-agent's default (4 and 3).
	Cap int
	// LeadMax gives the lead, under subactl, all that subactld admits on
	// the chamber: its effective capacity at start (groups B-max, C-max,
	// B-victim) instead of the scenario's lead envelope.
	LeadMax bool
	// OnLimit is passed to subactld as --on-limit when set (B-victim).
	OnLimit string
	// ShrunkRefuses is passed to subactld as --shrunk-refuses when set:
	// "top" for the groups whose lead holds the whole capacity, which
	// otherwise could start no child once external use grows at all.
	ShrunkRefuses string
	MiniAgent     string // path of the mini-agent binary
	Self          string // path of the bench binary, for the interference process
	OutDir        string // where this run's files go
	WorkDir       string // working directory of the lead
	Base          string // parent cgroup of the chambers
	ChamberBytes  int64
	UID, GID      int    // the lead never runs as root
	Home          string // HOME of that user
	// With subactl (groups B and C): where subactld and subactl are, the
	// reserve line inside the chamber, the daemon's state directory, the
	// group that may use its socket, and whether workers size themselves
	// from history.
	BinDir      string
	Reserve     int64
	StateDir    string
	SocketGroup string
	Adaptive    bool
	Settle      time.Duration
	// Brain and Provider are the lead's: "scripted", or "real" with an
	// endpoint whose key is in the environment.
	Brain, Provider string
	Log             func(format string, a ...any)
}
