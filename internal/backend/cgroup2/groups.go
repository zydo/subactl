package cgroup2

import "strconv"

// agentGroups is the list of supplementary groups an agent runs with: its
// user's primary group, and, of the user's other groups, only those in
// allowed. An agent does not need its user's groups. Some of them give it
// more than its lease does: the docker group reaches a daemon that runs
// anything as root. allowed names the groups it does need, such as the
// one that may reach subactld's socket, without which it could not start
// child agents. A group the user is not in is never added, and the root
// group never is.
func agentGroups(primary int, userGroups []string, allowed []int) []int {
	out := []int{primary}
	ok := map[int]bool{}
	for _, g := range allowed {
		ok[g] = true
	}
	for _, s := range userGroups {
		g, err := strconv.Atoi(s)
		if err != nil || g == 0 || g == primary || !ok[g] {
			continue
		}
		out = append(out, g)
		ok[g] = false // once
	}
	return out
}
