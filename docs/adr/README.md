# 架构决策记录

| 编号 | 日期 | 状态 | 决策 |
|---|---|---|---|
| [ADR-0001](0001-agent-workflow-evaluation.md) | 2026-12-16 | 已采纳 | 用 Go 控制 Pi 三组对照实验，复用 Harbor 执行，独立验收交付结果 |
| [ADR-0002](0002-agent-evaluation-core.md) | 2026-12-17 | 已采纳 | 自研通用 Agent 评测内核，软件工程为首个领域包，Harbor 为首个执行后端；[技术路线研究](../research/2026-12-17-agent-evaluation-core.md) |
| [ADR-0003](0003-evaluation-contracts.md) | 2026-12-17 | 已采纳 | 分离任务、验收与被测系统；进程接入协议 v1；SQLite 单机事务调度；[研究与验收](../research/2026-12-17-evaluation-contracts.md) · [探针](../research/2026-12-17-sqlite-probe.md) |
| [ADR-0004](0004-layered-ports-and-pluggable-extensions.md) | 2026-12-19 | 已替代 | 严格四层单向端口架构、目录式可插拔插件（SubjectPlugin / TaskPack）与机械防腐门禁（已被 [ADR-0005](0005-three-layer-funnel-and-ergonomic-eval.md) 替代） |
| [ADR-0005](0005-three-layer-funnel-and-ergonomic-eval.md) | 2026-12-19 | 已采纳 | 严格三层单向漏斗架构（`infra` ← `engine` ← `app`）、直连 Docker 2 跳沙箱、独立可剥离 Magpie 计费底座与极简 YAML 产品体验 |
| [ADR-0006](0006-historical-bugfix-stop-ablation.md) | 2026-12-20 | 已采纳 | v3 真实历史缺陷、非引导式题面、固定单一模型；四组配对，D−B 单独测量 Stop Hook 增量 |
| [ADR-0007](0007-benchmark-asset-integrity.md) | 2026-12-20 | 已采纳 | 冻结基准独立校验路径与内容，保留历史源码，区分资产完整性和行为验收 |

「已采纳」表示设计方向已确定，不表示已实现、已通过验证或已得出实验结论。
