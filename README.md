<h1 align="center">subactl</h1>

<p align="center"><b>Suba</b>gent <b>C</b>on<b>t</b>ro<b>l</b>ler: a single-host resource controller for AI agents that start other agents</p>

<p align="center">
  <a href="https://github.com/zydo/subactl/actions/workflows/ci.yml"><img alt="CI" src="https://img.shields.io/github/actions/workflow/status/zydo/subactl/ci.yml?branch=main&amp;label=CI&amp;logo=githubactions&amp;logoColor=white&amp;style=for-the-badge&amp;labelColor=1f2328"></a>
  <a href="LICENSE"><img alt="License: MIT" src="https://img.shields.io/github/license/zydo/subactl?color=6e7781&amp;style=for-the-badge&amp;labelColor=1f2328"></a>
  <a href="https://scorecard.dev/viewer/?uri=github.com/zydo/subactl"><img alt="OpenSSF Scorecard" src="https://img.shields.io/ossf-scorecard/github.com/zydo/subactl?label=openssf%20scorecard&amp;logo=openssf&amp;logoColor=white&amp;style=for-the-badge&amp;labelColor=1f2328"></a>
</p>

<p align="center">English | <a href="README.zh-CN.md">中文</a></p>

> [!WARNING]
> subactl is in early development and not ready for production use. Its API, CLI and on-disk formats may still change without notice.

<p align="center"><img src="docs/assets/how-subactl-works.svg" alt="How Subagent Controller Works: a lead agent's lease holds its workers' leases; a worker over its limit is ended with everything it started" width="880"></p>

A coding agent working on a large task fans out subagents, and each
subagent starts its own processes: type checkers, test runners, dev
servers, headless browsers. On one machine this goes wrong in familiar
ways. Memory runs out and the kernel kills something at random, often the
agent that was doing the work. When a subagent is stopped, by its planner,
by a usage limit or by a crash, the processes it started keep running,
holding memory nobody accounts for. And nothing tells the planner how much
room there is before it starts the next worker.

subactl puts every agent in a **lease**: a group of processes with a memory
envelope that comes out of its parent's. It keeps three promises:

- **Memory is never oversold.** A lease is admitted only if its envelope
  fits; a lease over its own limit is ended with everything below it, with
  code 413, and its neighbours do not notice.
- **When a lease ends, everything in it is gone**: every process it
  started, however it was started, and every lease below it.
- **The machine stays up.** When something outside the agents takes the
  memory, subactl stops admitting, warns the planners, and if that is not
  enough ends one lease at a time, before the kernel would.

Around this: suggested envelopes from measured peaks, NEAR_LIMIT warnings,
wall-time and output limits, termination codes that say why each lease
ended, `subactl dispatch` to run a whole task list as children in order
and as many at once as memory allows, an audit log, Prometheus metrics,
`subactl top` and per-lease traces, and an inbox and progress beacons for
the agent tree. `subactld`
is the daemon, `subactl` the CLI; the only contract is
[api/openapi.yaml](api/openapi.yaml), with a Go client in [client](client).

## Use it from an agent harness

subactl is a dependency of the harness, not a skill to install into a
chat. The harness, or whoever deploys it, installs the daemon and starts
its agents as leases. The model calls the CLI and learns it from the CLI
itself: `subactl guide` prints how an agent uses subactl, and
`subactl COMMAND --help` prints the flags of one command. Both always
match the installed version. To try it with no integration at all, run
a whole agent session as one lease:

```sh
subactl run -it --memory 16G -- claude
```

[docs/integration.md](docs/integration.md) covers installing the daemon,
starting subagents through subactl, putting the guide in the prompt, and
the security boundary.

## Platforms

subactl supports **Linux and macOS** only. On any other system, Windows
included, the build fails at once with
`undefined: subactl_supports_only_linux_and_macos`.

- **Linux** enforces: cgroup v2, a lease per cgroup, hard memory limits,
  kernel-side group kills, escape prevention, identity by cgroup
  membership. The daemon runs as root, under systemd if you like.
- **macOS** monitors: there is no cgroup, so the backend tracks each
  lease's processes from the process table, checks their physical
  footprint every 200ms and kills a lease that is over its limit. It
  reports every capability as soft or monitor_only, and a request that
  needs hard enforcement is refused. The daemon runs as an ordinary user.

subactld keeps a **reserve** of memory it never hands out, for the system
and everything that is not an agent. By default it is the larger of 15%
of memory and 8GiB, at most half of memory (25% on macOS, where limits
are only monitored):

| memory | reserve (Linux) | left for agents | reserve (macOS) | left for agents |
| --- | --- | --- | --- | --- |
| 16GiB | 8GiB | 8GiB | 8GiB | 8GiB |
| 32GiB | 8GiB | 24GiB | 8GiB | 24GiB |
| 64GiB | 9.6GiB | 54.4GiB | 16GiB | 48GiB |

Lower it with `subactld --reserve` on a machine that does little but run
agents, such as a build server or a container: the benchmark's 12GiB
chamber runs with 1.8GiB. Keep the default on a desktop, where a browser
and an IDE use memory subactl does not see until it is gone.

## Does it work?

subactl is developed against a benchmark: a minimal multi-agent harness
upgrading the [radix-ui/primitives](https://github.com/radix-ui/primitives)
component library to React 19, one worker per package, each with its own
dev server and browser, run in a 12GiB "blast chamber" on a physical
Linux machine. Round 8 sets subactl against the best a harness can do
without it, a cgroup per worker and a cap of three, on the same machine,
from the same commit, five runs each ([runs](https://github.com/zydo/subactl/tree/f8ed0566de50591c1b1d6d18dc851ef2a018b79e/round-8)).

With 75% of the chamber taken by a process the user cannot lose, as an
IDE or a browser would be (radix-h4-protected, [runs](https://github.com/zydo/subactl/tree/f8ed0566de50591c1b1d6d18dc851ef2a018b79e/round-8-h4-protected)):

| | packages done | chamber out of memory | user's process killed | agent processes killed by the chamber |
| --- | --- | --- | --- | --- |
| a cgroup per worker, a cap of three | 27% | 820 to 1,189 times per run | never | 36 to 39 per run |
| subactl, fixed envelopes, with `--shrunk-refuses top` (experimental) | 39% | never | never | none |
| subactl, suggested envelopes, with `--shrunk-refuses top` (experimental) | 54% | never | never | none |
| the same two at a reserve of 8% | 61%, 63% | never | never | none |

**Under that pressure subactl wins**: with suggested envelopes it does
twice what the cgroups and the cap do, and at a reserve of 8% both
subactl groups more than twice.
Where the user's process could be killed (radix-h4, round 7), the cgroups
and the cap completed 68% against subactl's 36%, but only because the
chamber's OOM killer killed the user's process in every run.

With no more than 30% taken (radix):

| | packages done | chamber out of memory | processes left behind |
| --- | --- | --- | --- |
| a cgroup per worker, a cap of three | 69% | never | none |
| subactl, fixed envelopes, with `--shrunk-refuses top` (experimental) | 60% | never | none |
| subactl, suggested envelopes, with `--shrunk-refuses top` (experimental) | 67% | never | none |
| the same two at a reserve of 8% | 69%, 68% | never | none |

**Here they tie**, once subactl's reserve is 8% rather than the 15% the
benchmark used until now. Earlier rounds, on other commits, put the
alternatives below both: no isolation completed 4% and left up to 116
processes a run (round 3); a cap of four workers with process-group
kills, 37%, filling the chamber 117k to 213k times a run (round 7,
provisional runs).

So subactl does at least as much work as a cgroup per worker with a
cap, and under outside pressure more, without filling the machine or
killing the user's process to make room. Beyond that, nothing is left
behind however a process was started, every lease's end has a code and
a reason, and the planner is told before anything is ended. The details,
the reserve curve, why `--shrunk-refuses top` is not yet the default, and
what did not work are in [docs/benchmark.md](docs/benchmark.md#what-subactl-adds-over-a-cgroup-and-a-cap).

## Documentation

- [docs/integration.md](docs/integration.md): use subactl from an
  existing agent harness: deployment, prompts, the security boundary.
- [docs/tutorial.md](docs/tutorial.md): build your own multi-agent
  harness on subactl, with a working example in shell and in Go.
- [docs/design.md](docs/design.md): the design, annotated where the
  implementation differs.
- [docs/benchmark.md](docs/benchmark.md): the benchmark: the task, the
  harness, the setup, the hypotheses and the results.
- [docs/testing.md](docs/testing.md): the test suites, and the Linux and
  macOS machines they run on.
- [docs/proposals/overcommit.md](docs/proposals/overcommit.md): a proposal,
  for decision, on whether subactld should ever oversell memory.
- [api/openapi.yaml](api/openapi.yaml): the API.

## Status

All milestones are done: the contract and client (M0), the baseline
benchmark (M1), Linux enforcement (M2), quotas and observability (M3), the
agent tree and its communication (M4), the experiments (M5), and the macOS
backend (M6). Every acceptance criterion, F1 to F33, has an automated
test, on a real kernel where it needs one. CPU fairness (F27) is met on bare metal: next to a
lead that keeps every CPU busy, a quiet lead's task time rose 1% to 2%,
against 20% allowed.

## Try it

```sh
make build
export SUBACTL_SOCK=/tmp/subactl.sock
bin/subactld --backend fake --capacity 24G &   # a dry run: nothing is started or enforced
# For real: on Linux as root, "sudo bin/subactld"; on macOS, "bin/subactld".
bin/subactl host
bin/subactl run --wait=false --memory 8G -- agent     # prints the lead lease
bin/subactl spawn --parent <lead> --memory 2G -- worker
bin/subactl ls
bin/subactl terminate <lead> --grace 1s
```

With the benchmark's harness:

```sh
# The toy scenario needs no toolchain and runs anywhere.
bin/mini-agent --mode without --scenario examples/mini-agent/scenarios/toy.yaml

# Under subactl: start the daemon (root, Linux), then run the lead.
sudo bin/subactld --socket-group "$(id -gn)" &
bin/mini-agent --mode with --scenario examples/mini-agent/scenarios/toy.yaml
bin/subactl top

# With a model instead of the script, over the Anthropic Messages API:
# Anthropic's own or a compatible endpoint. --provider picks a preset
# (bin/mini-agent -h lists them), --base-url and --model override it, and
# the key is read from the environment.
bin/mini-agent --mode with --brain real --prompt "..."
```

Running the full benchmark is described in
[docs/benchmark.md](docs/benchmark.md#running-it). To build a harness of
your own, start with [the tutorial](docs/tutorial.md).

## Install as a service (Linux)

```sh
sudo install -m 0755 bin/subactld bin/subactl /usr/local/bin/
sudo groupadd --system subactl          # who may start agents
sudo groupadd --system subactl-admin    # who may act on every lead
sudo install -m 0644 deploy/subactld.service /etc/systemd/system/
sudo systemctl daemon-reload && sudo systemctl enable --now subactld
```

The unit restarts the daemon at once if it dies and gives it an OOM score
of -1000. Its leases live in the service's delegated cgroup, so when the
daemon dies systemd reaps them together with it: nothing an agent started
outlives the daemon, whether or not it comes back.

## Develop

Building and testing need Go 1.26 or later, as `go.mod` says. An older
`go` command downloads that toolchain by itself unless
`GOTOOLCHAIN=local` is set.

```sh
make lint test
make integration   # Linux: under sudo; elsewhere: in a privileged Docker container
```

The project uses only the Go standard library, `golang.org/x/sys` and
`golang.org/x/term`; a test fails on any other import. `make lint` also
checks that every public package fails to build on Windows and FreeBSD
with the message above.
