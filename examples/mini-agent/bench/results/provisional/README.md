# Provisional runs, 2026-11-28

Runs made while the ablation's groups were being built, kept because
numbers from them appear in commit messages and docs. None is part of a
finished comparison; the round that is (all groups from one commit) is
committed beside these when it ends. Same machine and 12GiB chamber as
round 4, scenario `radix.yaml`. The agents' transcripts (`agents.tgz`,
up to 241MB a run) are not committed.

| directory | group | runs | commit | note |
| --- | --- | --- | --- | --- |
| `A2/` | A2, a cap of four and process-group kills | 5 | `002fcd1` | |
| `A3-flat-void/` | A3 | 5 | `002fcd1` | void: every agent's cgroup was a sibling under the base, so a fixer was outside its worker's limit (fixed in `7fbb637`) |
| `A3-flat-void-probe/` | A3 | 1 | `002fcd1` | void, as above |
| `B-old-binaries/` | B | 3 | `002fcd1` | stopped after three runs when the code under test changed; the source of the 1.6GiB of page cache a B run left in the agents' cgroup |
| `A4-probe/` | A4, nested cgroups and a cap of three | 1 | `79e2870` | the 68% of commit `2ef5131` |
| `A4-round6-run1/` | A4 | 1 | `a77e082` | the only finished run of round 6, which was restarted on `4b6d029` to count workers in every group |
