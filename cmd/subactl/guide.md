# subactl: a guide for agents

You are running under subactl: `SUBACTL_LEASE_ID` names your lease, and your
own files belong in `$SUBACTL_SCRATCH`. `subactl` is the only way to start a
child agent. Each child runs in its own resource group with a hard memory
limit, carved out of yours. When a child ends, every process it started is
gone, however it was started. You can act only on your own subtree.

This guide is about what to do and when. For the flags of a command, run
`subactl COMMAND --help`; `subactl help` lists every command.

## Start one child

```bash
subactl available                      # memory_free: what you can still hand out
subactl spawn --wait --kind worker --memory "$(subactl suggest worker 2>/dev/null)" --wall 30m \
  -- ./worker.sh task-1
```

- `--wait` blocks until the child ends and prints its termination record
  (JSON). Exit status: 0 if it ended 2xx, 3 if it ended otherwise, 1 if the
  request was refused (the reason is JSON on stderr). The record's fields:
  `code`, `name` (such as `OOM_LEASE_LIMIT`), `lease`, `kind`, `peak` and
  `limit` (bytes), `message`, and `evidence` (`exit_code`, `signal`,
  `top_procs`, ...).
- `--kind` groups history. `subactl suggest KIND` prints, in bytes, the 95th
  percentile of earlier peaks of that kind times 1.2 (2GiB until there are
  five samples). Give a child at least the suggestion: a smaller limit gets
  it killed (413) and its work lost. Use one kind per kind of work.
- `--memory` is a hard limit. Everything the child starts counts against
  it, and all of it counts against your own limit.
- `--grow-to 6G` lets the limit grow once, on a near-limit warning, if you
  have room. Nothing grows by itself otherwise.

## Run several children at once

`spawn --wait` runs one child at a time. To run many, hand the whole list
to `subactl dispatch` once, instead of starting children one by one
across your turns: each of your turns takes seconds to minutes, and the
memory stays idle meanwhile.

```bash
printf '%s\n' task-1 task-2 task-3 > "$SUBACTL_SCRATCH/tasks.txt"
subactl dispatch --detach --kind worker --wall 30m \
  --from "$SUBACTL_SCRATCH/tasks.txt" -- ./worker.sh {}
```

- It starts one child per task, as many at once as your memory allows,
  each with `subactl suggest KIND` unless you give `--memory`. When there
  is no room it waits for a child to end and asks again.
- Tasks start in the order of the file. When the next one does not fit,
  at most `--backfill` later ones (4 by default) start past it, then none
  until it has: put the tasks that matter most first. A task that would
  not fit even if all of this dispatch's children ended, because other
  leases hold the room, ends as `unschedulable` after `--head-wait` (10m
  by default), saying who holds the memory, and the rest go on. Waiting
  for your own children to end does not count.
- A child that ended 413 is tried once more with more memory, one that
  ended 503 once more at the same size once the host has recovered
  (`--retries`); either keeps its place in the order. Every other end is
  the task's result.
- `--detach` returns at once. Without it, `dispatch` blocks until every
  task has ended. Many bash tools kill a command that times out, together
  with every process it started, so start long work detached.
- Each task's result is in `$SUBACTL_SCRATCH/results/TASK.json`: the task,
  the number of attempts, and the termination record (or why it never
  started). The log is `results/dispatch.log`.

Then check on it in later turns: `subactl ls` for what runs now, the
`results/*.json` files for what has ended, `subactl wait-children --timeout 60s`
to wait a bounded time.

## When a request is refused

A refusal is not a failure of the task: subactl does not queue, so waiting
and asking again is your job.

| reason | meaning | what to do |
| --- | --- | --- |
{{- range .Reasons}}
| `{{.Name}}` | {{.Meaning}} | {{.Reaction}} |
{{- end}}

## Watch and steer

```bash
subactl ls                              # your subtree, with usage and activity
subactl resize LEASE --memory 6G        # a child's limit; never your own
subactl notify LEASE --type NEAR_LIMIT --reason "wrap up"
subactl trace LEASE                     # usage over time, events, how it ended,
                                        # and "spikes": tool calls that grew memory by 64MiB+
subactl trace LEASE --tree              # the same for the whole subtree, ended leases too
subactl resize-request --memory 6G      # ask your parent for more for yourself
```

## End

```bash
subactl terminate LEASE --grace 30s --code 204   # asks first, then SIGTERM, then kills
subactl kill LEASE                               # at once
subactl wait-children                            # before you exit
subactl done --result "$SUBACTL_SCRATCH/result.md"
```

Call `subactl done` when your task is finished, then exit. A finished agent
that stays alive is reaped after 60 seconds. Results go in files under
`$SUBACTL_SCRATCH`; your parent can read them after you are gone.

If you get a message marked `[subactl control message ...] TERMINATE_REQUESTED`,
stop starting work, save your progress to `$SUBACTL_SCRATCH`, end your
children (`subactl terminate LEASE --grace 10s` for each, or let them go
with you: when you exit they are ended too), report with `subactl done`,
and exit before the deadline. After the deadline you are killed anyway.

A daemon run with the experimental `--on-limit victim` may send you
`LIMIT_HIT` instead of ending you when your limit is reached: the kernel
ended one of your children (it ended 413) and you go on. Decide whether
to retry it with more memory, run less at once, or end the rest.

## Termination codes

| code | name | meaning | usual reaction |
| --- | --- | --- | --- |
{{- range .Codes}}
| {{.Code}} | `{{.Name}}` | {{.Meaning}} | {{.Reaction}} |
{{- end}}
