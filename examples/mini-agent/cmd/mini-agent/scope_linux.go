package main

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

// newScope makes a cgroup for one child under base, which must be
// delegated to this user, with memory.max set and the kernel told to end
// all of the child's processes together when it hits it.
func newScope(base, label string, memory int64) (string, error) {
	if base == "" {
		return "", fmt.Errorf("mode scope needs %s, a cgroup delegated to this user", envScopeBase)
	}
	dir := filepath.Join(base, fmt.Sprintf("%s-%d", label, os.Getpid()))
	if err := os.Mkdir(dir, 0o755); err != nil {
		return "", fmt.Errorf("scope: %w", err)
	}
	for name, v := range map[string]string{
		"memory.max":       strconv.FormatInt(memory, 10),
		"memory.swap.max":  "0",
		"memory.oom.group": "1",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(v), 0o644); err != nil && name != "memory.swap.max" {
			_ = os.Remove(dir)
			return "", fmt.Errorf("scope: %s: %w", name, err)
		}
	}
	return dir, nil
}

// startInScope starts cmd inside the scope from its first instruction.
func startInScope(cmd *exec.Cmd, dir string) error {
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer f.Close()
	cmd.SysProcAttr = &syscall.SysProcAttr{UseCgroupFD: true, CgroupFD: int(f.Fd())}
	if err := cmd.Start(); err != nil {
		killScope(dir)
		return err
	}
	return nil
}

// killScope kills everything in the scope and removes it.
func killScope(dir string) {
	_ = os.WriteFile(filepath.Join(dir, "cgroup.kill"), []byte("1"), 0o644)
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		data, err := os.ReadFile(filepath.Join(dir, "cgroup.procs"))
		if err != nil || strings.TrimSpace(string(data)) == "" {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if err := os.Remove(dir); err != nil && !errors.Is(err, os.ErrNotExist) {
		fmt.Fprintf(os.Stderr, "mini-agent: scope %s not removed: %v\n", dir, err)
	}
}
