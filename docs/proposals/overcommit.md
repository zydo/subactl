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
- The ablation (round 7, five runs per group,
  [runs](https://github.com/zydo/subactl/tree/68577d2cac7cacefa2e621cc1e11cab00de0a132/round-7); [the full account](../benchmark.md#what-subactl-adds-over-a-cgroup-and-a-cap)).
  On radix, A4, a nested cgroup per worker with B's envelopes and a static
  cap of three, completed 68% (67–69). subactl with the lead given the
  chamber completed 56% (54–57) with fixed envelopes (B-max) and 67%
  (67–69) with suggested ones (C-max). On radix-h4, A4 completed 68% and
  B-max 36% (30–39). Neither ever hit the chamber's cap; A4 did, 1 to 9
  times a run, on radix-h4. A2, a cap with no memory limits, completed
  37% and hit the cap 116,587 to 212,865 times a run.
- What separated B from A4 was mostly budget and refusals, not admission
  as such. The scenario's 9GiB lead envelope, and children refused
  whenever the capacity was shrunk, cost B 15 points (41% → 56%). On the
  same two worker slots, admission by memory beat a static cap (B-max
  56%, A4b 47%). The rest is the third worker A4 gets and subactl does
  not: its 1.8GiB reserve leaves 10.2GiB, short of three 3.5GiB workers.
  It is also the headroom rule that `--shrunk-refuses top` needed to stay
  safe: without it B-max completed 66% on radix, but the safety net ended
  47 to 50 leases a run on radix-h4.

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

**Where round 7 lands**: neither beats A4 on radix (B-max 12 points
below it, C-max within its range), and A4 is far ahead on radix-h4. By
the table that is the second row: admission by memory is not what
subactl adds in completion on this task. But the decomposition above
says what is behind it: a third worker that subactl's reserve line
denies, and a shrink rule that has to stay conservative to keep the
safety net quiet. That points first at the reserve and the shrink rule,
both settings, before overselling. B-victim, which ends only the kernel's victim at a limit, did not close any of the gap (57% against 56%), so the limit semantics are not the fix either. The decision is the
user's.

**Before D, the reserve.** D is run only if no reserve setting closes
the gap to A4 without hits of the chamber's cap. Round 8 sweeps the
reserve line (15%, 8% and 4% of the chamber) for B-max and C-max; see
[What the reserve costs](../benchmark.md#what-the-reserve-costs).

**Where round 8 lands: a reserve setting closes it, so D is not run.**
At a reserve of 8% B-max and C-max complete 69% and 68% on radix against
A4's 69%, and 61% and 63% on radix-h4-protected against A4's 27%, with no
hit of the chamber's cap in any run of either; A4 hits it 820 to 1,189
times a run there. A4's 68% on radix-h4 in round 7 came from the chamber's
OOM killer taking the external process, which round 8 protects. By the
table above, both B and C now beat A4 under interference and tie with it
without: the first row, Option B. The reserve default is not changed by
this; the recommended rule is in benchmark.md.
