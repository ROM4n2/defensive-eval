# 从 DFS 对照实验到通用 Agent 评测：技术路线研究

2026-12-17 · 独立研究线 · 代码基线 `f78a975` · [方向决策 ADR-0002](../adr/0002-agent-evaluation-core.md) · [原先导实验 ADR-0001](../adr/0001-agent-workflow-evaluation.md)

**问题：** 如果把 Pi + DFS 换成自研 Harness，甚至把 Git 补丁换成业务状态变化，能否不改评测内核，仍然回答「比较了什么、是否可比、是否真做到了、代价是多少」？

**结论：** 采用通用内核和软件工程领域包。先把固定的三组实验迁成一份可重放的实验定义，而不是先换语言、重写沙箱或建平台。最先需要验证的自研能力是：**在给出分数前，能说明哪些证据成立、哪些比较不成立。** 下文是技术路线建议，不代表新框架已实现。

建议对外展示的第一个用例：给两个实验目录，离线生成可比性报告。从「7/8 比 5/8 高」下钻到配对任务、被测版本、验证器差异、成本和证据；遇到规则变化时显示不能归因的原因。再接入自研 Harness，复用同一题库与验收器。这比只演示如何发起一批容器更能说明项目价值。

## 1. 六个参考项目：借鉴什么，在哪里停止

取证方式：用 Context7 和官方站点定位概念，再读固定提交下的源文件。下表均为 **A 级一手材料**，链接固定到完整提交，反引号为原文符号；末列为本项目建议。未实跑第三方框架，不做性能排名。选择标准是能直接检验本项目的设计假设，而非社区热度。

| 项目及根许可证 | 源码或官方材料 | 采用与取舍 |
|---|---|---|
| Harbor 0.28.0 · [Apache-2.0](https://github.com/harbor-framework/harbor/blob/5e117052dfa4a6262c93fc5d5655473b0ce38969/LICENSE) | [JobConfig](https://github.com/harbor-framework/harbor/blob/5e117052dfa4a6262c93fc5d5655473b0ce38969/src/harbor/models/job/config.py#L517-L570) 已有 `n_samples`、`n_concurrent_trials`、`retry`、`agents`；[TrialConfig](https://github.com/harbor-framework/harbor/blob/5e117052dfa4a6262c93fc5d5655473b0ce38969/src/harbor/models/trial/config.py#L508-L529) 分离 task、agent、environment 和 verifier。 | 第一个执行后端。内核编译试次和决定重试，适配器按单次尝试执行；不允许后端悄悄再扩样或重试。批处理须先证明逐次映射等价。 |
| Inspect AI · [MIT](https://github.com/UKGovernmentBEIS/inspect_ai/blob/4e6eb58fc6c702844bdc7a3765bb6600370af2b2/LICENSE) | [Task](https://github.com/UKGovernmentBEIS/inspect_ai/blob/4e6eb58fc6c702844bdc7a3765bb6600370af2b2/src/inspect_ai/_eval/task/task.py#L96-L113) 组合 dataset、solver/agent、scorer 与 epochs；[Epochs](https://github.com/UKGovernmentBEIS/inspect_ai/blob/4e6eb58fc6c702844bdc7a3765bb6600370af2b2/src/inspect_ai/_eval/task/epochs.py#L4-L20) 单列 reducer。[官方指标说明](https://inspect.aisi.org.uk/metrics.html) 区分题内归并和跨题统计。 | 保留单次分数，聚合另置。验证器不写死在被测 Agent 内；不要求任意外部程序实现 Python Solver。 |
| SWE-bench · [MIT](https://github.com/SWE-bench/SWE-bench/blob/02e7a74ffd0b707aab73d203fe87bdc7c76afc8e/LICENSE) | [执行证明](https://github.com/SWE-bench/SWE-bench/blob/02e7a74ffd0b707aab73d203fe87bdc7c76afc8e/swebench/harness/grading.py#L25-L35) 的 `SUITE_RAN` 防止把零执行当作通过；[修复与回归](https://github.com/SWE-bench/SWE-bench/blob/02e7a74ffd0b707aab73d203fe87bdc7c76afc8e/swebench/harness/grading.py#L237-L258) 区分 `FAIL_TO_PASS` 和 `PASS_TO_PASS`。 | 软件工程包分开报告目标行为和原有行为。先验证是否真的运行，再看结果；不把正则或某语言的测试协议写进内核。 |
| τ²-bench · [MIT](https://github.com/sierra-research/tau2-bench/blob/c93a1616fa14a7a9fb1a4ff61bb426ba116b4199/LICENSE) | [pass_hat_k](https://github.com/sierra-research/tau2-bench/blob/c93a1616fa14a7a9fb1a4ff61bb426ba116b4199/src/tau2/metrics/agent_metrics.py#L113-L126) 以题内成功次数和试验次数计算连续可靠性，样本不足直接拒绝。 | 重复不是重试。单次自主成功率仍为主指标；可另报同题多次均成功的可靠性，不能拿最好的一次替代。 |
| lm-evaluation-harness · [MIT](https://github.com/EleutherAI/lm-evaluation-harness/blob/3f99f338284b4797f9d46768fc399065da887815/LICENSE.md) | [实验配置](https://github.com/EleutherAI/lm-evaluation-harness/blob/3f99f338284b4797f9d46768fc399065da887815/docs/task_guide.md#L1-L8) 强调配置与代码版本；[重复和过滤](https://github.com/EleutherAI/lm-evaluation-harness/blob/3f99f338284b4797f9d46768fc399065da887815/docs/task_guide.md#L53-L60) 把 `repeats` 和 `filter_list` 分开。 | 题库、套件选择、采样和离线分析分层。可以重算旧数据，但新的评分规则要有新身份，不能覆写原裁决。 |
| AgentBeats 教程 · 许可未核实 | [角色边界](https://github.com/RDI-Foundation/agentbeats-tutorial/blob/dd28d9d52b038aea56dfb427d970cc26f8d97768/README.md#L79-L88) 区分组织评测者和一或多个参与者；[官方教程](https://docs.agentbeats.dev/tutorial/) 给出交互流程。 | 用于检验非编程、多参与者场景。借鉴角色划分，不把 A2A 或远程服务设为接入前提。只做概念对照，不复用代码。 |

Harbor 的两项边界特别重要：

- [独立验收环境](https://github.com/harbor-framework/harbor/blob/5e117052dfa4a6262c93fc5d5655473b0ce38969/docs-mintlify/tasks/separate-verifier.mdx#L113-L125) 会传递发布目录和显式声明的产物。隔离环境本身不能证明传递内容完整，更不能证明所有测试执行。领域包仍须核对候选摘要、实际运行用例和约束观测。
- [ATIF](https://github.com/harbor-framework/harbor/blob/5e117052dfa4a6262c93fc5d5655473b0ce38969/docs-mintlify/agents/atif.mdx#L20-L33) 依赖 `capabilities.atif`。可将 ATIF 作为轨迹交换格式之一，不把它当成所有 Agent 必有的能力，也不用轨迹自报替代独立验收或账本。公开导出默认不带原始提示、敏感轨迹、隐藏验收与凭据。

**复用边界：** 上述四个 MIT 和一个 Apache-2.0 结论只描述所链接提交的根许可证。AgentBeats 教程在所查提交的[根目录](https://github.com/RDI-Foundation/agentbeats-tutorial/tree/dd28d9d52b038aea56dfb427d970cc26f8d97768)未见 LICENSE，[pyproject.toml](https://github.com/RDI-Foundation/agentbeats-tutorial/blob/dd28d9d52b038aea56dfb427d970cc26f8d97768/pyproject.toml) 也未提供可确认的许可。不能由此推断整个平台的许可。此次不移植外部代码、不导入样本、不替本项目选许可证。若将来引入实现或分发题库，逐项登记源文件、提交、许可、声明与修改；代码、数据、镜像和模型分别核对。

## 2. 为什么先解决可比性和证据

### 2.1 两轮真实记录给出的反例

只读核对两轮各 24 个唯一试次。以下是历史裁决的算术复核，**不是重新跑题或独立认证**。本地一手记录未随文档分发，不含主机路径或原始题面。实验摘要前缀为 `ccbc128b067d` 与 `d82fe285b44e`。

| 历史记录 | 原生 Pi | 自然 DFS | 强制 DFS |
|---|---:|---:|---:|
| v1 自主成功 | 7/8 | 7/8 | 5/8 |
| v2 自主成功 | 6/8 | 7/8 | 7/8 |
| v2 总标准化费用（USD） | 0.1418 | 0.1466 | 0.1778 |
| v2 Agent 累计用时（分钟） | 29.9 | 31.2 | 38.0 |

复核口径：每轮按 `trial_key` 唯一关联 trials.json 与 verdicts.jsonl，另核对 experiment_digest、task_digest；按组统计 SUCCESS，费用求和除以 10⁹，时长求和除以 60000。这里不是服务账单或整批墙钟时间。

- **题名相同，判卷已变。** 两轮顶层 verifier 摘要相同，`own-cross-1` 的 hidden_verifier_hash 从 `458af372` 变为 `b9f1734a`，任务摘要从 `6da812ff` 变为 `8ae32e98`。按任务摘要和组别匹配，只有 **21/24** 个组合相同，并非 24 对同条件试验。当前共享题包的题面 UTF-8 SHA-256 对两轮均匹配 8/8，隐藏脚本对 v1 匹配 7/8、对 v2 匹配 8/8；这不能还原 v1 执行当时的文件内容。
- **版本号相同，实验资产已变。** 两轮 CLI 版本均为 4.3.0，cli_digest 与 hooks_digest 却都变化。前述 21 对只通过任务层初筛，不能声称 CLI、隔离、Skill 各自导致了多少提升。自然组没有观测到 Skill 执行，也不等于只给该组增加了一个门禁。
- **证据列存在，不代表独立观测。** 两轮 evidence.jsonl 共 48 行，逐行 executed_cases 均与 required_cases 一致，constraints_satisfied 均为真。下面的代码解释了为什么这些字段不足以证实逐例执行。保留旧分数并标注证据能力，不追溯改判；若更换验收器，需要按新版本对所有受影响组统一复验。

### 2.2 基线代码审计

以下定位均针对 `f78a975`。优先级表示下一步技术风险，不是现有实验出错次数。

| 优先级 | 可复查的事实 | 必须通过的反例 |
|---|---|---|
| P0 | [生成验收脚本](../../internal/experiment/live_trial_tasks.go#L585-L606) 运行两条命令，但从配置抄入 executed_cases，固定写入 constraints_satisfied=true；[消费端](../../internal/experiment/live_backend.go#L495-L504) 用列表长度计数。[裁决层](../../internal/verdict/verdict.go#L265-L283) 已有空跑检查，无法补回缺失的观测。 | 命令退出 0 但零用例、指定用例跳过、约束探针缺失，均不能获得严格 SUCCESS；明确失败和证据不足分开报。 |
| P0 | [任务摘要](../../internal/manifest/manifest.go#L190-L201) 包含任务声明；[题包读取](../../internal/experiment/live_trial_tasks.go#L18-L40) 检查形状和路径，[脚本装配](../../internal/experiment/live_trial_tasks.go#L171-L176) 读取真实脚本。该路径未见将实物摘要与声明逐项比对。 | 同 task_id 替换题面、基线树、隐藏脚本或测试命令时，在交题前拒绝；以实际执行快照为准，不能只对清单做哈希。 |
| P0 | [产物目录](../../internal/experiment/live_trial_tasks.go#L616-L638) 仅由题名、组别、尝试号决定，写入错误未上报；[每试次尝试号](../../internal/experiment/orchestrator.go#L261-L282) 从 1 开始。 | 同题同组重复两次、首轮再重试一次，应有三个不同尝试目录、两个逻辑终态。写失败要保留根因，必需证据缺失不能发布成功。 |
| P1 | [恢复](../../internal/experiment/orchestrator.go#L261-L268) 根据 verdict 跳过；[裁决与候选](../../internal/experiment/orchestrator.go#L389-L404) 分两次追加。 | 在两次写入间崩溃后，不能将不完整交付物计作完整归档，也不能自动重发已付费请求。 |
| P1 | [清单](../../internal/manifest/manifest.go#L51-L66) 把 Pi、Harbor 放入模型，[任务](../../internal/manifest/manifest.go#L116-L132) 带 C 组入口，[报告](../../internal/report/report.go#L341-L357) 固定三种配对。 | 同一题换入口不改变题本身；只有一组时不造对照，四组时只比较预先声明的配对。 |

## 3. 架构选择与自研范围

| 路线 | 近期代价 | 长期风险 | 决断 |
|---|---|---|---|
| Harbor Job 直接作为实验模型 | 小 | 执行器配置决定实验身份，接入自研 Harness 时难区分「换后端」与「换被测系统」 | 仅用作后端，不作领域模型 |
| 自研通用内核 + 领域包 + 后端适配器 | 中，需迁移已存在的 DFS 契约 | 过度抽象、和后端重复调度 | **采用**。用实际兼容案例约束接口，单一调度权 |
| 从沙箱到调度全部重写 | 大 | 隔离、回收与计量均要重新证明 | 保留替换权；当后端无法满足硬约束时用失败用例驱动替换 |

### 六个契约的归属（建议稿，不是已发布 API）

| 契约 | 内核持有 | 适配器或领域包持有 |
|---|---|---|
| 被测系统 Subject | 不可变身份、参与者及角色、能力声明、配置摘要 | Pi 启动、自研 Harness、工具、模型绑定、DFS 配置或黑盒 Agent；不要求内部仅一个模型 |
| 任务 Task | 输入与评估规则的版本引用、所需能力、标签 | 软件工程包负责仓库快照、补丁、测试、隐藏验收；任务不含 C 组指令 |
| 实验 Experiment | 变量、控制项、套件快照、种子、配对、重复、预算、顺序 | DFS 对照实验只是一个预设。指定 Skill 属于被测配置与任务的绑定，不是通用题面 |
| 执行 Backend | 准入、授权范围、单次尝试、取消与回收契约 | Harbor 实现环境及生命周期；Agent 适配器提供启动和交付协议。明确哪些组合受支持，不能静默换后端 |
| 证据 Evidence | 产生者、关联身份、摘要、时间、可见性、可信来源、原件引用 | 外部计量、观察器、独立验证器分别出证；被测方可提交候选，不能签发自己的验收结论 |
| 指标 Metric | 适用性、单位、分母、缺失理由、聚合与规则版本 | 工程成功、测试回归、Skill 行为是各自的指标；非工程任务可返回状态变化和连续分值 |

**层次检查：** 一个模拟订单处理任务只提供初始状态、许可动作和目标状态，最终由独立观察者核对结果。若它仍必须提供 Git SHA、测试命令、Pi 版本、DFS 或虚构 Token，说明内核不通用。这只是离线契约测试，不是第二个正式领域或真实效果样本。

**黑盒边界：** 无内部调用轨迹的 Harness 仍可参与交付质量比较，但工具次数显示「不可观测」。若实验强制要求模型锁定或费用上限且无法独立核验，拒绝该配置准入；不得把缺失计量写成零。直接评测 CLI 时，把 CLI 作为被测程序；研究 CLI 对 Agent 的作用时，固定 Agent，仅改变可用工具。两种问题不能共用一个效果结论。

### 实验身份与恢复

- 实验定义摘要覆盖规范化配置、任务与验收快照、版本、价格、允许变化的因素和随机化方案。相同定义可多次启动，须另有运行 ID；恢复使用原运行 ID，不能误把一次新实验当作续跑。
- 逻辑试次由运行、任务版本、被测配置、重复序号确定；退出重试另加 attempt。归档按运行、试次、尝试分区，禁止覆盖。进度计算唯一终态而非事件次数；一条确定性结果不能靠重试变好。
- 交题前冻结并核对实物，候选与独立验收通过摘要关联。主张与观测分开存储，已知违反约束、缺失证明和不适用是三种不同状态。更新评分策略生成新视图，原始记录不变。
- 仅预先声明的临时设施故障允许有限重试；配置错误、数据漂移、行为失败不重试。请求是否已计费不明时先对账，不能自动再发。取消后用独立的限时上下文收尾，记录未回收资源和未结算请求。恢复时核对证据完整性和已有终态。
- 单一规则来源：内核负责逻辑重试、预算与统计口径；后端只执行一次尝试，并显式报告底层重试及费用。领域包负责证明用例执行；展示层不得另写成功条件。

### 需要实验验证的差异化能力

1. **按问题判断可比性。** 运行前声明允许变化的因素，运行后对照观测。比较整个系统可以同时换模型和 Harness；比较 Skill 必须固定二者。题面或评分规则变化，不能进入同一严格配对。逐项输出同条件、仅描述、拒绝比较及理由。可比性不是自动证明因果性。
2. **分开报告交付、工作流与证据。** 可以同时出现「候选通过」「门禁阻塞」「未自主交付」；当某个必需观测缺失，能力结论不可用。报告给出合格率、证据覆盖率、缺失原因和每题成本，不让缺失数据美化结果。
3. **快测和正式评测共用裁判。** 快测选择固定诊断子集或指定被测系统，预估用时和费用，不弱化验收。正式套件冻结来源、类型、难度和留出集；保留 ADR-0001 的八题作为历史套件，不把 8 写成内核限制。可选并发须报告资源池与争用条件。
4. **稳定性与效率都按题核算。** 先题内汇总再做题间配对，分任务类型展示有效题数、胜负平、时长、标准化费用和每次成功费用。失败和重试消耗纳入总成本；零成功不算比值。区分 Agent 时长、准备、验证、排队和墙钟时间。例：同题 3 次中成功 2 次，单次成功率 2/3，任选两次均成功为 1/3，不能用「至少一次成功」替代。跨轮改变价表时分列原始账单和同价表重算值。
5. **可复核而非承诺确定性复现。** 同一冻结输入应能重建试次顺序、核验摘要、重算已有裁决和指标；不承诺重跑模型会生成相同补丁。公开示例应使用获准可分发的题与脱敏证据，不发布私有先导题包。

以上是拟验证的产品特性，不声称是行业首创。

## 4. 迁移与验收顺序

| 顺序 | 复用与变化 | 完成的证据 |
|---|---|---|
| 先修可信性 | 留用 [预算去重与结算](../../internal/budget/budget.go#L79-L101)、裁决反例、独立验收；分开处理 P0 缺口 | 不调用模型，分别复现空跑、脚本漂移、重复覆盖；修复前失败，修复后确实执行指定反例 |
| 再读历史 | 新建只读导入和对照视图，不用会写回的 [GenerateExperimentDir](../../internal/report/report.go#L575-L631) 操作原目录 | 两轮 48 个原终态与费用一致；识别 1 题规则变化、3 个组别配对排除；无原件的证据标未知，源文件摘要不变 |
| 抽出内核 | 把三组移到 DFS 预设，拆开模型、Agent、后端、任务和策略。现有 [TrialBackend](../../internal/experiment/orchestrator.go#L56-L70) 可作迁移接缝 | 同一编译器支持单组快测、四个被测系统、同题多次、非 Git 离线样例；增加非 Pi 被测对象不改核心裁决 |
| 接入真实后端 | 保留 Harbor，先用本地无费用受控程序核对交付边界，再接自研 Harness | 同题不同程序产物走同一验收路径；错配、取消、崩溃恢复和费用缺失不误判。容器和真实计费另行授权 |
| 扩展产品 | 版本化题库、留出集、模型矩阵、快测、分类报告、行为指标与有界并发 | 用已授权真实任务验证；以干扰、恢复和吞吐实测决定数据库与第二后端，不能用合成样例充当效果证据 |

**数据层建议，尚未定案：** 证据原件按内容摘要归档，JSONL 用作交换格式。对比「只追加事件 + 可重建索引」与「SQLite 事务管理尝试及终态 + 外部原件」。优先验证后者，但只有在终态与证据引用一致、并发认领唯一、崩溃后无重复计费、导出可离线复核时才采用。单独的数据库事务不保证外部文件已落盘。禁止设计两个可独立修改的真相源。

**未验证边界：** 未接入第二个真实 Agent 或非编程领域；未测并发公平性、后端替代成本或数据库吞吐；本研究未重新执行任何历史试次。多 Agent 仅保留角色和关联身份，不扩建调度平台。实施契约、依赖、外发与付费权限都不由本研究授予。
