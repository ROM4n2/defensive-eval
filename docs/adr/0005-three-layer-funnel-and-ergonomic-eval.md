---
title: "ADR-0005: 严格三层单向漏斗架构、直连 Docker 沙箱与极简评测体验"
date: 2026-12-19
status: accepted
decision-makers: dfs-eval 项目负责人
---

# ADR-0005：严格三层单向漏斗架构、直连 Docker 沙箱与极简评测体验

本决策正式替代 [ADR-0004](0004-layered-ports-and-pluggable-extensions.md)，并修订 [ADR-0001](0001-agent-workflow-evaluation.md) §4.1、[ADR-0002](0002-agent-evaluation-core.md) 与 [ADR-0003](0003-evaluation-contracts.md) 中关于「复用 Harbor CLI 与 `eval-process/1` 跨进程桥接」的执行形态条款；同时**完整保留**历史 ADR 确立的科学评测不变量（公平对照、对抗级隔离、独立验收证据、精确整数记账与可复现归档）。

本记录锁定目标三层架构、独立底座边界、产品体验契约与机械防腐门禁；具体实现按 `.dfs/plans/2026-12-19-adr0005-three-layer-funnel.md` 分里程碑落地。

---

## 1. 背景与问题

在按 [ADR-0004](0004-layered-ports-and-pluggable-extensions.md) 完成一轮插件化尝试后，实测审查暴露了四个无法靠局部打补丁解决的根源性结构缺陷：

1. **假分层、真巨石**：仓库拆分了 11 个 `internal/*` 包并名义上划了 4 层，但实际上 `internal/harbor` 同时导入 **8 个内部包**（横跨 `coordinator`/`core`/`domain`/`evalproc`/`gateway`/`store`/`subject`/`taskpack`），根目录 `main.go`（655 行）又重复导入全部 11 个包。
2. **冗长脆弱的 7 跳执行链路**：一次试次要穿越 `Go CLI → Harbor CLI → 嵌入 agent.py → Go 渲染的 Python 包装脚本 → Agent CLI → 本地代理 → Magpie`，依赖宿主机与容器两端的 Harbor + Python 运行时，排障与跨平台维护成本极高。
3. **把内部合规协议裸露给人类用户**：跑一次实验需手写/对齐 4–5 份 JSON（`plan.json`、`price_table.json`、`run-config.json`、`admission.json`、`subject.json`），使用反人类的 `nanoUSD` 整数字符串，必须手动分两步执行 `preflight → admission.json → run`，且跑完后缺少直接面向人的对比表与失败钻取命令。
4. **底层“水电煤”既未封全、又半绑定 Magpie**：`gateway` 仅覆盖 2/4 种通用 LLM 线协议（缺 OpenAI Responses API 与 Google GenAI），且强迫用户手工维护 `price_table.json`；同时硬预算上限过度依赖外部 Magpie，脱离 Magpie 后无法独立闭环运行。

---

## 2. 决策依据

- **严格三层单向漏斗（借鉴 Pi `pi-mono`）**：下层绝对不知道上层的存在，同层底座模块之间零互相依赖，每一层只向上暴露极简接口。
- **评测对象正交四分（借鉴 UK AISI `Inspect AI`）**：`Task`、`Agent (+ Overlay)`、`Scorer`、`Sandbox` 正交解耦；生成与评分彻底分离，支持离线低成本重评（`rescore`）。
- **面向人的极简体验（借鉴 `Promptfoo` + `Pi`）**：单份 20 行人类可读 `eval.yaml`（`$0.50`、`5m`）、内置常用 Agent（`//go:embed`）、一条命令 `dfs-eval run` 静默完成自检并直接输出对比矩阵与失败原因。
- **对抗级代码安全红线（借鉴 `SWE-bench` / `OpenHands`，核心特色）**：假定被测 Agent 会主动修改测试或探测历史；Agent 容器跑完即毁，仅提取干净 `candidate.patch`，在全新无网无特权 Verifier 容器中重放验收。
- **底座彻底自包含、Magpie 严格可选可剥离**：无 Magpie 的任何机器或 CI 上，凭标准环境变量 API Key（或任意自定义上游 URL）+ 内置价格目录 + 本地代理硬预算熔断即可完整运行；Magpie 仅作为 L1 中可随时移除的独立加速适配器存在。

---

## 3. 考虑的方案

| 方案 | 描述 | 优点 | 缺点 |
|---|---|---|---|
| **方案 1（选定）：严格三层漏斗 + 直连 Docker + 极简体验** | 废除 Harbor/`agent.py`/11 碎包，收敛为 `L1 infra` ← `L2 engine` ← `L3 app/cli`；L1 直连 Docker（2 跳）并一次封全 4 大 LLM 协议与本地硬预算熔断，Magpie 退化为可选适配器；L3 提供单文件 `eval.yaml` 与 6 条直觉命令 | 架构极其清爽、彻底消灭跨 8 包巨石；0 Python/Harbor 依赖；脱离 Magpie 亦可独立运行；体验从“填 5 份 JSON”降至“20 行 YAML + 1 条命令” | 破坏预发布阶段的旧 JSON Schema（`eval/1`、`matrix/1`、`run-config/1`、`admission/1`）；需在 L1 自维护精简 Docker 沙箱封装；新增 1 个 YAML 解析依赖 |
| **方案 2（否决）：保留 11 包与 Harbor，仅在最外层包 YAML 门面 CLI** | 不动现有 `internal/*` 与 Harbor 桥，仅新增用户友好外壳和自动价格查询 | 短期代码改动小 | 跨 8 包巨石 `harbor` 与 7 跳执行链路继续留存，后续加能力只会越叠越乱 |
| **方案 3（否决）：彻底强绑定 Magpie，移除本地计费代理** | 把所有协议转换、定价与限额全部托管给 Magpie，本地不做代理和记账 | L1 代码量最少 | 脱离 Magpie（如独立 CI/VPS 或未来替换网关）即不可用，丧失独立内核掌控权 |

---

## 4. 决策（D1–D5）

采纳 **方案 1**。全仓库重构并锁定如下五项契约：

### D1 · 严格三层单向包矩阵（铁律）

全仓库收敛为 **3 层、5 个核心包 + 极薄 `main`**，严格单向依赖，**L1 同层包之间亦禁止互相导入**：

| 层级 | 包路径 | 唯一允许的内部依赖 | 职责边界 |
|---|---|---|---|
| **L1 基础底座层** | `internal/infra/meter` | **零内部依赖** | 一次性封死 4 大通用 LLM 线协议（OpenAI Chat `/v1/chat/completions`、OpenAI Responses `/v1/responses`、Anthropic Messages `/v1/messages`、Google GenAI `/v1beta/models/*:generateContent`）；`big.Int` 精确计费与严格 SSE 解析；每试次临时令牌鉴权与**本地硬预算熔断**；分层价格源（用户覆盖 → 可选 Magpie → `//go:embed` 内置目录）；可选独立适配器 `magpie.go` |
| **L1 基础底座层** | `internal/infra/sandbox` | **零内部依赖** | 直接封装 Docker CLI 原语（彻底移除 Harbor 与 `agent.py`）：镜像摘要校验、只读/读写目录挂载、仅通本地代理的隔离网络与 `--network=none` 纯离线模式、超时强杀、无 `.git`/缓存污染的干净 `candidate.patch` 提取、独立取消上下文容器清理 |
| **L1 基础底座层** | `internal/infra/store` | **零内部依赖** | 纯 SQLite WAL 账本 + 内容寻址 Blob 归档 + 跨平台文件锁（迁移精简自现有 `internal/store`）：存取 Run、冻结摘要、Trial 终态、逐请求计费明细、归档补丁/日志与离线重评（`rescore`）记录 |
| **L2 评测引擎层** | `internal/engine` | `internal/infra/meter`, `internal/infra/sandbox`, `internal/infra/store` | 正交四元核心模型：<br>1. `Task`（语言无关：冻结 `workspace/` + `prompt.md` + `verify` + 可选 `hidden/` 与 `gold.patch`）<br>2. `Agent + Overlay + EnvAudit`（声明式启动与通用配置模板、可哈希冻结的 Skills/CLI 注入层、运行前容器洁净/加载核查）<br>3. `Scorer`（全新无网 Verifier 容器打 patch 跑 `verify`，与 Agent 执行彻底解耦，支持离线 `Rescore` 与 `VerifyTask`）<br>4. `Runner`（矩阵展开、静默自检准入、有界并发、永久/可重试错误分流、单次与全局硬预算保护、实时 `Event` 流与配对对比汇总） |
| **L3 产品体验层** | `internal/app` | `internal/engine` + L1 装配 | `eval.yaml` 人类可读配置解析（`$0.50`、`5m`）、`//go:embed` 内置开箱即用 Agent（`pi`/`claude-code`/`codex`/`opencode`）、6 条 CLI 命令实现、终端实时进度与对比表渲染、`--json` 机器输出 |
| **入口** | `.` (`main.go`) | 仅 `internal/app` | 极薄入口（`< 50` 行），不含任何业务逻辑 |

### D2 · 独立内核与可剥离 Magpie 边界

- `internal/infra/meter` 定义两个极小接口：`PriceSource` 与 `UpstreamProvider`：
  - **默认独立路径（无 Magpie）**：直接读取标准上游配置（如环境变量 API Key + 默认/自定义 `base_url`），使用内嵌默认价格表（可被 `eval.yaml` 覆盖），由本地 `MeteringProxy` 在请求前与流式结算时执行**本地硬预算熔断**。
  - **可选 Magpie 加速路径**：严格隔离在单一文件 `internal/infra/meter/magpie.go`。当配置 `upstream: magpie` 或自动检测到本机 Magpie 运行时，自动复用其模型定价与带 `--cost` 上限的短期临时 Key。
- **可剥离性断言**：除 `internal/infra/meter/magpie.go`（及 L3 装配开关）外，仓库任何其他文件**严禁出现 `magpie` 依赖或命令调用**；删除该文件后整个评测引擎仍可 100% 独立编译运行。

### D3 · 极简产品体验契约（L3）

- **单一配置入口 `eval.yaml`**（引入单个轻量依赖 `gopkg.in/yaml.v3`）：支持人类金额（`$0.50`）、时长（`5m`）、任务目录列表、变体列表（`agent` + 可选 `overlay` + 可选 `prompt_prefix`）与可选上游配置。所有内部机器概念（`nanoUSD`、SHA-256 冻结摘要、`admission` 自检、SQLite 事务锁）均下沉到 L2 自动静默执行，不再要求用户手工拼接多份 JSON。
- **6 条面向人的标准命令**：
  1. `dfs-eval init`：一键生成可运行的最小 `eval.yaml` 与示例任务目录。
  2. `dfs-eval run [eval.yaml]`：自动静默自检 + 实时终端进度 + 跑完直接打印按任务/变体汇总的对比表（支持 `--resume <run-id>` 与 `--json`）。
  3. `dfs-eval compare <run-a> [run-b]`：按任务配对对比胜率、耗时、费用与失败归因分布。
  4. `dfs-eval inspect <run-id>[/<task>/<variant>]`：查看单次试次的候选补丁 Diff、验收输出、环境核查证据与逐请求费用明细。
  5. `dfs-eval rescore <run-id>`：基于已归档 `candidate.patch` 在干净 Verifier 容器中离线重评（0 美元模型开销）。
  6. `dfs-eval verify-task <task-dir>`：自动证明任务包有效——基线必败且 `gold.patch` 必过。

### D4 · 四类已知缺陷防线（持续强制）

1. **错误分类宽度**：配置错误、路径穿越/符号链接、缺失价格、镜像摘要漂移、环境污染（`EnvAudit` 不符）与预算超限均属**永久错误（Fail-Closed）**，严禁归入可重试基础设施故障，且必须落盘根因细节。
2. **取消上下文收尾**：试次超时或取消后，Docker `rm -f`、`MeteringProxy.Close()`、临时 Key `Revoke` 与 SQLite 终态写入一律使用带独立超时上限的 `context.Background()`，禁止复用已取消父 `ctx`。
3. **绝对进度语义**：进度、费用汇总与 `compare` 指标始终直接从 SQLite 去重后的终态行派生，确保崩溃 `--resume` 与已完结重入幂等一致。
4. **单一事实源（SSOT）**：任务基线与隐藏资产切分仅在 `Task` 冻结阶段执行一次；内置 Agent 模板与默认价格表仅存一份 `//go:embed` 资产；三层导入矩阵由 `arch_test.go` 唯一裁决。

### D5 · 机械防腐门禁（Compliance Guardrail）

根目录 `arch_test.go` 随 `go test ./...` 与 GitHub Actions（`ubuntu-latest` + `windows-latest`）自动运行并强制断言：
- **三层导入白名单**：严格校验 D1 矩阵；L1 三包零任何内部包导入（含零同层互引）；`engine` 仅允许导入 L1 三包；`main` 仅允许导入 `internal/app`。
- **遗留巨石禁令**：禁止仓库中再次出现 `harbor`、`evalproc`、`coordinator`、`readiness`、`agent.py` 及已废除的旧 MVP 包名。
- **Magpie 隔离守护**：静态扫描确认 `magpie` 仅允许出现在 `internal/infra/meter/magpie.go`（与对应测试）及 L3 装配开关中。
- **零侵入扩展契约测试**：验证新增一个仅靠目录声明的外部 Agent 与一个非 Python 任务包（如 Go/Shell），**无需改动 L1/L2 任何一行 Go 代码**即可完整跑通。

---

## 5. 后果与权衡

- **正面收益**：
  - 内部包从 11 个纠缠包 + 跨 8 包巨石收敛为严格 3 层 5 包，执行链路从 7 跳缩减为 2 跳（直连 Docker，零 Harbor / Python 运行时依赖）。
  - 接新 Agent（Codex / OpenCode / Gemini 等）与接新语言任务彻底零 Go 核心修改；原生支持 A/B/C 工作流 Overlay 对照与离线 `rescore`。
  - 脱离 Magpie 即可全功能独立运行（内置价格表 + 本地硬预算熔断 + 标准 API Key），本机有 Magpie 时又可自动免配加速。
  - 使用体验从“5 份 JSON + 两段命令 + 人工看库”升级为“20 行 `eval.yaml` + 1 条命令出对比表”。
- **负面代价与缓解**：
  - **破坏预发布 CLI 与 JSON 协议兼容**：旧 `eval/1`、`matrix/1`、`run-config/1`、`admission/1` 与 Harbor 桥随本 ADR 一次性清理；项目尚无正式外部发布，且已验证的高价值底层实现（严格 SSE 解析、`big.Int` 计费、SQLite WAL/Blob）全部平滑迁移至 L1。
  - **自维护 Docker 沙箱原语**：原本由 Harbor 包装的容器启停与挂载逻辑移入 `internal/infra/sandbox`；通过保持其极小范围（仅封装容器执行、网络隔离与 patch 提取，拒绝掺入业务）+ 可注入 `CommandRunner` 单元测试 + 实机 Docker 烟测缓解。
  - **新增 1 个直接依赖 `gopkg.in/yaml.v3`**：成熟零传递依赖纯 Go 库，仅在 L3 配置解析使用，且在里程碑计划中显式走依赖审批门禁。
  - **内置价格目录随时间过期**：通过分层查价（`eval.yaml` 覆盖 → 可选 Magpie 实时价 → 内置目录）并在缺失价格时 Fail-Closed 缓解，绝不静默按 0 元计费。
- **合规护栏**：`arch_test.go` 在本地 `dfs-cli run` 与 GitHub Actions Linux/Windows CI 中强制执行；任何违反 D1/D2/D5 约束的改动均直接阻断合并，禁止通过跳过或放宽白名单绕过门禁。
