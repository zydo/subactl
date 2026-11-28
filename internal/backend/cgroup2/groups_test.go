package cgroup2

import (
	"reflect"
	"testing"
)

func TestAgentGroups(t *testing.T) {
	// The user is in 1000 (primary), 27 (sudo), 998 (docker), 999
	// (subactl) and 997 (subactl-admin); only the socket group is allowed.
	user := []string{"1000", "27", "998", "999", "997", "999"}
	for _, c := range []struct {
		allowed []int
		want    []int
	}{
		{nil, []int{1000}},
		{[]int{999}, []int{1000, 999}},
		{[]int{999, 4242}, []int{1000, 999}}, // 4242: the user is not in it
		{[]int{0, 1000}, []int{1000}},        // never root, primary once
	} {
		if got := agentGroups(1000, user, c.allowed); !reflect.DeepEqual(got, c.want) {
			t.Errorf("allowed %v: got %v, want %v", c.allowed, got, c.want)
		}
	}
}
