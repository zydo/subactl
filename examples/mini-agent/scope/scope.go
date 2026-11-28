// Package scope runs a child agent in a cgroup of its own, as a harness
// without subactl would with "systemd-run --scope -p MemoryMax=...": the
// baselines A3 and A4 of the benchmark.
//
// Scopes nest the way subactl's acgroups do. A child's scope is made
// inside the scope of the agent that starts it, so a worker's limit holds
// its fixers too:
//
//	<parent>/<label>-<pid>/        memory.max, memory.swap.max=0
//	<parent>/<label>-<pid>/_self/  the child's own processes; memory.oom.group=1
//	<parent>/<label>-<pid>/<...>/  the scopes of the children it starts
//
// The lead's children go under the base, a cgroup delegated to the lead's
// user. Linux only; elsewhere every call fails.
package scope

import "strings"

// Self is the leaf of a scope that holds the child's own processes.
const Self = "_self"

// parentOf is where a process whose cgroup is own (a path under root, as
// /proc/self/cgroup gives it) makes the scope of a child it starts: in its
// own scope when it runs in one under base, in base otherwise.
func parentOf(root, own, base string) string {
	dir := strings.TrimSuffix(root, "/") + own
	if strings.HasSuffix(dir, "/"+Self) {
		scope := strings.TrimSuffix(dir, "/"+Self)
		if strings.HasPrefix(scope, strings.TrimSuffix(base, "/")+"/") {
			return scope
		}
	}
	return base
}
