//go:build !linux

package scope

import (
	"errors"
	"os/exec"
)

var errNoScope = errors.New("scopes need Linux with cgroup v2")

func Parent(string) (string, error)             { return "", errNoScope }
func New(string, string, int64) (string, error) { return "", errNoScope }
func Start(*exec.Cmd, string) error             { return errNoScope }
func Kill(string)                               {}
func Remove(string)                             {}
