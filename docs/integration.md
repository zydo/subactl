English | [中文](integration.zh-CN.md)

# Integrating subactl into an agent harness

subactl is a dependency of the harness, not something an agent installs
or a user adds to a chat. The harness, or whoever deploys it, installs the
daemon. The harness starts its agents as leases and tells its model how to
use the CLI. The model only calls `subactl` from its bash tool. This page
covers those steps. The [tutorial](tutorial.md) builds a harness from
scratch and goes deeper into spawning, sizing and talking to a tree.

## What it can cover

subactl manages **processes**. A subagent gets its own limit and its own
cleanup only if the harness starts it as its own process, through subactl.
A harness whose subagents run inside its own process, as threads or as
extra conversations in one loop, cannot give them separate limits. It can
still put the whole session in one lease: see
[Wrap an existing agent](#wrap-an-existing-agent).

## Install the daemon

- **Linux**: install `subactld` as the systemd service, as in
  [Install as a service](../README.md#install-as-a-service-linux). The
  users who may start agents go in the `subactl` group. Keep the users
  your agents run as out of `subactl-admin`: see
  [The security boundary](#the-security-boundary).
- **macOS**: run `subactld` as yourself. It monitors and kills over-limit
  leases, but the kernel does not enforce anything; see
  [Platforms](../README.md#platforms).

subactld keeps a reserve it never hands out: by default the larger of
15% of memory and 8GiB, at most half (on 16GiB that leaves 8GiB for
agents, on 32GiB 24GiB, on 64GiB 54.4GiB). On a machine that runs little
but agents, lower it with `--reserve`; see
[Platforms](../README.md#platforms).

The CLI and the daemon find each other through `SUBACTL_SOCK`, or the
default socket. Inside a lease, `SUBACTL_SOCK`, `SUBACTL_LEASE_ID` and
`SUBACTL_SCRATCH` are set for you.

## Wrap an existing agent

With no other integration, run the whole agent session as one lead:

```sh
subactl run -it --memory 16G -- claude
subactl run -it --memory 16G -- codex
```

`-it` relays the terminal, so the agent works as if it ran directly.
What you get:

- a hard limit on everything the session starts: the agent, its tools,
  the dev servers and browsers they start;
- when the session ends, however it ends (you quit, it crashes, the
  terminal closes), everything it started is gone;
- `subactl top` and `subactl trace LEASE --tree` show what used the memory.

A session that waits at a usage limit has not ended: an agent such as
`claude` stays at its prompt, and what it started keeps running, inside
the lead's limit, until you quit it. Only then is it reaped.

What you do not get: limits per subagent. Those need the harness to start
each subagent through subactl.

## Start subagents through subactl

The harness starts each subagent as a child lease, in place of starting
the process itself:

```sh
subactl spawn --wait --kind worker --memory "$(subactl suggest worker 2>/dev/null)" --wall 30m \
  -- my-agent --task task-1.md
```

`--wait` prints the termination record as JSON. The exit status is 0 if
the child ended 2xx, 3 otherwise, and 1 if the request was refused. A
refusal for lack of room (`parent_budget`, `mem_budget`,
`capacity_shrunk`) means "wait and ask again", not failure.

To run a list of tasks, start them all with one command instead of
writing that wait-and-ask loop:

```sh
subactl dispatch --detach --kind worker --wall 30m --from tasks.txt -- my-agent --task {}
```

It starts one child per line, in order, as many at once as the parent's
memory allows, and retries a task that ended 413 with more memory and
one that ended 503 at the same size. `--backfill` and `--head-wait` say
how far smaller tasks may pass one that does not fit, and when a task
that never fits is given up; `subactl dispatch --help` has the rest.
Each task's result is in `TASK.json` under `--out`.

For the Go client, for children that start children, and for relaying
control messages into the agent loop, see the [tutorial](tutorial.md).

## Tell the model

A model that plans under subactl needs to know how to use it. The CLI
carries that knowledge, matched to its own version:

- `subactl guide` prints how an agent uses subactl: when to spawn, how to
  size, how to run several children at once, and what to do on each
  refusal and each termination code. It needs no daemon.
- `subactl help` lists the commands; `subactl COMMAND --help` prints one
  command's flags, with an example.

Put the guide in the system prompt when the agent runs under subactl:

```sh
if [ -n "$SUBACTL_LEASE_ID" ]; then
  subactl guide >> "$PROMPT_FILE"
fi
```

or tell the model to run `subactl guide` before it starts any children.
Do not copy the guide into your harness: it changes with the CLI.

## The security boundary

On Linux, subactl knows who calls it by cgroup membership. A process
inside a lease acts as that lease, and only on its own subtree. Any other
process is an **operator**, authorized by its uid: it may act on every
lead of that uid. A member of `subactl-admin` may act on every lead.

A process that leaves its lease is caught (451). That does not apply to a
process that another service starts for the agent: `systemd-run --user`,
a tmux server, the docker daemon. That process runs outside every lease,
so subactl does not count it, and to subactl it is an operator. It can
then end or resize the agent's siblings, and every lead of the same user.
If that user is in `subactl-admin`, it can do this to every lead on the
machine: an operator's rights come from its uid, not from the groups of
its process.

On Linux an agent runs with its user's primary group and the group of
subactld's socket, and with none of its user's other groups. A user in
`docker` therefore does not hand its agents root-equivalent access
through the docker socket. A group an agent does need is allowed with
`subactld --agent-groups NAME,...`; `subactl-admin` never is. A process
that another service starts for the agent gets that service's groups,
though, and those are usually all of the user's.

So, for agents you do not trust:

- run them as a dedicated user that is in `subactl` and in nothing else,
  `subactl-admin` and `docker` included, so that an escaped process gains
  nothing either;
- do not give them a way to reach a per-user service manager, a tmux
  server or a container runtime;
- remember that subactl does not sandbox files or the network.

On macOS, subactl only monitors, and is no security boundary at all.

## Other languages

The only contract is [api/openapi.yaml](../api/openapi.yaml): HTTP over
the Unix socket. [client](../client) is the Go client. From any other
language, run the CLI and parse its JSON, or generate a client from the
OpenAPI file. subactl ships no client for other languages.
