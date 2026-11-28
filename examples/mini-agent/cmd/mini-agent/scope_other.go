//go:build !linux

package main

import (
	"errors"
	"os/exec"
)

var errNoScope = errors.New("mode scope needs Linux with cgroup v2")

func newScope(string, string, int64) (string, error) { return "", errNoScope }
func startInScope(*exec.Cmd, string) error           { return errNoScope }
func killScope(string)                               {}
