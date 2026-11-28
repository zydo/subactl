package scope

import "testing"

func TestParentOf(t *testing.T) {
	const root, base = "/sys/fs/cgroup", "/sys/fs/cgroup/bench/a4-1/user/scopes"
	for own, want := range map[string]string{
		// The lead, outside every scope: its children go in the base.
		"/bench/a4-1/user/lead": base,
		// A worker in its scope's leaf: its fixers go in its scope.
		"/bench/a4-1/user/scopes/upgrade-12/_self": base + "/upgrade-12",
		// A fixer of that worker: one level deeper.
		"/bench/a4-1/user/scopes/upgrade-12/fix-40/_self": base + "/upgrade-12/fix-40",
		// A leaf called _self that is not under the base is not a scope.
		"/elsewhere/x/_self": base,
		// Nor is the base's own name with a suffix.
		"/bench/a4-1/user/scopes-other/y/_self": base,
	} {
		if got := parentOf(root, own, base); got != want {
			t.Errorf("parentOf(%q) = %q, want %q", own, got, want)
		}
	}
}
