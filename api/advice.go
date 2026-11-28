package api

// Advice is what a termination code or a refusal reason means to the
// planner that sees it, and how it usually reacts. It is the one place this
// text is written: "subactl guide" prints it, and so can any harness that
// wants to explain an outcome to its model.
type Advice struct {
	Meaning  string `json:"meaning"`
	Reaction string `json:"reaction"`
}

var codeAdvice = map[int]Advice{
	CodeCompleted:       {"completed", "none"},
	CodeReleased:        {"released by its planner", "none"},
	CodeWallExceeded:    {"exceeded its wall-time limit", "a longer limit, or fix what runs away"},
	CodeIdleReaped:      {"finished or silent, and not collected in time", "collect results sooner"},
	CodeOOMLeaseLimit:   {"exceeded its memory limit", "retry once with more memory, above its peak, or split the task; the same request fails again"},
	CodeOutputExceeded:  {"exceeded its output limit", "a larger limit, or fix what runs away"},
	CodeEscapeDetected:  {"a process left its group and was caught", "do not detach processes"},
	CodeKilled:          {"you, or an ancestor, ended it", "none"},
	CodeSubactlInternal: {"subactl itself failed", "tell the user"},
	CodeParentDied:      {"its parent ended", "none; it went with the tree"},
	CodeSafetyNet:       {"the machine ran short and it was chosen", "retry later, at the same size; not the task's fault"},
	CodeReapIncomplete:  {"subactl could not confirm that every process ended", "tell the user"},
	CodeExternalAbort:   {"exited with an error, crashed, or was killed from outside", "read its output and exit_code or signal, then retry"},
}

// CodeAdvice returns the advice for a termination code; it is empty for an
// unknown code.
func CodeAdvice(code int) Advice { return codeAdvice[code] }

var reasonAdvice = map[string]Advice{
	ReasonParentBudget:           {"your own limit has no room for this", "wait for a child to end, ask for less, or end a child"},
	ReasonMemBudget:              {"the machine has no unallocated room", "wait for a child to end, ask for less, end a child, or tell the user"},
	ReasonCapacityShrunk:         {"other load took the room; nothing new is admitted", "wait; do not retry in a tight loop"},
	ReasonBelowUsage:             {"a limit cannot go below current use plus a margin", "pick a higher value"},
	ReasonBelowAllocated:         {"a limit cannot go below what its children already hold", "end or shrink a child first"},
	ReasonEnforcementUnavailable: {"you required an enforcement level (--require-memory) this machine cannot give", "drop the requirement or tell the user"},
	ReasonParentNotRunning:       {"the lease you named as parent is not running", "spawn from a running lease"},
}

// ReasonAdvice returns the advice for a refusal reason; it is empty for an
// unknown reason.
func ReasonAdvice(reason string) Advice { return reasonAdvice[reason] }

// reasonOrder is the order in which reasons are explained: the ones an
// agent meets most often first.
var reasonOrder = []string{
	ReasonParentBudget, ReasonMemBudget, ReasonCapacityShrunk, ReasonBelowUsage,
	ReasonBelowAllocated, ReasonEnforcementUnavailable, ReasonParentNotRunning,
}

// Reasons returns every refusal reason, the most common first.
func Reasons() []string { return append([]string(nil), reasonOrder...) }
