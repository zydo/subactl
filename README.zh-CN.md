<h1 align="center">subactl</h1>

<p align="center"><b>Suba</b>gent <b>C</b>on<b>t</b>ro<b>l</b>ler：单机上的 AI agent 资源控制器，面向会派生其他 agent 的 agent</p>

<p align="center">
  <a href="https://github.com/zydo/subactl/actions/workflows/ci.yml"><img alt="CI" src="https://img.shields.io/github/actions/workflow/status/zydo/subactl/ci.yml?branch=main&amp;label=CI&amp;logo=githubactions&amp;logoColor=white&amp;style=for-the-badge&amp;labelColor=1f2328"></a>
  <a href="LICENSE"><img alt="License: MIT" src="https://img.shields.io/github/license/zydo/subactl?color=6e7781&amp;style=for-the-badge&amp;labelColor=1f2328"></a>
  <a href="https://scorecard.dev/viewer/?uri=github.com/zydo/subactl"><img alt="OpenSSF Scorecard" src="https://img.shields.io/ossf-scorecard/github.com/zydo/subactl?label=openssf%20scorecard&amp;logo=openssf&amp;logoColor=white&amp;style=for-the-badge&amp;labelColor=1f2328"></a>
</p>

<p align="center"><a href="README.md">English</a> | 中文</p>

> [!WARNING]
> subactl 仍处于早期开发阶段，尚不适合用于生产环境。它的 API、CLI 和磁盘上的数据格式仍可能在不另行通知的情况下变化。

<p align="center"><img src="docs/assets/how-subactl-works.zh-CN.svg" alt="Subagent Controller 如何工作：lead agent 的 lease 里装着各个 worker 的 lease；超限的 worker 连同它启动的一切被终止" width="880"></p>

coding agent 处理大任务时会扇出多个 subagent，每个 subagent 又会启动自己的进程：类型检查、测试、dev server、无头浏览器。在一台机器上，这会以几种熟悉的方式出问题：内存耗尽，内核随机杀掉某个进程，被杀的往往正是在干活的那个 agent；subagent 被 planner 叫停、撞上用量额度或崩溃时，它启动的进程继续运行，占着没人记账的内存；而 planner 在派下一个 worker 之前，也没有任何东西告诉它还剩多少余量。

subactl 把每个 agent 放进一个 **lease**：一组进程，带一个从父节点的配额里划出来的内存上限（envelope）。它守住三条承诺：

- **内存绝不超卖。** 只有配额放得下时 lease 才会被批准；超出自身上限的 lease 连同它下面的一切被终止，终止码 413，邻居察觉不到。
- **lease 结束时，其中的一切都会消失**：它启动的每个进程，不管用什么方式启动，以及它下面的每个 lease。
- **机器不会倒。** agent 以外的东西占走内存时，subactl 停止接纳新 lease、警告各个 planner；仍不够时，赶在内核动手之前一次终止一个 lease。

围绕这三条，还有：按实测峰值给出的建议配额、NEAR_LIMIT 预警、运行时长与输出量上限、说明每个 lease 为何结束的终止码、`subactl dispatch`（把一整份任务列表作为子 agent 按顺序运行，在内存允许的范围内同时尽量多跑）、审计日志、Prometheus 指标、`subactl top` 与逐个 lease 的追溯，以及 agent 树的 inbox 与进度信标。`subactld` 是 daemon，`subactl` 是 CLI；唯一的契约是 [api/openapi.yaml](api/openapi.yaml)，Go client 在 [client](client)。

## 在 agent harness 中使用

subactl 是 harness 的依赖，不是装进对话里的 skill。harness（或部署它的人）安装 daemon，并把它的 agent 作为 lease 启动。模型调用 CLI，并从 CLI 本身学会用法：`subactl guide` 打印 agent 如何使用 subactl，`subactl COMMAND --help` 打印一个命令的参数；两者总是和已安装的版本一致。想不做任何集成就试一试，可以把整个 agent 会话作为一个 lease 运行：

```sh
subactl run -it --memory 16G -- claude
```

[docs/integration.zh-CN.md](docs/integration.zh-CN.md) 讲如何安装 daemon、通过 subactl 启动子 agent、把 guide 放进 prompt，以及安全边界。

## 平台

subactl 只支持 **Linux 和 macOS**。在其他任何系统（包括 Windows）上，构建会立即失败，报错为 `undefined: subactl_supports_only_linux_and_macos`。

- **Linux** 强制执行：cgroup v2，每个 lease 一个 cgroup，内存硬限，内核侧整组终止，防逃逸，按 cgroup 归属认定身份。daemon 以 root 运行，可以由 systemd 托管。
- **macOS** 只做监控：没有 cgroup，backend 从进程表追踪每个 lease 的进程，每 200 毫秒检查一次它们的 physical footprint，超限的 lease 被终止。它把每项能力如实报告为 soft 或 monitor_only，要求硬性强制的请求会被拒绝。daemon 以普通用户运行。

subactld 保留一部分内存（**预留线**）从不分配出去，留给系统和所有不是 agent 的程序。默认值是内存的 15% 与 8GiB 中较大的那个，最多为内存的一半（macOS 上是 25%，因为那里的上限只是监控）：

| 内存 | 预留（Linux） | 留给 agent | 预留（macOS） | 留给 agent |
| --- | --- | --- | --- | --- |
| 16GiB | 8GiB | 8GiB | 8GiB | 8GiB |
| 32GiB | 8GiB | 24GiB | 8GiB | 24GiB |
| 64GiB | 9.6GiB | 54.4GiB | 16GiB | 48GiB |

在几乎只跑 agent 的机器上，比如构建服务器或容器里，可以用 `subactld --reserve` 调低：基准测试 12GiB 的舱用的是 1.8GiB。桌面机上保持默认，因为浏览器和 IDE 用掉的内存，subactl 要等它没了才看得见。

## 效果如何

subactl 是对着一个基准测试开发的：一个精简的 multi-agent harness 把 [radix-ui/primitives](https://github.com/radix-ui/primitives) 组件库升级到 React 19，每个包一个 worker，每个 worker 起自己的 dev server 和浏览器，在一台物理 Linux 机器上 12GiB 的“爆炸舱”里运行。第八轮把 subactl 和不用它的 harness 能做到的最好做法（每个 worker 一个 cgroup，最多三个）放在同一台机器上、从同一个提交比较，每组五次（[运行数据](https://github.com/zydo/subactl/tree/f8ed0566de50591c1b1d6d18dc851ef2a018b79e/round-8)）。

舱的 75% 被一个用户不能丢的进程占走时，就像 IDE 或浏览器那样（radix-h4-protected，[运行数据](https://github.com/zydo/subactl/tree/f8ed0566de50591c1b1d6d18dc851ef2a018b79e/round-8-h4-protected)）：

| | 完成的包 | 舱内存耗尽 | 用户的进程被杀 | 被舱杀掉的 agent 进程 |
| --- | --- | --- | --- | --- |
| 每个 worker 一个 cgroup，最多三个 | 27% | 每次 820 到 1,189 次 | 从未 | 每次 36 到 39 个 |
| subactl，固定配额，用 `--shrunk-refuses top`（实验性） | 39% | 从未发生 | 从未 | 没有 |
| subactl，建议配额，用 `--shrunk-refuses top`（实验性） | 54% | 从未发生 | 从未 | 没有 |
| 上面两组，预留线 8% | 61%、63% | 从未发生 | 从未 | 没有 |

**在这种压力下 subactl 胜出**：用建议配额时，完成量是 cgroup 加上限的两倍；预留线为 8% 时，两个 subactl 组都超过两倍。用户的进程可以被杀的时候（radix-h4，第七轮），cgroup 加上限完成了 68%，subactl 是 36%，但那只是因为舱的 OOM killer 在每次运行里都杀掉了用户的进程。

被占走的不超过 30% 时（radix）：

| | 完成的包 | 舱内存耗尽 | 残留进程 |
| --- | --- | --- | --- |
| 每个 worker 一个 cgroup，最多三个 | 69% | 从未发生 | 没有 |
| subactl，固定配额，用 `--shrunk-refuses top`（实验性） | 60% | 从未发生 | 没有 |
| subactl，建议配额，用 `--shrunk-refuses top`（实验性） | 67% | 从未发生 | 没有 |
| 上面两组，预留线 8% | 69%、68% | 从未发生 | 没有 |

**这里两者打平**，只要 subactl 的预留线是 8%，而不是基准测试此前一直用的 15%。更早的轮次、在别的提交上，测得的其他做法都不如这两者：不做隔离完成 4%，每次最多留下 116 个进程（第三轮）；最多四个 worker、结束时杀进程组，完成 37%，每次撑满舱 11.7 万到 21.3 万次（第七轮，临时运行）。

所以，subactl 完成的工作至少和每个 worker 一个 cgroup 加上限一样多，有外部压力时更多，而且既不撑满机器，也不靠杀掉用户的进程来腾地方。除此之外：不论进程是怎么启动的，都不会有东西残留；每个 lease 的结束都有终止码和原因；在结束任何东西之前，planner 都会先得到通知。细节、预留线的曲线、为什么 `--shrunk-refuses top` 还不是默认值、以及没奏效的部分，见 [docs/benchmark.zh-CN.md](docs/benchmark.zh-CN.md#subactl-比-cgroup-加上限多带来什么)。

## 文档

- [docs/integration.zh-CN.md](docs/integration.zh-CN.md)：在现有 agent harness 中使用 subactl：部署、prompt、安全边界。
- [docs/tutorial.zh-CN.md](docs/tutorial.zh-CN.md)：在 subactl 之上构建你自己的 multi-agent harness，附 shell 与 Go 的可运行示例。
- [docs/design.zh-CN.md](docs/design.zh-CN.md)：设计文档，实现与设计不同之处已标注。
- [docs/benchmark.zh-CN.md](docs/benchmark.zh-CN.md)：基准测试：任务、harness、实验设置、假设与结果。
- [docs/testing.zh-CN.md](docs/testing.zh-CN.md)：各测试套件，以及运行它们的 Linux 与 macOS 机器。
- [docs/proposals/overcommit.zh-CN.md](docs/proposals/overcommit.zh-CN.md)：一份待决定的提案：subactld 是否应该在某些情况下超卖内存。
- [api/openapi.yaml](api/openapi.yaml)：API。

## 状态

所有里程碑均已完成：契约与 client（M0）、基线基准测试（M1）、Linux 强制执行（M2）、配额与可观测（M3）、agent 树与通信（M4）、实验（M5）、macOS backend（M6）。验收标准 F1 到 F33 每一条都有自动化测试，需要内核的在真实内核上运行。CPU 公平性（F27）在物理机上达标：旁边一个 lead 占满所有 CPU 时，另一个安静的 lead 的任务耗时上升 1% 到 2%，允许值为 20%。

## 试用

```sh
make build
export SUBACTL_SOCK=/tmp/subactl.sock
bin/subactld --backend fake --capacity 24G &   # 演练：不启动、也不强制任何东西
# 真实运行：Linux 上以 root 运行 "sudo bin/subactld"；macOS 上运行 "bin/subactld"。
bin/subactl host
bin/subactl run --wait=false --memory 8G -- agent     # 打印 lead 的 lease
bin/subactl spawn --parent <lead> --memory 2G -- worker
bin/subactl ls
bin/subactl terminate <lead> --grace 1s
```

使用基准测试的 harness：

```sh
# toy 场景不需要任何工具链，在哪都能跑。
bin/mini-agent --mode without --scenario examples/mini-agent/scenarios/toy.yaml

# 在 subactl 下：先启动 daemon（Linux 上用 root），再运行 lead。
sudo bin/subactld --socket-group "$(id -gn)" &
bin/mini-agent --mode with --scenario examples/mini-agent/scenarios/toy.yaml
bin/subactl top

# 用模型代替剧本，经由 Anthropic Messages API：Anthropic 自己的，或兼容端点。
# --provider 选择一个预设（bin/mini-agent -h 会列出），--base-url 和 --model
# 可以覆盖它，密钥从环境变量读取。
bin/mini-agent --mode with --brain real --prompt "..."
```

完整的基准测试怎么跑，见 [docs/benchmark.zh-CN.md](docs/benchmark.zh-CN.md#运行)。要构建自己的 harness，从[教程](docs/tutorial.zh-CN.md)开始。

## 作为服务安装（Linux）

```sh
sudo install -m 0755 bin/subactld bin/subactl /usr/local/bin/
sudo groupadd --system subactl          # 谁可以启动 agent
sudo groupadd --system subactl-admin    # 谁可以操作所有 lead
sudo install -m 0644 deploy/subactld.service /etc/systemd/system/
sudo systemctl daemon-reload && sudo systemctl enable --now subactld
```

这个 unit 在 daemon 死掉时立即重启它，并给它 -1000 的 OOM 分数。它的 lease 位于服务委派的 cgroup 里，所以 daemon 一死，systemd 就把它们一起清理掉：agent 启动的任何东西都活不过 daemon，不论 daemon 是否回来。

## 开发

构建和测试需要 Go 1.26 或更高版本（见 `go.mod`）。更早的 `go` 命令会自动下载该工具链，除非设置了 `GOTOOLCHAIN=local`。

```sh
make lint test
make integration   # Linux：用 sudo 运行；其他系统：在特权 Docker 容器里运行
```

项目只用 Go 标准库、`golang.org/x/sys` 和 `golang.org/x/term`；引入其他依赖时会有测试失败。`make lint` 还检查每个公开包在 Windows 和 FreeBSD 上都会以上面那条信息构建失败。
