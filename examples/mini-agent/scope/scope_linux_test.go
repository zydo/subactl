package scope

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// On a plain directory a cgroup's control files are ordinary files, which
// is enough to read back what New wrote; the kernel side is in the
// integration test.
func TestNewFiles(t *testing.T) {
	base := t.TempDir()
	dir, err := New(base, "upgrade:dialog", 3500<<20)
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Dir(dir) != base {
		t.Fatalf("scope %s is not under %s", dir, base)
	}
	for name, want := range map[string]string{
		"memory.max":               "3670016000",
		"memory.swap.max":          "0",
		"cgroup.subtree_control":   "+memory +pids",
		Self + "/memory.oom.group": "1",
	} {
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.TrimSpace(string(data)); got != want {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}
	if _, err := New("", "x", 1); err == nil {
		t.Error("a scope without a parent was made")
	}
}
