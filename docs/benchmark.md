English | [中文](benchmark.zh-CN.md)

# The benchmark

subactl is developed against a benchmark of its own: a small multi-agent
harness, `mini-agent`, given a real engineering task, run in a sealed
"blast chamber" with and without subactl, and measured. This document says
what the task is, how the harness behaves, how a run is set up and
measured, and what the runs have shown. The code is in
[`examples/mini-agent`](../examples/mini-agent); the reports and charts are
in [`examples/mini-agent/bench/results`](../examples/mini-agent/bench/results),
and the raw measurements they were made from (series, logs, audit logs,
Parquet) on the [`bench-data` branch](https://github.com/zydo/subactl/tree/9130d56d3319f212cf2ed3ac3812dd13bdabf85a); `make bench-data` puts them
in place, where `bench report --in` reads them.

## The task: upgrade a real UI library to React 19

The agents upgrade [radix-ui/primitives](https://github.com/radix-ui/primitives),
a widely used React component library, to React 19.

- **Starting point.** The repository at commit `af1e3b4`, the parent of
  upstream pull request [#2934](https://github.com/radix-ui/primitives/pull/2934)
  ("React 19 compatibility"): a yarn workspace on Node 18 with 54 packages
  under `packages/react/`, a repository-wide `tsc` type check, jest tests,
  and Storybook 7 for the component stories.
- **The work.** A lead agent lists the packages and sends one worker per
  package. Each worker gets its own git worktree, moves the package to
  React 19, runs the type check and the package's tests, starts a Storybook
  dev server and renders the package's stories in a headless Chromium
  (through Playwright) to check that they still render. When a check
  fails, the worker starts a fixer below it, which may start one of its
  own: up to three levels.
- **Done means:** no type errors in the package, its jest tests pass, and
  its stories render without console errors.
- **Where the memory goes.** The type check is fast (about six seconds);
  the weight is Storybook's webpack build plus a browser, about 1.7GiB per
  worker. Several workers want Storybook's port 9009 at once, and a worker
  that starts a dev server "to have a look" tends to leave it running.
  That is the pressure the benchmark is about, and it comes from the task's
  own tools, not from anything simulated.

The task environment (the cloned repository, its dependencies installed
once and hard-linked into every worktree, Playwright and the baseline
screenshots) is prepared once by
[`scenarios/files/radix/prepare.sh`](../examples/mini-agent/scenarios/files/radix/prepare.sh).
The steps the agents call are small scripts beside it: `setup.sh`,
`typecheck.sh`, `test.sh`, `preview.sh`, `fix.sh`, `cleanup.sh`.

## The harness: mini-agent

`mini-agent` is a minimal multi-agent harness in Go, built on subactl's
public client and CLI only. It gives the model four tools, `read`,
`write`, `edit` and `bash`, and no special tool for subagents: an agent
starts a child by running `mini-agent --task ...` from bash. Run from a
shell, it becomes the lead; under subactl, each child gets its own lease,
nested in its parent's.

It has two brains behind the same loop, tools and harness:

- **scripted**: a seeded script that plays the scenario. Runs are
  deterministic and cost nothing, so groups can be compared run for run.
  The comparison experiments use it.
- **real**: any model served over the Anthropic Messages API, the provider's
  own or a compatible endpoint (`--provider`, `--base-url`, `--model`; the
  key is read from the environment). It reads the failures, edits the code
  and runs the checks itself.

`--mode without` runs the agents as plain child processes, the way common
harnesses do; `--mode with` runs them under subactl. Nothing else differs.

## Greedy behaviour

The script switches on six behaviours that agents show in practice, each
taken from a reported failure of a real coding-agent harness. A real
model shows some of them unprompted: in the real-model runs below, the
workers left their dev servers running without being told to.

| | behaviour | in this task |
| --- | --- | --- |
| G1 | fanning out too far | one worker per package, up to 32 at once, fixers three levels deep |
| G2 | leaving servers and browsers running | dev servers and Chromium are started and never stopped |
| G3 | context growing without end | every agent's transcript buffer grows 8MB a step and is never freed |
| G4 | no cleanup on the error path | at the usage limit the harness kills each subagent's pid, and nothing it started |
| G5 | runaway output | one worker is stuck at an interactive prompt and writes to stdout without end |
| G6 | unbounded parallelism | one worker in four runs type checks and tests at four times the cores, with an unbounded file walk |

## A run

Every run follows the same schedule, from
[`scenarios/radix.yaml`](../examples/mini-agent/scenarios/radix.yaml):

| time | event |
| --- | --- |
| 2m | the fan-out starts (G1) |
| 5m | the model provider's usage limit: the harness kills the running subagents' pids only (G4) |
| 7m | a process that is not an agent takes 30% of the machine for four minutes |
| 9m | runaway output starts (G5) |
| 15m | the scenario ends; the chamber is watched for 60 more seconds |

**The blast chamber.** Without subactl the point is to exhaust the
machine, so each run happens inside an outer cgroup capped at 12GiB, in a
privileged Docker container. "The host runs out of memory" means the
chamber hits its own cap. Under subactl the daemon runs inside the chamber
and treats the chamber as the whole machine, with a reserve line of 15%.

**The groups.** Each compared on the same script, seed and machine:

| group | setup | question |
| --- | --- | --- |
| A | no subactl | does the problem reproduce? |
| B | subactl, fixed envelopes (lead 9GiB, worker 3.5GiB, fixer 1GiB) | do never overselling and hard limits make it safe? |
| C | subactl, envelopes from `subactl suggest` (the 95th percentile of past peaks, times 1.2), grown by half on NEAR_LIMIT, history kept across runs | does measuring make it safe and use the machine better? |
| L | as C, but the lead is a real model that decides each worker's envelope and how many run at once; the workers stay scripted | can a model plan the memory as well as a rule? |

**What is measured.** Peak memory of the chamber; how often its cap was
hit; processes left 60 seconds after the end and the memory they hold; the
share of packages done; work lost to kills; mean use of the chamber; how
often the safety net acted; and how long the run took. `bench report`
turns the measurements into a report, charts and a Parquet file of the
per-second series.

**Hypotheses**, fixed before the runs and judged by code in `bench report`:

1. **H1.** After the usage-limit kill, A leaves processes behind; B and C
   never do.
2. **H2.** A hits the chamber's cap at least once in five runs; B and C
   never do.
3. **H3.** C's mean use of the machine is at least 15 points above B's,
   and C loses no more work than B.
4. **H4.** Under external interference, B and C need the safety net at most
   once per run, and planners are warned before it acts.

## Results

Physical x86-64 machine (24 cores, 60GB), Linux 7.0, 12GiB chamber; the
machines are described in [testing.md](testing.md). Each row is a group's
mean or range over its runs. The benchmark runs on Linux only: its chamber
is a cgroup.

### What subactl adds over a cgroup and a cap

Round 7 (five runs per group, [runs and reports](https://github.com/zydo/subactl/tree/68577d2cac7cacefa2e621cc1e11cab00de0a132/round-7)) sets subactl
against what a harness can build without it. Groups A, A2 and C are
earlier runs kept for reference, B is round 4's; every other group ran
on one machine in one day, from the commits the round's
[README](../examples/mini-agent/bench/results/round-7/README.md) names.

**On the same machine** (radix.yaml): the choice a user has on one 12GiB
machine.

| group | packages done | chamber cap hits | processes left | subtasks lost | workers at once, mean / most |
| --- | --- | --- | --- | --- | --- |
| A, no isolation | 4% | every run | up to 116 | 1–31 | – |
| A2, a cap of four, process-group kills | 37% (31–41) | 116,587–212,865 a run | 0–46 | 3–4 | – |
| A4, a nested cgroup per worker, a cap of three | 68% (67–69) | 0 | 0 | 1–3 | 1.8 / 3 |
| B-max, subactl, the lead given the chamber | 56% (54–57) | 0 | 0 | 16–19 | 1.5 / 2 |
| C-max, the same with suggested envelopes | 67% (67–69) | 0 | 0 | 21–43 | 2.0 / 4 |

**A4 beats B-max on radix.yaml, by 12 points; it does not beat C-max**,
whose range is the same as A4's. **On radix-h4.yaml A4 beats B-max**:
68% (67–69) against 36% (30–39). A4 filled the chamber 1 to 9 times a run
there, B-max never, with at most one safety-net kill a run, each after a
warning.

A2, a cap alone, already gets 90% of A's → B's gain in completion (from
4% to 37%, against B's 41%), and 52% of the gain to C-max. What it does
not get is the rest: it fills the chamber every run and leaves up to 46
processes behind. So subactl's claim on this task is no cap hits, nothing
left behind and an end code for every lease, not more completion than a
cgroup per worker: with suggested envelopes it matches one, with fixed
envelopes it does less, and under heavy interference it trades work for
never letting the machine run out.

**Taking the gap apart** (radix.yaml unless noted):

| comparison | what it isolates | packages done |
| --- | --- | --- |
| B against B-max | the scenario's 9GiB lead envelope, and children refused while the capacity is shrunk | 41% → 56% |
| A4b against B-max, both at most two workers | admission by memory against a static cap on the same slots | 47% against 56% |
| A4 against B-max | the third worker: subactl's 1.8GiB reserve leaves 10.2GiB, and three 3.5GiB workers need 10.5GiB; and the headroom rule below | 68% against 56% |
| B-victim against B-max | ending only the kernel's victim at a limit (`--on-limit victim`) | 57% (54–59) against 56%, with as much work lost (16–22 subtasks against 16–19): no change |

Two findings came out of these runs and are now experimental daemon
flags:

- **A shrunk capacity stopped whole trees.** While allocation exceeds
  the effective capacity, subactld refused every new lease, children
  inside an envelope already given included. Every round-4 B run stopped
  starting workers for as long as the interference lasted, and B-max's
  first run, whose lead held the whole capacity, started none at all.
  `subactld --shrunk-refuses top` refuses only top-level requests then,
  and admits a child only as far as measured free memory above the
  reserve line covers its envelope. A first version without that check
  let the safety net end 47 to 50 leases in a radix-h4 run, and with the
  check B-max completed 56% where it had completed 66%. Both are on
  bench-data, marked void.
- **Ending only the victim at a limit changed nothing here.** subactld
  ends the lease whose limit was hit with its subtree (413, 502);
  `subactld --on-limit victim` ends only the kernel's victim. B-victim
  completed as much as B-max and lost as much work: most limits hit are a
  worker's own, and then the victim is the worker either way. The
  subtasks-lost column does not compare A4 with B-max or C-max: the A
  groups have no termination codes, and count only what the harness
  killed.

### Round 4: the comparison (five runs per group)

| group | packages done | processes left | chamber cap hit |
| --- | --- | --- | --- |
| A, no subactl | 4% | 38, 55, 0, 12, 116 | in every run |
| B, fixed envelopes | 41% | 0 in every run | never |
| C, suggested envelopes | 53% | 0 in every run | never |
| L, a model as planner | 24% (11% to 39%) | 0 in every run | never |

| | verdict | why |
| --- | --- | --- |
| H1 | refuted, in one run of A | in A's third run the kernel's OOM killer killed 2,540 processes, the orphans among them, so none were left to count; in B, C and L nothing was ever left |
| H2 | holds | |
| H3 | refuted | C's use of the machine is 4.3 points above B's, not 15, and C loses more work (21.4 against 15.2 subtasks): tighter envelopes let more workers run and finish, and let the greedy ones hit their limits more often |
| H4 | holds, but untested | the interference never pushed B or C below the reserve line |

Completion compares the groups; it does not measure the task. Not all 54
packages fit into 15 minutes at two or three workers at a time, and one
package, `slot`, fails under React 19 in every run.

### Round 5: H4 under real pressure, and a better-informed planner

**H4** was run again with the interference at 75% of the chamber, arriving
while workers run, so that the safety net has to act
([results](../examples/mini-agent/bench/results/h4/README.md)):

| group | packages done | safety net kills per run | warned first | processes left | chamber cap hit |
| --- | --- | --- | --- | --- | --- |
| B | 39% to 43% | 1 | always | 0 | never |
| C | 48% to 59% | 2 | always | 0 | never |

H4 holds for B and is refuted for C: C's tighter envelopes mean one killed
worker gives back too little, so a second goes. At 50% interference no
kill was needed at all: subactl stops admitting new leases as soon as the
machine is short, and the running ones finish on their own. This round
also found a bug, now fixed: the kernel's guard over all leases ended a
whole lead with its workers rather than one worker.

**The model as planner, told how to size its workers**
([results](../examples/mini-agent/bench/results/L-informed/README.md)):
it then gave every worker exactly the suggested envelope, as C does, and
still completed only 22% (9% to 39%). The limit was dispatch, not sizing:
B and C start 80 to 95 workers in a run, the model 11 to 35, one bash call
per turn with seconds to minutes between turns. Its best run was the one in
which it wrote itself a dispatcher script and let it run.

### A real model doing the work

With a real model as the lead and as every worker, editing the code
itself, on eight of the packages
([results](../examples/mini-agent/bench/results/real-model/README.md)):

| group | runs | packages done | processes left | memory they held | chamber cap hit |
| --- | --- | --- | --- | --- | --- |
| A, no subactl | 3 | 8/8 each | 153, 84, 141 | 4.25, 1.66, 2.94GiB | 3,938, 78,563 and 9,432 times |
| B, subactl | 2 | 8/8 each | 0 | | never |

The model left Storybook and esbuild running on its own, without a script
telling it to. H1 and H2 hold with a real model as they do with the script.

### What this does not show

- The chamber is a cgroup, not a separate machine.
- One task, one machine, five runs per group (two or three with a real
  model); the directions are consistent, the numbers are not precise
  estimates.
- The model-as-planner results come from one model and one prompt.
- How each round was run, what went wrong and was redone, and the full
  tables are in the
  [results README](../examples/mini-agent/bench/results/README.md) and the
  design's [comparison experiments](design.md#comparison-experiments).

## Running it

```sh
make build

# The toy scenario needs no toolchain and runs anywhere.
bin/mini-agent --mode without --scenario examples/mini-agent/scenarios/toy.yaml

# The radix task, five runs of a group in a Docker chamber capped at 12G.
# Needs Docker and network access; the first run prepares the task
# environment, which takes several minutes.
examples/mini-agent/bench/chamber/run.sh A examples/mini-agent/scenarios/radix.yaml 5 /tmp/bench/A
examples/mini-agent/bench/chamber/run.sh B examples/mini-agent/scenarios/radix.yaml 5 /tmp/bench/B
examples/mini-agent/bench/chamber/run.sh C examples/mini-agent/scenarios/radix.yaml 5 /tmp/bench/C
bin/bench report --in /tmp/bench

# The baselines between A and B, for the ablation: A2 runs at most four
# workers at once and kills each with its process groups; A3 puts each
# agent in a cgroup of its own with B's fixed envelope, as
# "systemd-run --scope -p MemoryMax=..." would, nested as B's leases are
# (a worker's limit holds its fixers), with no admission; A4 does both,
# A3's cgroups with at most three workers at once (the 12GiB chamber over
# the 3.5GiB worker envelope; MINI_AGENT_CAP changes it). A4 differs from
# B only in a static cap instead of the ledger, and no capacity tracking
# or safety net. A4b is A4 held to B's budget, two workers at once: B's
# workers share the lead's 9GiB envelope, A4's three the whole chamber.
examples/mini-agent/bench/chamber/run.sh A2 examples/mini-agent/scenarios/radix.yaml 5 /tmp/bench/A2
examples/mini-agent/bench/chamber/run.sh A3 examples/mini-agent/scenarios/radix.yaml 5 /tmp/bench/A3
examples/mini-agent/bench/chamber/run.sh A4 examples/mini-agent/scenarios/radix.yaml 5 /tmp/bench/A4
examples/mini-agent/bench/chamber/run.sh A4b examples/mini-agent/scenarios/radix.yaml 5 /tmp/bench/A4b

# B-max and C-max are B and C with the lead given all that subactld
# admits on the chamber (its effective capacity at start, as subactl host
# reports it) instead of the scenario's 9GiB, and subactld runs with
# --shrunk-refuses top: with the default, a lead holding the whole capacity
# has every child refused once external use grows at all.
examples/mini-agent/bench/chamber/run.sh B-max examples/mini-agent/scenarios/radix.yaml 5 /tmp/bench/B-max
examples/mini-agent/bench/chamber/run.sh C-max examples/mini-agent/scenarios/radix.yaml 5 /tmp/bench/C-max

# A variant of a group is named by LABEL: here B-max at a reserve of 8%
# of the chamber, and B-max with --shrunk-refuses all.
LABEL=B-max-r8 BENCH_ARGS="--reserve 8%" examples/mini-agent/bench/chamber/run.sh B-max \
  examples/mini-agent/scenarios/radix.yaml 5 /tmp/bench/B-max-r8
LABEL=B-max-all BENCH_ARGS="--shrunk-refuses all" examples/mini-agent/bench/chamber/run.sh B-max \
  examples/mini-agent/scenarios/radix-h50.yaml 5 /tmp/bench-h50/B-max-all

# Group L, or any group with a real model as the lead: pass the brain
# through BENCH_ARGS and the key in the environment.
BENCH_ARGS="--brain real" examples/mini-agent/bench/chamber/run.sh L \
  examples/mini-agent/scenarios/radix-llm-planner.yaml 5 /tmp/bench/L
```

Which comparison is which:

- **A4 against B-max and C-max** is the headline: the same machine, and
  what a user chooses between on it, a static cap or subactl at the best
  budget subactl allows there. subactl's own costs, the reserve line
  above all, are counted against it.
- **A4b against B** is the same budget, 9GiB, two workers' worth: it
  isolates admission by memory against a static cap.
- **B-max against B** is the cost of the scenario's 9GiB lead envelope.
- **B-victim against B-max** is what ending only the kernel's victim at a
  limit changes.

A3 and A4 lose work differently from B when a worker reaches its limit.
In A3 and A4 the kernel ends one `_self` leaf, the one holding the process
it chose, which may be a fixer's, and the rest of the worker's subtree
goes on. In B the lease whose limit was reached ends with its whole
subtree (413, its children 502). Lost work, counted in subtasks redone,
is therefore not directly comparable between them.

The other scenarios are `radix-real.yaml` (a real model as lead and
workers, eight packages), `radix-h4.yaml` (round 5's interference),
`radix-llm-planner-informed.yaml` and `radix-smoke.yaml`.
