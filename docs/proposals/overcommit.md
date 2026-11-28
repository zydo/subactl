[English](overcommit.md) | [中文](overcommit.zh-CN.md)

# Proposal: overselling memory, or not

Status: for decision. Nothing here is implemented.

## The question

The design says: "The main cost of never overselling is low utilisation
... if it is still not enough, overselling comes back as a v2 option"
([design.md](../design.md)). The condition is met. H3 asked that suggested,
growing envelopes (group C) raise utilisation by 15 points over fixed ones
(group B). They raised it by 4.3 (round 4: B 14.3%, C 18.6% of the chamber
on average). B's peak working set was 5.1 to 6.7GiB in a 12GiB chamber
whose envelopes were all handed out. Should subactld admit more than the
capacity it can guarantee?

## What the runs say so far

- Tighter envelopes raised completion by 12 points (C 53%, B 41%) at the
  cost of more lost work (21.4 subtasks against 15.2). More workers at
  once helps on this task, so memory admission is part of the limit.
- The planner model was limited by dispatch speed, not memory (group L:
  11 to 35 workers a run against 80 to 95). Overselling does nothing for
  it; `subactl dispatch` addresses it.
- *Provisional until the ablation finishes* (runs on
  [bench-data](https://github.com/zydo/subactl/tree/9130d56d3319f212cf2ed3ac3812dd13bdabf85a/provisional)): A2, a cap of four with no memory limits, completed
  31.5% to 40.7% (37.4% on average over five runs), hitting the chamber's
  cap 116,587 to 212,865 times a run (`A2/`). A4, a nested cgroup per
  worker with B's envelopes and a cap of three on the whole chamber,
  completed 68.5% in each of its two runs so far, never hit the cap, and
  left nothing behind (`A4-probe/`, `A4-round6-run1/`). B, in three runs
  of the same period, completed 40.7% to 44.4% (`B-old-binaries/`). If
  that holds, a static cap on nested cgroups beats subactl on this task
  by a wide margin. B's lead envelope (9GiB) and its ending of a whole
  subtree at a limit are the two differences the next runs separate. The
  earlier A3 runs used a flat layout and are void.

## Option A: group D, controlled overselling, as an experiment

Both variants run on top of C's suggested, growing envelopes, behind an
opt-in flag whose default is today's behaviour, five runs each on radix
and on radix-h4.

**D-F: admit top-level envelopes up to F times the effective capacity.**

- Replaces I-B with: the sum of top-level hard limits is at most F ×
  effective capacity (F = 1.5 for the experiment).
- The capacity guard stays where it is, at the host's total minus
  external use minus half the reserve line. It does not depend on what is
  allocated, so it now stands between the oversold envelopes and the
  machine.
- Failure mode when many leases peak at once: their sum passes the guard
  before the safety net, sampling once a second, can act. The kernel then
  ends the whole lease it picks (503, `detected_by: kernel`), with no
  warning and no choice by the planner. Because each limit is a real
  limit, a single lease never takes more than its envelope, but up to
  (F − 1) × capacity can be at stake at once.

**D-usage: admit by measured use.** Each live lease is charged max(the
90th percentile of its kind's working set, its current working set)
instead of its hard limit. Hard limits are unchanged.

- Replaces I-B with: the sum of charges is at most the effective
  capacity. The sum of hard limits has no bound but each lease's own.
  A kind with fewer than five samples is charged its hard limit.
- The capacity guard is set as for D-F. Here it matters more, because
  nothing ties the hard limits to the capacity.
- Failure mode when many leases peak at once: on this task workers run
  the same tests at about the same time, so peaks are correlated. A p90
  charge then undercounts all of them together, and the guard or the
  safety net ends leases. How often is exactly what the experiment
  measures. A lease that grows past its charge raises it at once, so new
  admissions stop before the next peak, but running ones are not slowed.

**For either, D holds if**, against C on the same scenario: completion at
least C's plus 5 points, lost work at most C's × 1.2, the chamber's cap
never hit, and safety-net kills at most 1 a run on radix (2 on radix-h4).

- Costs: I-B, "never oversell", becomes one of the weaker statements
  above, everywhere it is stated. The safety net turns from a rare guard
  into a scheduler that ends leases by its own choice. That is the
  "second decision-maker" the design kept out. Its kills are 503s that a
  planner must retry, which `dispatch` does, but a hand-written loop may
  not.
- Work: a flag and a different charge in the ledger's capacity check, two
  bench groups, about 20 hours of runs.

## Option B: keep never overselling, and say why

Record H3's refutation as a known cost. Point users who want more
concurrency at what has evidence: tighter envelopes from `subactl
suggest` (C), and `dispatch` for planners. The README's claim stays the
one subactl can keep: what is admitted fits.

- Costs: utilisation stays near 15 to 20% of the chamber on this
  workload. Fewer workers run than the machine could hold most of the
  time.
- Work: a paragraph in design.md and benchmark.md.

## What decides between them

The ablation compares B and C, which admit by memory, with A4, which has
the same nested cgroups and limits but a static cap.

| outcome | what it means | then |
| --- | --- | --- |
| B and C both clearly beat A4 | admission by memory is what subactl adds; overselling would weaken exactly that | Option B, or D only as a measured opt-in |
| neither beats A4 | admission is not the selling point; a static cap does as well | run D: it is the experiment that could make admission one |
| B beats A4, C does not | admission helps with fixed envelopes, but sizing them tighter gains nothing over a cap. C's tighter envelopes are already a mild overselling of what workers use | Option B: a stronger D-F is unlikely to help |
| C beats A4, B does not | the gain comes from sizing by measurement, not from admission as such | run D-usage, which takes sizing by measurement further; D-F is less likely to help |

Two more groups say what kind of fix the gap needs, if A4 stays ahead:

- **B-max and C-max** are B and C with the lead given all that subactld
  admits on the chamber. If they close the gap, the scenario's 9GiB lead
  was the cause, and the fix is in how a harness sizes its lead, not in
  subactld.
- **B-victim** is B-max with `--on-limit victim`, which ends only the
  kernel's victim at a limit. If it closes most of what is left of the
  gap, the fix is the limit semantics, not overselling. Neither D variant
  is then the next step.
