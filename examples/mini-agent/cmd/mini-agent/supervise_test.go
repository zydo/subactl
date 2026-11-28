package main

import (
	"testing"
	"time"

	"github.com/zydo/subactl/examples/mini-agent/scenarios"
)

// AC2.1: in capscope only the lead's children take a slot, there are 3 by
// default, and a fourth child waits until one is released.
func TestCapscopeSlots(t *testing.T) {
	if !holdsSlot(1) || holdsSlot(2) || holdsSlot(3) {
		t.Fatal("only the lead's children (depth 1) take a slot; a worker's fixer must not wait for its worker's slot")
	}
	if defaultCap("capscope") != 3 || defaultCap("cap") != 4 {
		t.Fatalf("default caps: capscope %d, cap %d", defaultCap("capscope"), defaultCap("cap"))
	}
	t.Setenv(envCap, "")
	dir := t.TempDir()
	var releases []func()
	for range 3 {
		r, err := takeSlot(dir, defaultCap("capscope"))
		if err != nil {
			t.Fatal(err)
		}
		releases = append(releases, r)
	}
	got := make(chan func(), 1)
	go func() {
		r, err := takeSlot(dir, defaultCap("capscope"))
		if err != nil {
			t.Error(err)
		}
		got <- r
	}()
	select {
	case <-got:
		t.Fatal("a fourth child got a slot while three were held")
	case <-time.After(600 * time.Millisecond):
	}
	releases[1]()
	select {
	case r := <-got:
		r()
	case <-time.After(2 * time.Second):
		t.Fatal("the fourth child did not get the slot that was released")
	}
	releases[0]()
	releases[2]()

	// MINI_AGENT_CAP overrides the default.
	t.Setenv(envCap, "1")
	r, err := takeSlot(t.TempDir(), 3)
	if err != nil {
		t.Fatal(err)
	}
	defer r()
}

// AC2.1: a child's cgroup gets the scenario's envelope for its kind.
func TestScopeMemory(t *testing.T) {
	sc := &scenarios.Scenario{Envelopes: map[string]int64{"upgrade": 3500 << 20, "fix": 1 << 30}}
	for task, want := range map[string]int64{
		"upgrade:dialog": 3500 << 20,
		"fix:dialog":     1 << 30,
		"runaway":        1 << 30, // no kind in the scenario: 1GiB
	} {
		if got := scopeMemory(sc, task); got != want {
			t.Errorf("%s: memory.max %d, want %d", task, got, want)
		}
	}
}
