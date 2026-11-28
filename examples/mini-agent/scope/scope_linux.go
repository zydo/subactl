package scope

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const cgroupRoot = "/sys/fs/cgroup"

// Parent is where the calling process makes a child's scope: in its own
// scope when it runs in one under base, in base otherwise.
func Parent(base string) (string, error) {
	if base == "" {
		return "", errors.New("no base: scopes need a cgroup delegated to this user")
	}
	data, err := os.ReadFile("/proc/self/cgroup")
	if err != nil {
		return "", err
	}
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if own, ok := strings.CutPrefix(line, "0::"); ok {
			return parentOf(cgroupRoot, own, base), nil
		}
	}
	return "", errors.New("no cgroup v2 entry in /proc/self/cgroup")
}

func write(dir, name, value string) error {
	return os.WriteFile(filepath.Join(dir, name), []byte(value), 0o644)
}

// New makes a scope for one child under parent, with memory as its limit,
// and the kernel told to end all of the child's own processes together
// when it hits it. It returns the scope's directory.
func New(parent, label string, memory int64) (string, error) {
	if parent == "" {
		return "", errors.New("no parent: scopes need a cgroup delegated to this user")
	}
	dir := filepath.Join(parent, fmt.Sprintf("%s-%d", label, os.Getpid()))
	if err := os.Mkdir(dir, 0o755); err != nil {
		return "", fmt.Errorf("scope: %w", err)
	}
	fail := func(err error) (string, error) {
		Remove(dir)
		return "", fmt.Errorf("scope %s: %w", dir, err)
	}
	if err := write(dir, "memory.max", strconv.FormatInt(memory, 10)); err != nil {
		return fail(err)
	}
	_ = write(dir, "memory.swap.max", "0") // not every kernel has swap accounting
	// The child's own processes go in a leaf, so that the scopes of its
	// children can sit beside them, inside its limit.
	if err := write(dir, "cgroup.subtree_control", "+memory +pids"); err != nil {
		return fail(err)
	}
	self := filepath.Join(dir, Self)
	if err := os.Mkdir(self, 0o755); err != nil {
		return fail(err)
	}
	if err := write(self, "memory.oom.group", "1"); err != nil {
		return fail(err)
	}
	return dir, nil
}

// Start starts cmd in the scope's own leaf from its first instruction.
func Start(cmd *exec.Cmd, dir string) error {
	f, err := os.Open(filepath.Join(dir, Self))
	if err != nil {
		return err
	}
	defer f.Close()
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.UseCgroupFD, cmd.SysProcAttr.CgroupFD = true, int(f.Fd())
	if err := cmd.Start(); err != nil {
		Kill(dir)
		return err
	}
	return nil
}

// Kill kills everything in the scope, its children's scopes included, and
// removes it.
func Kill(dir string) {
	_ = write(dir, "cgroup.kill", "1")
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		data, err := os.ReadFile(filepath.Join(dir, "cgroup.events"))
		if err != nil || strings.Contains(string(data), "populated 0") {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	Remove(dir)
}

// Remove removes the scope and the scopes inside it, deepest first. A
// cgroup's control files cannot be removed, only its directory once it
// has no children and no processes.
func Remove(dir string) {
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if e.IsDir() {
			Remove(filepath.Join(dir, e.Name()))
		}
	}
	if err := os.Remove(dir); err != nil && !errors.Is(err, os.ErrNotExist) {
		fmt.Fprintf(os.Stderr, "mini-agent: scope %s not removed: %v\n", dir, err)
	}
}
