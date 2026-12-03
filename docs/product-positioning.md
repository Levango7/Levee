# LEVEE 产品定位
| 元信息项 | 内容 |
| --- | --- |
| 文档标题 | LEVEE 产品定位 |
| 文档类型 | 产品文档 |
| 版本 | v1.3（v1.1 在 2026-09-25 重写为系统；v1.2 加入数据库变更楔子；v1.3 在 2026-11-29 明确 AI 提案与学习层边界） |
| 适用范围 | README、所有面向用户的文档、UI 文案的统一参考 |
| 关联文档 | [`docs/ui-blueprint.md`](ui-blueprint.md)、[`docs/product-roadmap.md`](product-roadmap.md)、`docs/leveelang-spec.md` 第 0 章、[`ADR-009`](adr/ADR-009-ai-assisted-change-governance.md)、[`ADR-010`](adr/ADR-010-ai-change-cross-product-contract.md)、[`contracts/ai-change/v1`](../contracts/ai-change/v1/README.md) |
| 上游事件 | 2026-09-25 体量测量与产品结构检讨（见 `notes/levee-review-2026-09-17`，`2c97899`） |

---

## 1. 一句话定位

**LEVEE 是一套高危变更治理系统**：把一个「改一台主机/数据库/网络设备/中间件」从手工命令升级为
**计划 → 审批 → 分批执行 → 验证门禁 → 自动回滚 → 审计留痕** 的受治理闭环，默认无代理、CLI 优先。

**对外楔子（2026-11-10 市场扫描裁决）**：standalone 的「变更治理」品类没有采购词汇，需求在数据库
变更/SQL 审核平台标里（SQL审核、变更自动执行、分级审批、回滚、审计留痕）；LEVEE 对外的第一身份因此是
**数据库变更发布与治理核**——`levee sqlreview`（SQL 审核，20 条自撰规则）是读者最先摸到的那一面，
治理闭环是它身后的地基。

## 2. 它是什么 / 不是什么

| | |
| --- | --- |
| **是** | 面向生产变更的**治理控制平面**：状态机 + 版本绑定的审批 + 执行证据账本 + 补偿幂等性 + 不可变审计链 + 集群故障接管 |
| **是** | 数据库变更的**审核楔子**：`levee sqlreview` 把一批 SQL 按 20 条自撰治理规则打成 pass/warn/fail（嵌入 Apache-2.0 解析器，规则文案全部自撰） |
| **不是** | generic workflow / DAG 调度器。workflow 编排只是实现里的一个子系统（`internal/` 里与编排直接相关的包占多大比例，见 §3 实测） |
| **不是** | CMDB / 日志平台 / 告警引擎 / Agent 常驻纳管平台。这些归 OpsMesh；LEVEE 只在 OpsMesh 之上承担**高危变更**这一件事 |
| **不是** | ArgoCD / Flux 的替代。集群内声明式交付归它们；集群外命令式高危变更归 LEVEE |
| **不是** | 通用 AIOps / 自愈平台。AI 只做诊断、提案与候选学习，不是事实源、审批主体或执行主体 |

## 3. 为什么它是「系统」而不是「workflow 引擎」

| 能力 | 属于哪一层 | 为什么 workflow 引擎不拥有它 |
| --- | --- | --- |
| 身份/授权（auth / permission ABAC / credential 加密 / tenant） | 平台 | 审批门禁本身就是治理目标，必须先定义"谁能批" |
| 生命周期与持久化（state / backup / calendar / scheduler / cluster） | 系统 | 状态机跨节点迁移、WORM 审计链、故障接管 |
| 运维面（metrics / tracing / audit / notify / push / chatops） | 系统 | 高危变更的第一步是"让谁看见" |
| AI 提案与学习层（diagnosis / recommend / drift / conversation / feedback） | 产品 | 证据诊断→建议→草稿→门禁执行；结果先策展再学习，AI 不持有审批与执行权 |
| 引擎（dsl / plan / engine / wiring / executor / rollback / dispatch / batch） | 子系统 | 只是在治理链里扮演"执行"那一段 |

结论：**workflow 是 LEVEE 的内部实现，Change 才是它的公开主语**。
proto 侧已为这个语义提供了依据——
<!-- BEGIN GENERATED: proto-scale -->
63 个 gRPC RPC（`proto/levee.proto` 44 个 + `proto/levee_extra.proto` 19 个），其中 **25 个**挂在 `ChangeService` 上，共 **10 个**已注册服务。
<!-- END GENERATED: proto-scale -->
（原登记写「53 个 RPC（40 + 13）…22 个…九个已注册服务」，`AgentService` 与 `levee_extra.proto`
里的一批 RPC 是之后加的；本块由 [`internal/docgen`](../internal/docgen/docgen.go) 从已编译的
proto 描述符生成，计数不再手工回填。）

编排相关代码在 `internal/` 里占多大比例，是"它不是一台 workflow 引擎"这句话的量化依据；
该比例由实测生成，与 README 同源：
<!-- BEGIN GENERATED: code-scale -->
<!-- 本块由 internal/docgen 实测 internal/ 下的 Go 源码生成，请勿手工编辑。 -->
<!-- 口径：internal/ 下全部 .go 文件（含子包），排除 _test.go，物理行含空行。 -->
<!-- 刷新：go run ./internal/docgen -->
与编排直接相关的包（batch / cluster / dispatch / dsl / engine / executor / plan / wiring）共 **23418** 行非测试代码，
`internal/` 非测试代码合计 **131482** 行 —— 编排占 **17.8%**。
<!-- END GENERATED: code-scale -->

## 4. 角色与核心场景

| 角色 | 进入界面 | 核心场景 |
| --- | --- | --- |
| **变更发起人** | CLI、`/changes`、`/conversation` | 从模板/工作流发起变更，跟踪到归档 |
| **审批人** | `/approval`、ChatOps、移动深链 | 只看不编辑；决定批准或否决 |
| **值班运维** | `/monitor`、`/changes/:id` | 接管 partial rollback / rollback_incomplete 的补救 |
| **平台管理员** | `/targets`、`/system` | 目标机维护、权限、集群健康 |
| **审计/合规** | `/audit` | 证据链校验、报告导出、不可抵赖性出示 |
| **AI 用户** | `/conversation`（或 ChatOps） | 告警→证据→根因假设→变更提案→审批→执行；模型不直接决定审批与执行 |

## 5. 地盘边界

| 范围 | 归属 |
| --- | --- |
| 高危变更（影响生产、不可逆、要审批留痕） | LEVEE |
| 数据库变更的 SQL 审核与发布（审核 → 计划 → 审批 → 执行 → 审计） | LEVEE |
| 日常巡检/作业流/告警规则/CMDB/日志采集 | OpsMesh |
| K8s 集群内的声明式 manifest 交付 | ArgoCD / Flux |
| 集群外命令式动作（动作级、人工审批、显式回滚） | LEVEE |
| AI 模型、Prompt、输出文本 | 仅作建议材料；不得直接成为事实源、审批制品或执行指令 |
| 候选知识与反馈学习 | 先记录结果，经人工策展后发布；失败与回滚必须保留为负样本 |

## 6. AI 能力定位（2026-11-29 专项裁决）

AI 进入核心价值链，但不进入信任与执行权力的中心。标准路径为：

**证据 → 根因假设 → `ChangeProposal` → 编译/权限/插件策略校验 → plan hash → 审批 → 分批执行 → 验证/回滚 → Resolution → 人工策展学习。**

1. **核心 AI 能力**：证据整理、根因假设、相似事故与 runbook 检索、变更/回滚提案、复盘摘要、候选修复模式。
2. **内部基础设施**：Provider 路由、模型成本、检索与评估工具；不作为独立产品身份。
3. **禁止事项**：模型不得直接决定审批等级、目标范围、权限、批次、预算，不得直接执行任意 shell，不得把一次成功直接写成正式知识。
4. **自动化上限**：当前最高为 L2「审批后执行」。L3 仅限另行评估的预定义低危模板，不接受任意模型 shell，也不以 `autoExecute` 作为审批证明。
5. **失败语义**：模型不可用或证据不足时停留在建议状态，不创建 Change；既有审批、执行、回滚和审计不依赖模型可用性。
6. **产品入口**：Change/告警详情是主界面，Conversation/ChatOps 是协作入口；展示必须区分机器事实、模型推断与模型自报置信度。

完整契约、当前实现差距与验收指标见 [`ADR-009`](adr/ADR-009-ai-assisted-change-governance.md)。该 ADR 是目标决策，不把 `ChangeProposal`、`Resolution` 和候选策展流程描述为已经完成的代码。

## 7. 本文档与 UI/代码的关系

- **UI 蓝图**见 [`ui-blueprint.md`](ui-blueprint.md)——导航、视图线框、关键交互。
- **路线图**见 [`product-roadmap.md`](product-roadmap.md)——代码层/可视化层/交互层的下一步清单与依赖。
- **术语**见 `leveelang-spec.md` 第 0 章（权威），并由 `internal/runstatus` + `internal/docgen` 在 CI 中钉住。
- **状态词表**归 `internal/runstatus`；UI 与 REST 过滤一律以它为准。
