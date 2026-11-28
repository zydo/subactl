//go:build integration

package scope

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// The test binary plays the agents: run with SCOPE_TEST_ROLE=worker it is a
// worker in its scope that starts a fixer the way the supervisor does, and
// with SCOPE_TEST_ROLE=hog a fixer that holds 64MiB.
func TestMain(m *testing.M) {
	switch os.Getenv("SCOPE_TEST_ROLE") {
	case "worker":
		os.Exit(worker())
	case "hog":
		b := make([]byte, 64<<20)
		for i := range b {
			b[i] = 1
		}
		fmt.Println("holding")
		time.Sleep(time.Hour)
		_ = b[len(b)-1]
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// worker starts a fixer in a scope of its own, made where Parent says, and
// prints that scope's directory.
func worker() int {
	parent, err := Parent(os.Getenv("SCOPE_TEST_BASE"))
	if err == nil {
		var dir string
		if dir, err = New(parent, "fix", 256<<20); err == nil {
			cmd := exec.Command(os.Args[0])
			cmd.Env = append(os.Environ(), "SCOPE_TEST_ROLE=hog")
			cmd.Stdout = os.Stderr
			if err = Start(cmd, dir); err == nil {
				fmt.Println(dir)
				time.Sleep(time.Hour)
			}
		}
	}
	fmt.Fprintln(os.Stderr, "worker:", err)
	return 1
}

func read(t *testing.T, dir, name string) int64 {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		t.Fatal(err)
	}
	n, err := strconv.ParseInt(strings.TrimSpace(string(data)), 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// base makes a cgroup under the root with the memory controller on for its
// children, standing in for the one the chamber delegates to the lead.
// Inside a container the root may not delegate while it holds processes;
// they are moved to a leaf first, as the chamber does.
func base(t *testing.T) string {
	t.Helper()
	root := cgroupRoot
	if _, err := os.Stat(filepath.Join(root, "cgroup.controllers")); err != nil {
		t.Skip("cgroup v2 is not mounted")
	}
	if os.Geteuid() != 0 {
		t.Skip("needs root")
	}
	enable := func(dir string) error { return write(dir, "cgroup.subtree_control", "+memory +pids") }
	if err := enable(root); errors.Is(err, syscall.EBUSY) {
		leaf := filepath.Join(root, "scope-test-init")
		_ = os.MkdirAll(leaf, 0o755)
		data, _ := os.ReadFile(filepath.Join(root, "cgroup.procs"))
		for _, pid := range strings.Fields(string(data)) {
			_ = write(leaf, "cgroup.procs", pid)
		}
		if err := enable(root); err != nil {
			t.Fatal(err)
		}
	} else if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(root, fmt.Sprintf("scope-test-%d", os.Getpid()))
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { Remove(dir) })
	if err := enable(dir); err != nil {
		t.Fatal(err)
	}
	return dir
}

// A fixer started by a worker is in a scope inside the worker's, and the
// worker's memory.current counts the fixer's memory: an A4 worker's limit
// holds its fixers, as a B worker's lease does. Killing the worker's scope
// ends the fixer and removes both.
func TestIntegrationNestedScope(t *testing.T) {
	b := base(t)
	w, err := New(b, "upgrade", 1<<30)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(os.Args[0])
	cmd.Env = append(os.Environ(), "SCOPE_TEST_ROLE=worker", "SCOPE_TEST_BASE="+b)
	cmd.Stderr = os.Stderr
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := Start(cmd, w); err != nil {
		t.Fatal(err)
	}
	defer func() {
		Kill(w)
		_ = cmd.Wait()
	}()
	line, err := bufio.NewReader(out).ReadString('\n')
	if err != nil {
		t.Fatalf("the worker printed no fixer scope: %v", err)
	}
	fixer := strings.TrimSpace(line)
	if filepath.Dir(fixer) != w {
		t.Fatalf("the fixer's scope %s is not inside the worker's %s", fixer, w)
	}
	if got := read(t, fixer, "memory.max"); got != 256<<20 {
		t.Errorf("the fixer's memory.max is %d", got)
	}
	deadline := time.Now().Add(10 * time.Second)
	for read(t, fixer, "memory.current") < 60<<20 {
		if time.Now().After(deadline) {
			t.Fatalf("the fixer holds only %d bytes", read(t, fixer, "memory.current"))
		}
		time.Sleep(50 * time.Millisecond)
	}
	fixerMem, workerMem, workerOwn := read(t, fixer, "memory.current"), read(t, w, "memory.current"), read(t, filepath.Join(w, Self), "memory.current")
	if workerMem < fixerMem+workerOwn-(1<<20) {
		t.Errorf("the worker's scope holds %d bytes, less than its own %d and its fixer's %d", workerMem, workerOwn, fixerMem)
	}
	t.Logf("worker scope %d bytes: its own %d, its fixer's %d", workerMem, workerOwn, fixerMem)

	Kill(w)
	if _, err := os.Stat(w); !os.IsNotExist(err) {
		t.Errorf("the worker's scope is still there after Kill: %v", err)
	}
}
