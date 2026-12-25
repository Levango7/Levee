# LEVEE 产品定位
| 元信息项 | 内容 |
| --- | --- |
| 文档标题 | LEVEE 产品定位 |
| 文档类型 | 产品文档 |
| 版本 | v1.5（v1.1 在 2026-09-25 重写为系统；v1.2 加入数据库变更楔子；v1.3 在 2026-11-29 明确 AI 提案与学习层边界；v1.4 在 2026-12-02 将第一身份改为「跨资产高危变更治理」；**v1.5 在 2026-12-12 定位重启**：第一身份改为「面向生产高危变更的执行与回滚控制面」，数据库（MySQL/PG）为首销楔子，跨资产为路线图；治理降为内建约束。决策与冻结清单见 ADR-011） |
| 适用范围 | README、所有面向用户的文档、UI 文案的统一参考 |
| 关联文档 | [`docs/ui-blueprint.md`](ui-blueprint.md)、[`docs/product-roadmap.md`](product-roadmap.md)、`docs/leveelang-spec.md` 第 0 章、[`ADR-009`](adr/ADR-009-ai-assisted-change-governance.md)、[`ADR-010`](adr/ADR-010-ai-change-cross-product-contract.md)、[`ADR-011`](adr/ADR-011-execution-control-plane-positioning.md)、[`contracts/ai-change/v1`](../contracts/ai-change/v1/README.md) |
| 上游事件 | 2026-09-25 体量测量与产品结构检讨（见 `notes/levee-review-2026-09-17`，`2c97899`） |

---

## 1. 一句话定位

**LEVEE 是面向生产高危变更的执行与回滚控制面**：把一条数据库/主机/中间件的高危变更从手工命令升级为
**计划 → 审批 → 分批执行 → 验证门禁 → 自动回滚 → 审计留痕** 的受控闭环，默认无代理、CLI 优先。

**对外身份（2026-12-12 v1.5 定位重启）**：不是「治理平台」，而是「**变更能安全做完、失败能回滚、审计能自证**」的控制面。治理（审批绑定、权限、证据链）是内建约束，不是第一卖点。

**首销楔子与路线图**：

- **首销只打 MySQL / PostgreSQL 的核心库高危变更**：SQL 审核 → 计划 → 审批 → 执行 → 快照/补偿回滚 → 审计导出。这是当前能力最完整、买家最清楚、最容易 30 分钟演示的场景。
- **主机 / 中间件 / 网络设备是路线图**，不是首销话术；跨资产扩展的前提是数据库楔子先跑通。
- 理由、ICP、冻结清单与止损判据见 [`ADR-011`](adr/ADR-011-execution-control-plane-positioning.md)。

**关于「治理」这个词**：它没有现成的采购品类词；把它当第一身份，会被拿去和 4A / 堡垒机 / 等保审计平台比较，而当前无会话录像、无 2FA、无国密 TLS、无规模/HA 浸泡。LEVEE 的第一身份应是执行与回滚控制面；治理是它为什么可信，而不是它是什么。

## 2. 它是什么 / 不是什么

| | |
| --- | --- |
| **是** | 面向生产高危变更的**执行与回滚控制面**：状态机 + 版本绑定的审批 + execution pin + 执行证据账本 + 补偿幂等性 + 不可变审计链 + 集群故障接管 |
| **是** | **数据库高危变更的首销楔子**：MySQL/PG 的 SQL 审核 → 计划 → 审批 → 分批执行 → 快照/补偿回滚 → 审计导出；先把这一条闭环做硬 |
| **是** | 内置 **SQL 审核能力**：`levee sqlreview`，23 条自撰规则；按 23 条自撰治理规则把一批 SQL 打成 pass/warn/fail（嵌入 Apache-2.0 解析器，规则文案全部自撰），并作为计划期门禁 |
| **是（路线图）** | **跨资产控制面**：把同一套执行/回滚/证据约束扩到主机、中间件、网络设备；这是路线图，不是首销承诺 |
| **不是** | generic workflow / DAG 调度器。workflow 编排只是实现里的一个子系统（`internal/` 里与编排直接相关的包占多大比例，见 §3 实测） |
| **不是** | 4A / 堡垒机 / 等保审计平台的替代：不做会话录像；无 2FA、无国密 TLS、无规模/HA 浸泡，这些是后续合规项，不是首销承诺 |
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
与编排直接相关的包（batch / cluster / dispatch / dsl / engine / executor / plan / wiring）共 **27983** 行非测试代码，
`internal/` 非测试代码合计 **141854** 行 —— 编排占 **19.7%**。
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

### 5.1 采购条款对照（2026-12-02 复核 D-01 时补）

「变更治理」没有现成的采购品类词，但需求分散在下列条款里，而它们共同定义的产品形态**就是**高危动作管控。
下表把本仓现状与这些条款逐条对照，**并同时给出诚实缺口**——缺口未消则不得声称该条款已满足。

| 条款 | 常见写法 | 本仓现状 | 诚实缺口 |
| --- | --- | --- | --- |
| M-01 信创适配 | 国产 CPU ＋ 麒麟/统信；达梦/金仓等国产 DB；国产中间件 | 矩阵逐格三态登记（`docs/platform-support-matrix.md`） | 物理裸机与 ARM 真机未验证；达梦/openGauss 实测不兼容 |
| M-02 等保/审计 | 重要操作留存 ≥6 个月、防篡改、可导出 | 审计链 WORM ＋ 哈希链 ＋ `audit verify/export`；`audit.retention_days` 默认 180 天，serve 侧 `audit.retention_sweep_interval`（默认 1h）把超龄行导出到 `<dataDir>/audit-archive/audit-archive.jsonl`（追加式、按 audit id 去重），**活表行永不删除** | 归档文件是本地 JSONL：容量/生命周期/异地保存/对象存储 WORM 未做；归档 sweep 与逐 run 的 `audit export <run-id>` 是两条路径；未设 HMAC 口令时是 tamper-evident，非 tamper-proof |
| M-03 等保/身份 | 双因素、三权分立、最小权限 | 认证/RBAC/ABAC/tenant 已备，角色可映射；`auth.oidc` 已落地 | **双因素未实现，路线已定**：走 OIDC IdP 侧多因子，不自持 TOTP；真实 IdP 联调未做（A-2 资源） |
| M-04 密评/国密 | SM2/SM3/SM4、国密 SSL、密评 | SM3/SM4 纯 Go 包装 ＋ `sm4-gcm` 凭据 ＋ 审计链 `sm3` 摘要模式 | **大缺口**：仅算法级增量，TLCP/国密 TLS、SM2 签名、硬件密码模块、密评报告均未做 |
| M-05 4A/运维审计 | 统一账号/认证/授权/审计、操作录像回放 | 账号、审批、审计链具备 | **无会话录像**（无代理设计的边界），须讲清「LEVEE 不是堡垒机」 |
| M-06 集成对接 | 对接 ITSM/CMDB/监控/工单、开放 API、webhook | gRPC/REST/ChatOps 已备 | webhook HMAC 签名与结构化导出仍为按需项 |
| M-07 高可用容灾 | 集群/主备、故障切换、备份恢复、容灾演练 | 集群故障接管 ＋ 备份/恢复已具备；灾备三场景靶场实跑全绿 | 缺多节点生产浸泡数据 |
| M-08 性能容量 | 并发用户/纳管规模/响应时间、可用性 ≥99.9% | 有性能基线报告 | 仅单实例、研发侧相对比较；无并发压测/长跑，不作 SLA 值 |
| M-09 部署形态 | 内网离线部署、容器/K8s、信创环境 | 裸金属幂等安装器 ＋ Helm chart ＋ 断网策略 | 离线安装包本身未验证 |
| M-10 服务条款 | 7×24 应急、驻场、培训、SLA、质保 | 商务侧（非代码） | 需商务口径，技术侧不承诺 |
| M-11 资质案例 | 软著/检测报告/ISO27001/CMMI/同类案例 | demo 脚本 ＋ 容器靶场可演示 | 案例/品牌素材缺；第三方渗透测试未采购未执行 |
| M-12 浏览器兼容 | 国产浏览器（奇安信/360 等） | CI 跑 chrome/firefox 四矩阵 | 国产浏览器未测 |
| M-13 SQL 审核平台 | 规则库/分级/审批流/自动回滚/变更可追踪/多数据源 | 23 条自撰规则 ＋ 审批→执行→快照回滚→审计链闭环保真；PG 方言审核已落地（PR #425） | 规则不可配置；仅 MySQL/PG 两种方言；无 SQL 工作台 |

> **口径**：上表是**市场惯例层**的对照，不是任何一份具体标书的要求——标书原文到手后以标书为准。
> 逐条来源与证据级别见仓外招投标要求登记表；本表的诚实缺口与 `docs/blocked-items.md` 同源。

## 6. AI 能力定位（2026-11-29 专项裁决）

AI 进入核心价值链，但不进入信任与执行权力的中心。标准路径为：

**证据 → 根因假设 → `ChangeProposal` → 编译/权限/插件策略校验 → plan hash → 审批 → 分批执行 → 验证/回滚 → Resolution → 人工策展学习。**

1. **核心 AI 能力**：证据整理、根因假设、相似事故与 runbook 检索、变更/回滚提案、复盘摘要、候选修复模式。
2. **内部基础设施**：Provider 路由、模型成本、检索与评估工具；不作为独立产品身份。
3. **禁止事项**：模型不得直接决定审批等级、目标范围、权限、批次、预算，不得直接执行任意 shell，不得把一次成功直接写成正式知识。
4. **自动化上限**：当前最高为 L2「审批后执行」。L3 仅限另行评估的预定义低危模板，不接受任意模型 shell，也不以 `autoExecute` 作为审批证明。
5. **失败语义**：模型不可用或证据不足时停留在建议状态，不创建 Change；既有审批、执行、回滚和审计不依赖模型可用性。
6. **产品入口**：Change/告警详情是主界面，Conversation/ChatOps 是协作入口；展示必须区分机器事实、模型推断与模型自报置信度。

完整契约、当前实现差距与验收指标见 [`ADR-009`](adr/ADR-009-ai-assisted-change-governance.md)。该 ADR 是目标决策；截至 v1.27.0-rc.5，`ChangeProposal` 接收（`AcceptAIProposal`/`GetAIProposalAcceptance`、持久 outbox、Resolution 回传）与 `contracts/ai-change/v1` 1.0.0 契约已交付，候选策展/反馈学习按 `internal/recommend/feedback` 的 pending 候选路径落地；仍未宣称完成的是「AI 自动写正式知识」——该边界仍按 ADR-009 §3 禁止。

## 7. 本文档与 UI/代码的关系

- **UI 蓝图**见 [`ui-blueprint.md`](ui-blueprint.md)——导航、视图线框、关键交互。
- **路线图**见 [`product-roadmap.md`](product-roadmap.md)——代码层/可视化层/交互层的下一步清单与依赖。
- **术语**见 `leveelang-spec.md` 第 0 章（权威），并由 `internal/runstatus` + `internal/docgen` 在 CI 中钉住。
- **状态词表**归 `internal/runstatus`；UI 与 REST 过滤一律以它为准。
- **对外第一身份**于 2026-12-12 定位重启：由 v1.4 的「跨资产高危变更治理」改为「面向生产高危变更的执行与回滚控制面」（v1.5）。数据库（MySQL/PG）是首销楔子，跨资产是路线图；治理降为内建约束。决策、ICP、冻结清单与止损判据见 [`ADR-011`](adr/ADR-011-execution-control-plane-positioning.md)。SQL 审核能力本身未变（23 条规则、PG 方言审核、计划期门禁全部保留；2026-12-20 增补 SR-21），变的是对外叙事与下一批投入方向。
