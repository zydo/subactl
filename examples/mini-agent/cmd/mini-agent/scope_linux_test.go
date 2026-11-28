package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// AC2.1: newScope writes the envelope as memory.max and asks the kernel to
// end the whole cgroup at it (memory.oom.group). On a plain directory the
// control files are ordinary files, which is enough to read back what was
// written; the kernel side is exercised by the benchmark itself.
func TestNewScopeFiles(t *testing.T) {
	base := t.TempDir()
	dir, err := newScope(base, "upgrade:dialog", 3500<<20)
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Dir(dir) != base {
		t.Fatalf("scope %s is not under %s", dir, base)
	}
	for name, want := range map[string]string{"memory.max": "3670016000", "memory.oom.group": "1", "memory.swap.max": "0"} {
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.TrimSpace(string(data)); got != want {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}
	if _, err := newScope("", "x", 1); err == nil {
		t.Error("a scope without a delegated base was made")
	}
}
