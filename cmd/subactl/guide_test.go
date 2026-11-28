package main

import (
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/zydo/subactl/api"
)

// The guide needs no daemon, explains every code and reason, and names
// only commands that exist.
func TestGuide(t *testing.T) {
	h := harness{t: t, socket: "/nonexistent"}
	code, out, errs := h.cli("guide")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errs)
	}
	if strings.Contains(out, "{{") {
		t.Error("the guide has an unexpanded template action")
	}
	for _, c := range api.Codes() {
		if !strings.Contains(out, "| "+strconv.Itoa(c)+" | `"+api.CodeName(c)+"`") {
			t.Errorf("the guide does not explain code %d", c)
		}
	}
	for _, r := range api.Reasons() {
		if !strings.Contains(out, "| `"+r+"` |") {
			t.Errorf("the guide does not explain reason %s", r)
		}
	}
	// Commands are named in code: fenced blocks and `inline spans`.
	var inCode strings.Builder
	for i, part := range strings.Split(out, "```") {
		if i%2 == 1 {
			inCode.WriteString(part + "\n")
		}
	}
	for _, m := range regexp.MustCompile("`[^`\n]*`").FindAllString(out, -1) {
		inCode.WriteString(m + "\n")
	}
	for _, m := range regexp.MustCompile(`(?:^|[^\[\w])subactl ([a-z][a-z-]*)`).FindAllStringSubmatch(inCode.String(), -1) {
		if _, ok := lookupCommand(m[1]); !ok {
			t.Errorf("the guide names %q, which is not a command", "subactl "+m[1])
		}
	}
}

// Every command answers --help on stdout with exit 0, without a daemon,
// and "subactl help CMD" says the same.
func TestHelpForEveryCommand(t *testing.T) {
	h := harness{t: t, socket: "/nonexistent"}
	for _, name := range commands {
		if name == "help" {
			continue
		}
		code, out, errs := h.cli(name, "--help")
		if code != 0 || !strings.HasPrefix(out, "usage: subactl "+name) || errs != "" {
			t.Errorf("%s --help: exit %d\nstdout: %s\nstderr: %s", name, code, out, errs)
			continue
		}
		if _, out2, _ := h.cli("help", name); out2 != out {
			t.Errorf("help %s differs from %s --help", name, name)
		}
	}
	for _, args := range [][]string{{"--help"}, {"help"}} {
		if code, out, _ := h.cli(args...); code != 0 || out != usage {
			t.Errorf("%v: exit %d, want the usage text on stdout", args, code)
		}
	}
	// Help after "--" belongs to the agent's command, not to subactl.
	if code, out, _ := h.cli("spawn", "--dry-run", "--", "agent", "--help"); strings.HasPrefix(out, "usage:") {
		t.Errorf("spawn passed --help after -- to itself (exit %d)", code)
	}
	// A bad flag is a structured error that points to --help.
	if code, _, errs := h.cli("spawn", "--bogus"); code != 2 || !strings.Contains(errs, "subactl spawn --help") {
		t.Errorf("a bad flag: exit %d, stderr %s", code, errs)
	}
}
