[English](integration.md) | 中文

# 把 subactl 集成到 agent harness

subactl 是 harness 的依赖，不是由 agent 自己安装、也不是由用户加进对话的东西。harness（或部署它的人）负责安装 daemon；harness 把它的 agent 作为 lease 启动，并告诉模型怎么用 CLI；模型只在 bash 工具里调用 `subactl`。本页讲这几步。[教程](tutorial.zh-CN.md)从零搭一个 harness，对派生子 agent、确定配额以及和整棵树通信讲得更细。

## 能覆盖什么

subactl 管的是**进程**。只有当 harness 通过 subactl 把子 agent 作为独立进程启动时，子 agent 才有自己的上限和自己的回收。如果 harness 的子 agent 跑在它自己的进程里（作为线程，或同一个循环里的另一段对话），就没法给它们分别设上限；但仍然可以把整个会话放进一个 lease，见[包裹现有 agent](#包裹现有-agent)。

## 安装 daemon

- **Linux**：按[作为服务安装](../README.zh-CN.md#作为服务安装linux)把 `subactld` 装成 systemd 服务。可以启动 agent 的用户加入 `subactl` 组。运行 agent 的用户不要加入 `subactl-admin`，见[安全边界](#安全边界)。
- **macOS**：以你自己的身份运行 `subactld`。它会监控并杀掉超限的 lease，但内核不做任何强制，见[平台](../README.zh-CN.md#平台)。

subactld 保留一部分内存从不分配出去：默认是内存的 15% 与 8GiB 中较大的那个，最多为一半（16GiB 的机器留给 agent 的是 8GiB，32GiB 是 24GiB，64GiB 是 54.4GiB）。在几乎只跑 agent 的机器上，可以用 `--reserve` 调低，见[平台](../README.zh-CN.md#平台)。

CLI 和 daemon 通过 `SUBACTL_SOCK` 或默认 socket 找到彼此。在 lease 内部，`SUBACTL_SOCK`、`SUBACTL_LEASE_ID` 和 `SUBACTL_SCRATCH` 已经设好。

## 包裹现有 agent

不做任何其他集成，把整个 agent 会话作为一个 lead 运行：

```sh
subactl run -it --memory 16G -- claude
subactl run -it --memory 16G -- codex
```

`-it` 转接终端，agent 用起来和直接运行一样。你得到的是：

- 会话启动的一切都有一个硬上限：agent 本身、它的工具、工具启动的 dev server 和浏览器；
- 会话结束时，不管怎么结束（你退出、它崩溃、终端关闭），它启动的一切都会被回收；
- `subactl top` 和 `subactl trace LEASE --tree` 显示内存用在了哪里。

停在额度上限处等待的会话并没有结束：像 `claude` 这样的 agent 会停在提示符处，它启动的东西继续在 lead 的上限之内运行，直到你退出它，那时才会被回收。

得不到的是：每个子 agent 各自的上限。那需要 harness 通过 subactl 启动每个子 agent。

## 通过 subactl 启动子 agent

harness 不再自己启动子 agent 的进程，而是把每个子 agent 作为子 lease 启动：

```sh
subactl spawn --wait --kind worker --memory "$(subactl suggest worker 2>/dev/null)" --wall 30m \
  -- my-agent --task task-1.md
```

`--wait` 以 JSON 打印终止记录。退出状态：子 agent 以 2xx 结束为 0，否则为 3，请求被拒绝为 1。因为没有空间而被拒（`parent_budget`、`mem_budget`、`capacity_shrunk`）意味着"等一等再申请"，不是失败。

要跑一份任务列表，用一条命令把它们全部启动，而不必自己写这个"等一等再申请"的循环：

```sh
subactl dispatch --detach --kind worker --wall 30m --from tasks.txt -- my-agent --task {}
```

它每行启动一个子 agent，按顺序，在父 lease 的内存允许的范围内同时尽量多跑；以 413 结束的任务会加内存重试，以 503 结束的任务按原大小重试。`--backfill` 和 `--head-wait` 规定较小的任务最多能越过一个放不下的任务多少个，以及一个始终放不下的任务何时放弃；其余参数见 `subactl dispatch --help`。每个任务的结果在 `--out` 下的 `TASK.json` 里。

Go client、子 agent 再派生子 agent、把控制消息转进 agent 循环，见[教程](tutorial.zh-CN.md)。

## 告诉模型

在 subactl 下做规划的模型需要知道怎么用它。这些知识由 CLI 自己携带，和它的版本一致：

- `subactl guide` 打印 agent 如何使用 subactl：何时派生、如何确定配额、如何同时运行多个子 agent，以及每种拒绝原因和每个终止码该怎么处理。它不需要 daemon。
- `subactl help` 列出所有命令；`subactl COMMAND --help` 打印一个命令的参数和示例。

agent 在 subactl 下运行时，把 guide 放进 system prompt：

```sh
if [ -n "$SUBACTL_LEASE_ID" ]; then
  subactl guide >> "$PROMPT_FILE"
fi
```

或者告诉模型在启动任何子 agent 之前先运行 `subactl guide`。不要把 guide 复制进你的 harness：它随 CLI 变化。

## 安全边界

在 Linux 上，subactl 按 cgroup 归属识别调用者。lease 内的进程以该 lease 的身份行事，并且只能作用于自己的子树。其他任何进程都是 **operator**，按 uid 授权：可以操作该 uid 的每一个 lead；`subactl-admin` 的成员可以操作每一个 lead。

离开自己 lease 的进程会被捕获（451）。但由另一个服务替 agent 启动的进程不在此列：`systemd-run --user`、tmux server、docker daemon。这样的进程运行在所有 lease 之外，subactl 不计算它，而且在 subactl 看来它是 operator：它可以结束或调整 agent 的兄弟节点，以及同一用户的每一个 lead。如果该用户在 `subactl-admin` 组里，它可以对机器上的每一个 lead 这样做：operator 的权限来自它的 uid，而不是它进程的组。

在 Linux 上，agent 只带着所运行用户的主组和 subactld socket 的组运行，不带该用户的其他任何组。因此，即使用户在 `docker` 组里，它的 agent 也不能通过 docker socket 获得等同 root 的权限。agent 确实需要的组用 `subactld --agent-groups NAME,...` 放行；`subactl-admin` 永远不会被放行。但由另一个服务替 agent 启动的进程会带上那个服务的组，而那通常是该用户的全部组。

所以，对于你不信任的 agent：

- 用一个专门的用户运行它们，这个用户只在 `subactl` 组里，不在任何其他组里，包括 `subactl-admin` 和 `docker`，这样逃逸出去的进程也得不到什么；
- 不要让它们能接触到每用户的服务管理器、tmux server 或容器运行时；
- 记住 subactl 不隔离文件和网络。

在 macOS 上，subactl 只做监控，完全不是安全边界。

## 其他语言

唯一的契约是 [api/openapi.yaml](../api/openapi.yaml)：Unix socket 上的 HTTP。[client](../client) 是 Go client。在其他语言里，可以调用 CLI 并解析它的 JSON 输出，或者从 OpenAPI 文件生成 client。subactl 不提供其他语言的 client。
