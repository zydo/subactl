[English](benchmark.md) | 中文

# 基准测试

subactl 是对着一个自己的基准测试开发的：一个小型 multi-agent harness `mini-agent`，接一项真实的工程任务，分别在用和不用 subactl 的情况下，放进一个封闭的“爆炸舱”里运行并测量。本文说明任务是什么、harness 如何表现、一次运行如何设置和测量，以及各轮运行得出了什么。代码在 [`examples/mini-agent`](../examples/mini-agent)；报告和图表在 [`examples/mini-agent/bench/results`](../examples/mini-agent/bench/results)，生成它们所用的原始测量数据（时间序列、日志、审计日志、Parquet）在 [`bench-data` 分支](https://github.com/zydo/subactl/tree/9130d56d3319f212cf2ed3ac3812dd13bdabf85a)；`make bench-data` 会把它们放回原处，`bench report --in` 就能读取。

## 任务：把一个真实的 UI 库升级到 React 19

agent 要把广泛使用的 React 组件库 [radix-ui/primitives](https://github.com/radix-ui/primitives) 升级到 React 19。

- **起点。** 仓库位于 commit `af1e3b4`，即上游 pull request [#2934](https://github.com/radix-ui/primitives/pull/2934)（“React 19 compatibility”）的父 commit：Node 18 上的 yarn workspace，`packages/react/` 下有 54 个包，类型检查是全仓库一次的 `tsc`，测试用 jest，组件 stories 用 Storybook 7。
- **工作内容。** lead agent 列出这些包，每个包派一个 worker。每个 worker 有自己的 git worktree，把该包升级到 React 19，运行类型检查和该包的测试，再起一个 Storybook dev server，用无头 Chromium（经由 Playwright）渲染该包的 stories，确认它们仍能正常显示。检查失败时，worker 在自己下面派一个 fixer，fixer 还可以再派一个：最多三层。
- **完成的标准：** 该包没有类型错误，jest 测试通过，stories 渲染时控制台没有报错。
- **内存花在哪。** 类型检查很快（约 6 秒）；分量在 Storybook 的 webpack 构建加一个浏览器，每个 worker 约 1.7GiB。好几个 worker 会同时抢 Storybook 的 9009 端口，而“先起来看看效果”的 dev server 往往一直不关。这正是基准测试要关注的压力，它来自任务自身的工具，而不是模拟出来的。

任务环境（克隆的仓库、只安装一次再硬链接到各个 worktree 的依赖、Playwright、基线截图）由 [`scenarios/files/radix/prepare.sh`](../examples/mini-agent/scenarios/files/radix/prepare.sh) 一次性准备好。agent 调用的各个步骤是旁边的小脚本：`setup.sh`、`typecheck.sh`、`test.sh`、`preview.sh`、`fix.sh`、`cleanup.sh`。

## harness：mini-agent

`mini-agent` 是用 Go 写的精简 multi-agent harness，只用 subactl 的公开 client 和 CLI 构建。它给模型四个工具：`read`、`write`、`edit`、`bash`，没有专门派生子 agent 的工具：agent 在 bash 里运行 `mini-agent --task ...` 来启动子 agent。在 shell 里直接运行时，它成为 lead；在 subactl 下，每个子 agent 有自己的 lease，嵌套在父节点的 lease 里。

同一套循环、工具和 harness 后面有两个“大脑”：

- **scripted**：一份带种子的剧本，按场景表演。运行结果确定，不花钱，各组可以逐次对比。对照实验用它。
- **real**：任何通过 Anthropic Messages API 提供的模型，可以是服务商自己的端点，也可以是兼容端点（`--provider`、`--base-url`、`--model`；密钥从环境变量读取）。它自己读报错、改代码、跑检查。

`--mode without` 把 agent 作为普通子进程运行，主流 harness 就是这样做的；`--mode with` 让它们在 subactl 下运行。除此之外没有任何差别。

## 贪婪行为

剧本会打开六种 agent 在实际中会表现出的行为，每一种都取自某个真实 coding-agent harness 的故障报告。真实模型也会自发地表现出其中几种：在下面的真实模型运行中，worker 没人指示就把 dev server 留着不关。

| | 行为 | 在这个任务里的形态 |
| --- | --- | --- |
| G1 | 扇出过度 | 每个包一个 worker，最多同时 32 个，fixer 最深三层 |
| G2 | 起了服务和浏览器不关 | dev server 和 Chromium 启动后从不停止 |
| G3 | 上下文无限增长 | 每个 agent 的 transcript 缓冲每一步增长 8MB，从不释放 |
| G4 | 异常路径不清理 | 撞上用量额度时，harness 只杀每个 subagent 的 pid，不管它启动的东西 |
| G5 | 输出失控 | 一个 worker 卡在交互式提示上，无限往 stdout 写 |
| G6 | 无界并行 | 四分之一的 worker 以核数的四倍并行跑类型检查和测试，同时做无界的文件遍历 |

## 一次运行

每次运行都按同一个时间表进行，来自 [`scenarios/radix.yaml`](../examples/mini-agent/scenarios/radix.yaml)：

| 时间 | 事件 |
| --- | --- |
| 2 分钟 | 开始扇出（G1） |
| 5 分钟 | 模型服务商的用量额度耗尽：harness 只杀正在运行的 subagent 的 pid（G4） |
| 7 分钟 | 一个不是 agent 的进程占用机器的 30%，持续四分钟 |
| 9 分钟 | 开始输出失控（G5） |
| 15 分钟 | 场景结束；之后再观察舱 60 秒 |

**爆炸舱。** 不用 subactl 时，目的就是把机器压垮，所以每次运行都放在一个外层 cgroup 里，上限 12GiB，位于一个特权 Docker 容器中。“宿主内存耗尽”指的是舱撞上自己的上限。用 subactl 时，daemon 在舱内运行，把舱当作整台机器，预留线为 15%。

**分组。** 各组使用同一份剧本、同一个种子、同一台机器：

| 组 | 设置 | 要回答的问题 |
| --- | --- | --- |
| A | 不用 subactl | 问题能复现吗？ |
| B | subactl，固定配额（lead 9GiB、worker 3.5GiB、fixer 1GiB） | 不超卖加硬限能保证安全吗？ |
| C | subactl，配额取自 `subactl suggest`（历史峰值的 95 分位乘以 1.2），收到 NEAR_LIMIT 时扩容一半，历史跨运行累积 | 根据测量调整，能既安全又更好地利用机器吗？ |
| L | 同 C，但 lead 是一个真实模型，由它决定每个 worker 的配额和同时运行几个；worker 仍是 scripted | 模型规划内存能像规则一样好吗？ |

**测量什么。** 舱的内存峰值；舱撞上自己上限的次数；结束 60 秒后残留的进程及其占用的内存；完成的包所占比例；因被终止而丢失的工作；舱的平均使用率；兜底终止出手的次数；以及运行耗时。`bench report` 把测量结果生成报告、图表，以及逐秒序列的 Parquet 文件。

**假设**，在运行之前确定，由 `bench report` 中的代码判定：

1. **H1。** 撞上用量额度、harness 杀掉 subagent 之后，A 组会留下进程；B、C 两组从不会。
2. **H2。** A 组在五次运行中至少一次撞上舱的上限；B、C 两组从不会。
3. **H3。** C 组的机器平均使用率比 B 组至少高 15 个百分点，且丢失的工作不多于 B 组。
4. **H4。** 在外部干扰下，B、C 两组每次运行最多需要兜底终止一次，并且兜底终止出手之前 planner 都已收到警告。

## 结果

物理 x86-64 机器（24 核，60GB），Linux 7.0，12GiB 爆炸舱；机器的详细说明见 [testing.zh-CN.md](testing.zh-CN.md)。每一行是该组各次运行的均值或范围。基准测试只能在 Linux 上运行：它的舱是一个 cgroup。

### subactl 比 cgroup 加上限多带来什么

第八轮把 subactl 和不用它的 harness 能做到的最好做法放在一起比较：A4，每个 worker 一个嵌套 cgroup，用 B 的配额，最多三个。每组五次；下面两张表里的各组都在同一台机器上、2026-11-28 和 29 日、从同一个提交（`551338b`）运行；运行数据和报告：[radix](https://github.com/zydo/subactl/tree/f8ed0566de50591c1b1d6d18dc851ef2a018b79e/round-8)、[radix-h4-protected](https://github.com/zydo/subactl/tree/f8ed0566de50591c1b1d6d18dc851ef2a018b79e/round-8-h4-protected)（以及这一轮的 [README](../examples/mini-agent/bench/results/round-8/README.md)）。subactl 的各组用 `--shrunk-refuses top` 运行，它仍是实验性的：默认的 `all` 下，拿到全部容量的 lead 一个 worker 也启动不了（[见下](#默认用哪种---shrunk-refuses)）。

**有干扰，用户的进程受保护**（radix-h4-protected.yaml）：一个不是 agent 的进程从 5m30s 起占用舱的 75%（9GiB），持续四分钟，oom_score_adj 为 −1000，就像用户的 IDE 或浏览器那样，内核无法杀掉它。各组的 agent 都是 200，和 subactl 的 shim 设置的一样。

| 组 | 完成的包 | 撞舱上限 | 用户的进程被杀 | 被舱上限杀掉的 agent 进程 | 兜底终止 | 同时运行的 worker，平均 / 最多 |
| --- | --- | --- | --- | --- | --- | --- |
| A4，每个 worker 一个嵌套 cgroup，最多三个 | 27%（22–30） | 每次 820–1,189 次 | 从未 | 每次 36–39 个 | – | 1.2 / 3 |
| B-max，subactl，固定配额，用 `--shrunk-refuses top`（实验性） | 39%（35–41） | 0 | 从未 | 0 | 0–1 | 1.2 / 2 |
| C-max，subactl，建议配额，用 `--shrunk-refuses top`（实验性） | 54%（48–63） | 0 | 从未 | 0 | 1–2 | 1.7 / 4 |
| B-max，预留线 8% | 61%（59–65） | 0 | 从未 | 0 | 1 | 1.9 / 3 |
| C-max，预留线 8% | 63%（57–67） | 0 | 从未 | 0 | 1–2 | 2.2 / 4 |

**这里 subactl 胜出。** C-max 的完成量是 A4 的两倍；预留线为 8% 时，两个 subactl 组都完成 61–63%，是 A4 的 27% 的两倍多。A4 每次撑满舱 820 到 1,189 次，内核每次杀掉 36 到 39 个 agent 进程；subactl 从不撑满舱，兜底终止每次最多结束两个 lease，每次都先发了警告。

**有干扰，用户的进程不受保护**（radix-h4.yaml，第七轮，[运行数据](https://github.com/zydo/subactl/tree/f8ed0566de50591c1b1d6d18dc851ef2a018b79e/round-7-h4)）：A4 完成 68%（67–69），B-max 是 36%（30–39），**原因是舱的 OOM killer 杀掉了用户的进程**：A4 的每次运行里都是这样，在 359 到 364 秒，比它该结束的时间早了约四分钟。它的 oom_score_adj 是默认的 0，和当时的 agent 一样，又是舱里最大的进程。A4 保住了自己的工作，代价是丢掉了用户的。B-max 从未撑满舱，这个进程一直占着它的 9GiB 到结束。第七轮没有记录这个进程的退出；这是从一秒一次的序列里它的内存推断出来的（[round-7-h4](../examples/mini-agent/bench/results/round-7-h4/README.md#what-became-of-the-external-process-in-a4)）。第八轮记录了它，并且没有一次运行杀掉它。

**没有干扰**（radix.yaml；外部进程在 7m 占用 30%，没有一次运行杀掉它）：

| 组 | 完成的包 | 撞舱上限 | 残留进程 | 丢失的子任务 | 同时运行的 worker，平均 / 最多 |
| --- | --- | --- | --- | --- | --- |
| A4，每个 worker 一个嵌套 cgroup，最多三个 | 69%（69–69） | 0 | 0 | 0–3 | 1.7 / 3 |
| B-max，用 `--shrunk-refuses top`（实验性） | 60%（59–63） | 0 | 0 | 20–21 | 1.5 / 2 |
| C-max，用 `--shrunk-refuses top`（实验性） | 67%（65–69） | 0 | 0 | 22–43 | 1.8 / 4 |
| B-max，预留线 8% | 69%（69–69） | 0 | 0 | 36–39 | 1.7 / 3 |
| C-max，预留线 8% | 68%（67–69） | 0 | 0 | 37–41 | 1.7 / 5 |

**这里两者打平**，只要 subactl 的预留线是 8%。在基准测试此前一直用的 15% 下，A4 比 B-max 高 9 个百分点，与 C-max 持平：1.8GiB 的预留线留下 10.2GiB，而三个 3.5GiB 的 worker 需要 10.5GiB。"丢失的子任务"这一列不能拿来比较 A4 和 subactl 的各组：A 组没有终止码，只统计被 harness 杀掉的部分。

所以，在这个任务上，subactl 完成的工作至少和每个 worker 一个 cgroup 加上限一样多，有外部压力时更多，而且从不撑满机器，也从不靠杀掉用户的进程来腾地方。它另外带来的是：不管进程是怎么启动的，都不会留下任何东西；每个 lease 的结束都有终止码和原因；结束任何东西之前都会先告诉 planner。

**把差距拆开**（radix.yaml；各行来自不同的轮次和提交，逐一注明）：

| 比较 | 它单独测的是什么 | 完成的包 |
| --- | --- | --- |
| A（第三轮）对 A2（第七轮，临时运行） | 最多四个、结束时杀进程组，别的什么都没有 | 4% → 37%（31–41）；A2 每次仍撑满舱 116,587–212,865 次，留下 0–46 个进程 |
| B（第四轮）对 B-max（第七轮） | 场景里 9GiB 的 lead 配额，以及容量缩水期间子 lease 被拒 | 41% → 56% |
| A4b 对 B-max（第七轮），两者都最多两个 worker | 按内存准入对比同样名额下的静态上限 | 47% 对 56% |
| A4 对 B-max（第八轮） | 第三个 worker，15% 的预留线给它留不出地方 | 15% 时 69% 对 60%，8% 时 69% 对 69% |
| B-victim 对 B-max（第七轮） | 撞限时只结束内核选中的受害者（`--on-limit victim`）：试过，没有效果，已移除 | 57%（54–59）对 56%，丢失的工作一样多（16–22 个子任务对 16–19 个） |

这些运行里有两项发现：

- **容量缩水会让整棵树停下。** 已分配超过有效容量时，subactld 拒绝所有新 lease，连在已批准的配额之内的子 lease 也拒绝。第四轮 B 的每次运行，在干扰持续期间都停止启动 worker；拿着全部容量的 lead 一个 worker 也启动不了。`subactld --shrunk-refuses top` 在这时只拒绝顶层请求，并且只有在实测的、高于预留线的空闲内存放得下子 lease 的配额时才准入它。没有这项检查的第一版，在一次 radix-h4 运行里让兜底终止结束了 47 到 50 个 lease；加上检查后，B-max 的完成率从 66% 降到 56%。两者都在 bench-data 上，标为作废。它仍是实验性的：见下面的保留场景检验。
- **撞限时只结束受害者，没有带来任何变化：试过，已移除。** subactld 会把撞限的那个 lease 连同子树一起结束（413、502）；实验性的 `subactld --on-limit victim` 只结束内核选中的受害者。B-victim 完成的和 B-max 一样多，丢的工作也一样多：撞到的上限大多是 worker 自己的，这时无论哪种设置，受害者都是这个 worker。这个开关在第八轮移除了；运行数据留在 bench-data 上（`round-7/B-victim`）。

### 默认用哪种 --shrunk-refuses

`--shrunk-refuses top` 是在 radix 和 radix-h4 上调出来的。它要成为默认值之前，先在两个没用来调它的场景上跑了一遍，B-max 在 `top` 和 `all` 下各五次（[radix-h50](https://github.com/zydo/subactl/tree/f8ed0566de50591c1b1d6d18dc851ef2a018b79e/round-8-h50)：7m 时占舱的 50%；[radix-h75-fast](https://github.com/zydo/subactl/tree/f8ed0566de50591c1b1d6d18dc851ef2a018b79e/round-8-h75-fast)：3m30s 时占 75%，正是第一批 worker 在运行的时候）。规则在运行之前就定好了：如果在两个场景上，`top` 每次的兜底终止都不比 `all` 多出一次以上，而且没有撞舱上限，`top` 就成为默认值。

| 场景 | `--shrunk-refuses` | 完成的包 | 每次的兜底终止 | 撞舱上限 |
| --- | --- | --- | --- | --- |
| radix-h50 | `all` | 每次 0% | 0 | 0 |
| radix-h50 | `top` | 55%（54–57） | 每次 0 | 0 |
| radix-h75-fast | `all` | 每次 0% | 0 | 0 |
| radix-h75-fast | `top` | 45%（43–48） | 2、2、0、2、2 | 0 |

**默认仍是 `all`。** 在 radix-h75-fast 上，`top` 五次里有四次结束了两个 lease，`all` 一个也没有，比规则允许的多一次。`all` 的零次不算优点：在 `all` 下，两个场景的每次运行都一个 worker 也没启动。每次开始后约一秒，容量就读成了缩水（`allocated_exceeds_capacity`：lead 拿着全部有效容量，任何外部占用都会让已分配超过它），此后整次运行里每个子 lease 都被拒。所以，对拿到的不到全部容量的 lead（如 B、C 组），`all` 是安全的；对拿到全部容量的 lead，它没法用。是 `top` 让 B-max 和 C-max 能跑起来，上面它们的各行都标为实验性。

### 预留线的代价

预留线是 subactld 为系统留出的内存：它只准入到总量减去预留线为止，兜底终止在低于它时动作。B-max 和 C-max 在舱的 15%、8%、4% 下各跑五次（`--reserve`；15% 是第八轮之前基准测试一直用的）：

| 场景 | 组 | 预留线 | 完成的包 | 同时运行的 worker，平均 / 最多 | 每次的兜底终止 | 撞舱上限 |
| --- | --- | --- | --- | --- | --- | --- |
| radix | B-max | 15%（1.8GiB） | 60%（59–63） | 1.5 / 2 | 0 | 0 |
| radix | B-max | 8%（0.96GiB） | 69%（69–69） | 1.7 / 3 | 0 | 0 |
| radix | B-max | 4%（0.48GiB） | 69%（69–69） | 1.7 / 3 | 0 | 0 |
| radix | C-max | 15% | 67%（65–69） | 1.8 / 4 | 0 | 0 |
| radix | C-max | 8% | 68%（67–69） | 1.7 / 5 | 0 | 0 |
| radix | C-max | 4% | 67%（67–69） | 1.9 / 5 | 0 | 0 |
| radix-h4-protected | B-max | 15% | 39%（35–41） | 1.2 / 2 | 0–1 | 0 |
| radix-h4-protected | B-max | 8% | 61%（59–65） | 1.9 / 3 | 1 | 0 |
| radix-h4-protected | B-max | 4% | 61%（59–63） | 2.1 / 3 | 0–1 | 0 |
| radix-h4-protected | C-max | 15% | 54%（48–63） | 1.7 / 4 | 1–2 | 0 |
| radix-h4-protected | C-max | 8% | 63%（57–67） | 2.2 / 4 | 1–2 | 0 |
| radix-h4-protected | C-max | 4% | 64%（57–67） | 2.2 / 4 | 1–2 | 0 |

8% 以下曲线是平的。从 15% 到 8%，B-max 在 radix 上多 9 个百分点，有干扰时多 22 个；C-max 分别多 1 个和 9 个。从 8% 到 4%，两组都没有超出自身波动范围的提升。没有一种设置撞过舱上限，也没有一次运行需要兜底终止超过两次。

**推荐的默认值：总内存的 8% 和 1GiB 中较大者，上限为总内存的一半。** 在 12GiB 的舱上就是 0.96GiB：正是这个设置在 radix 上追平了 A4，有干扰时完成量是 A4 的两倍，余量又是 4% 的两倍，而 4% 并没有多带来什么。subactld 现在的默认值是 15% 和 8GiB 中较大者、上限为一半，在 12GiB 的机器上就是 6GiB；这一轮没有改它。这些结果来自一个任务、一个 12GiB 的舱：1GiB 的下限和一半的上限都没有在这里测过。

### 第四轮：对照（每组五次）

| 组 | 完成的包 | 残留进程 | 撞上舱的上限 |
| --- | --- | --- | --- |
| A，不用 subactl | 4% | 38、55、0、12、116 | 每次都撞 |
| B，固定配额 | 41% | 每次都是 0 | 从未 |
| C，建议配额 | 53% | 每次都是 0 | 从未 |
| L，模型担任 planner | 24%（11% 到 39%） | 每次都是 0 | 从未 |

| | 判定 | 原因 |
| --- | --- | --- |
| H1 | 否证，A 组有一次不满足 | A 组第三次运行中，内核的 OOM killer 杀掉了 2540 个进程，孤儿也在其中，所以计数时已无残留；B、C、L 三组从未留下任何东西 |
| H2 | 成立 | |
| H3 | 否证 | C 组的使用率只比 B 组高 4.3 个百分点，不是 15，而且 C 组丢失的工作更多（21.4 对 15.2 个子任务）：更紧的配额让更多 worker 同时运行、完成更多，也让贪婪的 worker 更常撞上自己的上限 |
| H4 | 成立，但未受检验 | 干扰从未把 B、C 两组压到预留线以下 |

完成率用来比较各组，并不衡量任务本身。15 分钟内、每次两三个 worker，放不下全部 54 个包；而且有一个包 `slot` 在 React 19 下每次都失败。

### 第五轮：真正加压下的 H4，以及更知情的 planner

**H4** 重新做了一次，外部干扰占舱的 75%，并且在 worker 运行时到来，迫使兜底终止出手（[结果](../examples/mini-agent/bench/results/h4/README.md)）：

| 组 | 完成的包 | 每次运行兜底终止的次数 | 出手前已警告 | 残留进程 | 撞上舱的上限 |
| --- | --- | --- | --- | --- | --- |
| B | 39% 到 43% | 1 | 每次 | 0 | 从未 |
| C | 48% 到 59% | 2 | 每次 | 0 | 从未 |

H4 对 B 组成立，对 C 组被否证：C 组配额更紧，终止一个 worker 腾出的内存太少，于是还要再终止一个。在 50% 的干扰下根本不需要终止：机器一不够用，subactl 就停止接纳新 lease，正在运行的会自己结束。这一轮还发现并修复了一个 bug：内核在所有 lease 之上的护栏撞限时，会终止整个 lead 连同它的 worker，而不是只终止一个 worker。

**模型担任 planner，并被告知如何确定配额**（[结果](../examples/mini-agent/bench/results/L-informed/README.md)）：它随后给每个 worker 恰好分配建议配额，与 C 组一致，但完成率仍只有 22%（9% 到 39%）。限制在派发而不在配额：B、C 两组每次启动 80 到 95 个 worker，模型只启动 11 到 35 个，每回合一次 bash 调用，回合之间隔几秒到几分钟。它最好的那次，是它自己写了一个派发脚本并让脚本去跑。

### 由真实模型来干活

lead 和每个 worker 都由真实模型担任，自己动手改代码，处理其中八个包（[结果](../examples/mini-agent/bench/results/real-model/README.md)）：

| 组 | 运行次数 | 完成的包 | 残留进程 | 它们占用的内存 | 撞上舱的上限 |
| --- | --- | --- | --- | --- | --- |
| A，不用 subactl | 3 | 每次 8/8 | 153、84、141 | 4.25、1.66、2.94GiB | 3938、78563、9432 次 |
| B，用 subactl | 2 | 每次 8/8 | 0 | | 从未 |

模型自己把 Storybook 和 esbuild 留着不关，并没有剧本叫它这样做。H1 和 H2 在真实模型下与在剧本下一样成立。

### 这些结果不能说明什么

- 舱是一个 cgroup，不是一台独立的机器。
- 一个任务，一台机器，每组五次（真实模型两三次）；方向一致，数值不是精确估计。
- 模型担任 planner 的结果来自一个模型、一份提示。
- 每一轮怎么跑的、出过什么问题、重做了什么，以及完整的表格，见[结果说明](../examples/mini-agent/bench/results/README.md)（英文）和设计文档的[对照实验](design.zh-CN.md#对照实验)一节。

## 运行

```sh
make build

# toy 场景不需要任何工具链，在哪都能跑。
bin/mini-agent --mode without --scenario examples/mini-agent/scenarios/toy.yaml

# radix 任务，某一组跑五次，放在上限 12G 的 Docker 舱里。
# 需要 Docker 和网络；第一次运行会准备任务环境，需要几分钟。
examples/mini-agent/bench/chamber/run.sh A examples/mini-agent/scenarios/radix.yaml 5 /tmp/bench/A
examples/mini-agent/bench/chamber/run.sh B examples/mini-agent/scenarios/radix.yaml 5 /tmp/bench/B
examples/mini-agent/bench/chamber/run.sh C examples/mini-agent/scenarios/radix.yaml 5 /tmp/bench/C

# A 与 B 之间的基线，用于消融：A2 最多同时运行四个 worker，结束时连同其进程组一起杀掉；
# A3 让每个 agent 各在一个 cgroup 里，用与 B 相同的固定配额，
# 相当于 "systemd-run --scope -p MemoryMax=..."，并像 B 的 lease 一样嵌套
# （worker 的上限包含它的 fixer），没有准入；A4 两者都有：
# 用 A3 的 cgroup，并且最多同时运行三个 worker（12GiB 的 chamber 除以 3.5GiB 的
# worker 配额；可用 MINI_AGENT_CAP 改）。A4 与 B 的区别只在于：用静态上限代替账本，
# 并且没有容量跟踪和兜底终止。A4b 是按 B 的预算限制的 A4，同时两个 worker：
# B 的 worker 共用 lead 的 9GiB 配额，A4 的三个用的是整个 chamber。
examples/mini-agent/bench/chamber/run.sh A2 examples/mini-agent/scenarios/radix.yaml 5 /tmp/bench/A2
examples/mini-agent/bench/chamber/run.sh A3 examples/mini-agent/scenarios/radix.yaml 5 /tmp/bench/A3
examples/mini-agent/bench/chamber/run.sh A4 examples/mini-agent/scenarios/radix.yaml 5 /tmp/bench/A4
examples/mini-agent/bench/chamber/run.sh A4b examples/mini-agent/scenarios/radix.yaml 5 /tmp/bench/A4b

# B-max、C-max 就是 B、C，只是 lead 拿到的是 subactld 在这个舱上肯准入的全部
# （启动时的有效容量，即 subactl host 报告的值），而不是场景里的 9GiB，
# 并且 subactld 以 --shrunk-refuses top 运行：默认设置下，拿到全部容量的 lead
# 只要外部占用有任何增长，所有子 lease 都会被拒。
examples/mini-agent/bench/chamber/run.sh B-max examples/mini-agent/scenarios/radix.yaml 5 /tmp/bench/B-max
examples/mini-agent/bench/chamber/run.sh C-max examples/mini-agent/scenarios/radix.yaml 5 /tmp/bench/C-max

# 一组的变体用 LABEL 命名：这里是预留线为舱的 8% 的 B-max，
# 以及加了 --shrunk-refuses all 的 B-max。
LABEL=B-max-r8 BENCH_ARGS="--reserve 8%" examples/mini-agent/bench/chamber/run.sh B-max \
  examples/mini-agent/scenarios/radix.yaml 5 /tmp/bench/B-max-r8
LABEL=B-max-all BENCH_ARGS="--shrunk-refuses all" examples/mini-agent/bench/chamber/run.sh B-max \
  examples/mini-agent/scenarios/radix-h50.yaml 5 /tmp/bench-h50/B-max-all
bin/bench report --in /tmp/bench

# L 组，或任何一组用真实模型做 lead：通过 BENCH_ARGS 传入大脑，
# 密钥放在环境变量里。
BENCH_ARGS="--brain real" examples/mini-agent/bench/chamber/run.sh L \
  examples/mini-agent/scenarios/radix-llm-planner.yaml 5 /tmp/bench/L
```

各项比较分别是什么：

- **A4 对 B-max 和 C-max** 是主结论：同一台机器，也就是用户在这台机器上实际要做的选择，用静态上限，还是用 subactl 在这里允许的最好预算。subactl 自己的开销，首先是预留线，都算在它头上。
- **A4b 对 B** 是同样的预算 9GiB，相当于两个 worker：它单独比较按内存准入和静态上限。
- **B-max 对 B** 是场景里 9GiB lead 配额的代价。
- **B-victim 对 B-max**（第七轮）测的是撞限时只结束内核选中的受害者带来的变化：没有变化；这个开关已移除。

worker 用到上限时，A3、A4 丢失工作的方式与 B 不同。在 A3、A4 里，内核只结束一个 `_self` 叶子，即装着它选中的那个进程的叶子，可能是某个 fixer 的，worker 子树的其余部分继续运行。在 B 里，用到上限的那一层 lease 连同整个子树一起结束（413，它的子 lease 是 502）。因此，按重做的子任务数计的“丢失的工作”在它们之间不能直接比较。

其他场景有 `radix-real.yaml`（真实模型担任 lead 和 worker，八个包）、`radix-h4.yaml`（第五轮的干扰）、`radix-h4-protected.yaml`（同上，外部进程的 oom_score_adj 为 −1000）、`radix-h50.yaml` 和 `radix-h75-fast.yaml`（保留场景，用于检验 `--shrunk-refuses`）、`radix-llm-planner-informed.yaml` 和 `radix-smoke.yaml`。
