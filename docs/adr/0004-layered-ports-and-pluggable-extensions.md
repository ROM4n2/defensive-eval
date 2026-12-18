---
title: "ADR-0004: 严格四层端口架构、目录式可插拔扩展与机械防腐门禁"
date: 2026-12-19
status: superseded
decision-makers: dfs-eval 项目负责人
---

# ADR-0004：严格四层端口架构、目录式可插拔扩展与机械防腐门禁

> **状态说明**：本决策已被 [ADR-0005](0005-three-layer-funnel-and-ergonomic-eval.md) 正式替代（原因：四层 11 包仍保留跨 8 包的 `internal/harbor` 巨石与 7 跳 Harbor/Python 链路，且把多份内部 JSON 协议直接暴露给用户）。保留本文作为架构演进记录。

承接 [ADR-0002](0002-agent-evaluation-core.md) 与 [ADR-0003](0003-evaluation-contracts.md)。本决策正式锁定评测系统的模块分层矩阵、四类标准可插拔端口、声明式装配入口以及仓库级机械防腐门禁；本记录不表示目标重构已完成，后续落地必须经 `dfs-plan` 锁定契约后分里程碑实施。

> **对历史条款的正式修订**：本 ADR 同步确认于 `a110a0d` 生效的架构清理——由于项目仍处预发布阶段，正式废止 [ADR-0002](0002-agent-evaluation-core.md) §4 与 [ADR-0003](0003-evaluation-contracts.md) §5 中关于「保留旧 MVP 48 条记录只读导入与旧 CLI 兼容路径」的要求，全仓库仅维护单一 vNext 内核。

## 1. 背景与问题

在 `a110a0d` 清除旧 MVP 并初步建立 L1–L4 分层后，紧接着的 M14 实机适配提交（`bb19c43`）立即暴露了「持续往核心结构体硬塞特判」的结构性回潮：

1. **假泛型 Subject 迅速破功**：为了兼容 Pi 1.10.0，`internal/subject/spec.go` 与 `render.go` 直接新增了 `ModelsConfigFormat: "pi-models-json"` 枚举与 Pi 专属 `models.json` 拼装逻辑；为了兼容 Claude Code root 容器，又在 `ClaudeCodePreset` 注入了 `IS_SANDBOX=1`。按此模式，每接入一个新 Harness（Codex、OpenCode、Aider、Gemini CLI），都必须修改 Go 核心结构与渲染器并重跑全库测试。
2. **执行后端持续吞噬领域与裁判职责**：`internal/harbor/stage.go` 新增了 `isHiddenTestPath` 与 `TaskBaselines`，`internal/harbor/verifier.go` 仍内嵌约 200 行 Python `pytest` 独立裁判脚本。Harbor 作为执行后端却强绑定 `engineering/1` 与 `pytest`，导致新增 Go/Rust 工程题、非代码领域题或替换第二个执行后端（如纯 Docker）时必须大拆 `harbor`。
3. **缺少声明式装配根（Composition Root）**：运行一次 8 试次对照仍需编写 25 KB 一次性 Go 驱动（`.dfs/research/m14-hitl/main.go`），并在联调中不断向 `harbor.Config` 追加回调字段（如 `OnChargeRecord`）。
4. **缺少机械防腐约束**：分层约定仅停留在私人计划文件中，没有正式 ADR 契约与自动化 CI 拦截测试，快速迭代时极易击穿边界。

## 2. 决策依据

- **零核心修改扩展**：新增外部 Harness、新增语言/测试框架或新增评测领域时，**不得修改 L1–L3 内核与任何 `ExecutionBackend` 的 Go 代码**。
- **单二进制与极简运维**：面向单机可控评测，不引入常驻插件守护进程、gRPC/WASM 运行时或复杂多仓库 SDK 维护负担。
- **自上而下严格单向依赖**：每一层仅依赖其下层公开接口与不可变数据结构，禁止逆向依赖与跨层渗透。
- **架构纪律机械化**：所有分层边界与防耦合禁令必须可被 `go test ./...` 与 CI 自动校验，而非依赖人工 Review 记忆。

## 3. 考虑的方案

| 维度 | 方案 | 优点 | 缺点 |
|---|---|---|---|
| 扩展形态 | **A. 目录约定 + 声明式插件包（选定）** | 单二进制零常驻依赖；新增 Harness 与 TaskPack 0 行 Go 代码修改；容器内外调试直观 | 需要严格的包目录 schema 校验、路径防穿越校验；极复杂交互式 CLI 仍需自带独立 `entrypoint` |
| 扩展形态 | B. 延续 Go 内核预设 + 枚举扩展 | 短期改一行 Go 最快 | 每接一个 Harness/测试框架都膨胀核心结构与渲染分支，开发周期与回归半径持续恶化 |
| 扩展形态 | C. 跨进程 RPC / gRPC / WASM 插件框架 | 进程级隔离与多语言插件 SDK 最彻底 | 引入序列化协议、插件生命周期、跨平台打包与调试复杂度，对单机评测明显过度设计 |
| 防腐治理 | **A. 正式 ADR-0004 + `arch_test.go` 机械门禁入 CI（选定）** | 零外部依赖；每次 `go test` 与 GitHub Actions 自动拦截逆流导入与特判泄漏 | 新增合法依赖或重构目录时需同步更新架构白名单 |
| 防腐治理 | B. 仅写书面 ADR，靠人工 Review 把关 | 零测试维护成本 | 已被 `bb19c43` 实证在高频迭代中极易被绕过 |

## 4. 决策

采纳 **扩展形态 A（目录约定 + 声明式插件包）** 与 **防腐治理 A（ADR-0004 + `arch_test.go` 机械门禁）**。

### D1 · 四层单向依赖矩阵（铁律）

仓库内所有 Go 包严格归入四层，**仅允许高层依赖低层或同层零环依赖，严禁逆流**：

| 层级 | 包集合 | 唯一允许的内部依赖 | 明确禁止 |
|---|---|---|---|
| **L1 协议与领域内核** | `internal/core`, `internal/evalproc`, `internal/domain`, `internal/report` | `core` 零内部依赖；其余仅可依赖 `core` | 禁止依赖存储、调度、网关、容器、任何具体 Harness 或具体测试框架执行脚本 |
| **L2 编排与账本** | `internal/store`, `internal/coordinator`, `internal/readiness` | L1（其中 `store` 仅依赖 `core`） | 禁止认识 `harbor`、`docker`、`magpie`、`pi`、`claude` 或任何具体插件 |
| **L3 横向基础设施** | `internal/gateway` | **零内部依赖**（仅标准库） | 禁止反向依赖 L1/L2/L4；只按 LLM 传输协议族抽象，禁止出现 Harness 名称 |
| **L4 可插拔叶子适配器与装配根** | `internal/plugin`（注册/加载）, `internal/harbor`（后端）, `main`（CLI 装配根） | L1 + L2 + L3 端口接口 | 叶子后端与插件加载器之间禁止互相硬编码特判；`harbor` 禁止包含领域裁判脚本或具体 Harness 逻辑 |

### D2 · 四类标准可插拔端口与声明式装配

1. **SubjectPlugin 端口（目录式声明插件 · 0 行 Go 接入新 Harness）**
   - 每个被测系统以自包含插件目录描述（如 `plugins/subjects/<name>/`），包含标准 `subject.json`：
     - 协议族声明（`openai` / `anthropic` / `none`）与网关环境变量映射；
     - 命令模板与参数槽位；
     - **通用模板化配置文件注入**（`config_files: [{path, env_dir_var, template}]`，例如通过纯数据模板生成 `models.json` 或 `config.toml`，彻底废除 Go 代码里的 `ModelsConfigFormat: "pi-models-json"` 等专属枚举）；
     - 或者直接声明自带的独立 `eval-process/1` 可执行入口 `entrypoint`（满足 `describe` + `run <in> <out>` 即可跳过通用包装器）。
   - 核心 Go 代码（通用渲染器与加载器）**严禁出现任何具体 Harness 名称的条件分支**。

2. **TaskPack / DomainPack 端口（目录式题包 · 剥离 Backend 里的领域逻辑）**
   - 每道题以内容寻址冻结的目录包交付（如 `packs/<task-id>/`）：
     - `task.json`（领域类型、题面输入、约束声明、评估规则 ID 与校验摘要）；
     - `workspace/`（仅含 Agent 可见的基线资产，打包阶段即物理排除隐藏测试，不再由 `harbor` 在运行时按文件名猜 `isHiddenTestPath`）；
     - `verifier/`（独立只读裁判资产与标准入口 `verifier/run`，向 `/logs/verifier/verifier_result.json` 输出符合 `domain.VerifierObservation` 契约的 JSON）。
   - **Backend 零领域感知**：`harbor` 及未来任何新执行后端（纯 Docker / Local）只负责把 `workspace/` 挂给 Agent、把 `verifier/` 与候选产物挂给独立 Verifier 容器并执行 `/verifier/run`，**彻底移除 `internal/harbor` 中的 `pytest` 脚本、`isHiddenTestPath` 与 `TaskBaselines`**。

3. **GatewayCodec 端口（Go 内置流式协议族注册表）**
   - 保留在 L3 `internal/gateway`，按传输协议族（`openai-chat` `/v1/chat/completions`、`anthropic-messages` `/v1/messages`、未来 `openai-responses` `/v1/responses`）注册 `ProtocolCodec`。
   - 观测指标（实际服务模型 `Model`、上游请求 ID、用量、nanoUSD 成本）作为一等结构随 `AttemptResult` / 账本记录透出，不再通过临时 `harbor.Config.OnChargeRecord` 回调旁路收集。

4. **ExecutionBackend 端口 & Composition Root（消灭 25 KB 临时 Go 驱动）**
   - `coordinator.Backend` 保持唯一执行端口；Harbor 是首个实现，但不再独占配置语义。
   - `dfs-eval run` 接受单一声明式运行清单（绑定 `plan`、`task_packs` 根目录、`subject_plugins` 根目录、`price_table` 与 `gateway` 地址），由 CLI 装配根统一组装依赖，**标准实验不得再通过手写 Go `main.go` 拼接内部 struct 来运行**。

### D3 · 四类已知缺陷防线（架构级强制不变量）

1. **错误分类宽度（Error-Classification Width）**：插件 manifest 校验失败、路径穿越、能力不匹配、缺失价格表/密钥、协议解析失败与隐藏测试缺失均属**永久配置/契约错误（Permanent, Fail-Closed）**，严禁归类为 `RetryableInfraErr`；错误消息必须携带插件名/路径/阶段根因并落盘，不得仅返回模糊状态码。
2. **取消上下文收尾（Cancelled-Context Teardown）**：试次被取消或超时后，所有终态收尾动作——Docker 容器强制回收、临时配置目录清理、`MeteringProxy.Close()` 刷新在途计费、Magpie 短期密钥 `Revoke`、SQLite 终态提交——必须使用独立带超时上限的 `context.Background()`，禁止复用已取消的父 `ctx`。
3. **绝对进度语义（Absolute Progress Semantics）**：运行进度、费用汇总与 `readiness` 统计必须始终直接派生自 SQLite 账本中去重后的绝对终态集合，确保中断 `resume` 与已完结 `no-op` 重入输出完全一致，严禁使用单次进程内存增量计数。
4. **单一规则零双实现（One Rule, Two Implementations）**：隐藏测试隔离在 TaskPack 构建/校验期做唯一切分（禁止 Backend 再维护第二套 `isHiddenTestPath` 正则）；L1–L4 依赖矩阵、插件 schema 校验与流式用量判定均维持单一事实源，防止双实现漂移。

### D4 · 机械防腐门禁（Compliance Guardrail）

仓库必须维护零外部依赖的架构守护测试 `arch_test.go`（随 `go test ./...` 与 GitHub Actions Linux/Windows CI 自动执行）：
- **层级导入矩阵校验**：解析全仓 Go package imports，强制断言 D1 表中的单向依赖约束（L1/L2/L3 零逆流导入、L3 `gateway` 零内部包导入）。
- **去特判静态守护**：断言 `internal/harbor` 不得包含测试框架执行器（如 `pytest` 观察插件）或具体 Harness 逻辑；断言通用 Subject 渲染器不包含具体 Harness 名称枚举分支（迁移完成后开启强拦截）。
- **契约一致性校验**：任意注册的目录式 `SubjectPlugin` 与 `TaskPack` 样例均需通过无网络零费用契约测试，证明「新增 1 个外部 Harness 或 1 个非 Python 题包无需改动核心 Go 代码」。

## 5. 后果与权衡

- **正面收益**：
  - 接入 Codex、OpenCode、Gemini CLI 或自研 Agent 缩减为新增一份 `subject.json`（及可选模板/entrypoint），开发与验证周期从数天降至分钟级，且不触碰 Go 内核；
  - 接入 Go/Rust/JS 或非代码评测任务只需交付标准 `TaskPack`，不再修改 Harbor 后端；
  - `arch_test.go` 在 CI 层面阻断耦合回潮，避免「重构一次、两天退化」。
- **负面代价与缓解**：
  - **外部插件包安全面扩大**：目录式 `SubjectPlugin` 与 `TaskPack` 引入路径穿越、符号链接逃逸与模板注入风险；通过强制 `fs.ValidPath`/`filepath.IsLocal`、禁止符号链接、内容 SHA-256 冻结及 `eval-process/1` 严格白名单校验缓解。
  - **声明式模板的表达上限**：少数需要复杂多步初始化或状态机交互的 CLI 无法靠纯 `config_files` 模板描述；通过允许插件直接提供自带 `entrypoint` 可执行文件作为逃生舱缓解，而不向核心 Go 结构妥协。
  - **一次性迁移成本**：需将现有 `internal/subject`（清理 `pi-models-json` 与 Go 内置 Preset 耦合）、`internal/harbor`（剥离 `pytest` 脚本与 `TaskBaselines`）及 `main.go`（补齐声明式装配根）按本 ADR 分里程碑重构。
- **合规护栏**：`arch_test.go` 在本地 `dfs-cli run` 与 GitHub Actions CI（`ubuntu-latest` + `windows-latest`）中强制运行；任何违反 D1/D2 边界的 PR 将直接 CI 失败，禁止通过删除或跳过 `arch_test.go` 绕过门禁。
