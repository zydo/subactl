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
- A2, a cap of four with no memory limits, used about half the chamber,
  and completed 37%. It hit the chamber's cap 117,000 to 213,000 times a
  run. These numbers are provisional, because the ablation is still
  running. Its result for A4 (a cgroup per worker with B's envelopes and
  a cap of three) will say how much B's admission adds over a static cap.

## Option A: run group D, controlled overselling, as an experiment

subactld admits top-level envelopes up to `--oversell F` times the
effective capacity (default 1.0, today's behaviour). The kernel's hard
limits, the capacity guard and the safety net stay as they are. They are
what stops the machine from falling over when the oversold envelopes are
used at once. Group D is B's scenario with F = 1.5, five runs on radix
and on radix-h4.

- Holds if: completion at least 5 points above B, work lost no more than
  B's plus 20%, the chamber's cap never hit, and at most one safety-net
  kill a run on radix (two on radix-h4).
- Costs: I-B, "never oversell", becomes "oversell at most F", and has to
  be said so everywhere. The safety net turns from a rare guard into a
  scheduler that ends leases by its own choice. That is the "second
  decision-maker" the design kept out. Kills by the net are 503s that a
  planner must retry, which `dispatch` does, but a hand-written loop may
  not.
- Work: one flag in the ledger's capacity check, a group in the bench,
  about 10 hours of runs. The default stays 1.0.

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

If B clearly beats A4 (the ablation), memory-aware admission is what
subactl adds, and overselling would weaken exactly that. That is a
reason for B, or for A only as a measured, opt-in flag. If B and A4 are
at parity, admission is not the selling point, and D is the experiment
that could make it one.
