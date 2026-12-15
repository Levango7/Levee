# AI 变更契约与治理：P0/P1 实施计划（2026-11-30）

| 项目 | 内容 |
| --- | --- |
| 状态 | 规划稿，随 ADR-010 评审 |
| 关联决策 | [`ADR-010`](../adr/ADR-010-ai-change-cross-product-contract.md)、[`ADR-009`](../adr/ADR-009-ai-assisted-change-governance.md) |
| 契约 | [`contracts/ai-change/v1`](../../contracts/ai-change/v1/README.md) |
| OpsMesh 对应计划 | OpsMesh 仓库 `docs/plans/ai-change-p0-p1-2026-11.md` |
| 本计划边界 | 只规划 AI 变更治理与契约接线，不扩大通用 AI 功能，不开放 L3 |

## 1. 目标与不变量

P0 完成后，必须同时满足：

1. **AI 无直接执行权**：任何 AI 生成的修复/变更都不能直接创建可领取任务；必须先成为 `ChangeProposal`。
2. **审批绑定制品**：审批绑定 `ApprovalManifest`、计划哈希、目标快照、回滚和策略版本；内容变化自动失效。
3. **结果不冒充**：只有验证通过、审计可验证的 `ChangeResolution` 才可进入学习；`ack`/`silence` 不是结果。
4. **失败可解释**：AI/LEVEE/OpsMesh 任一不可用时，明确阻塞或降级，不回退到 `autoExecute`。
5. **学习先策展**：单次成功不直接写正式知识；失败和回滚保留为负样本。
6. **不共享运行时**：两仓通过版本化 HTTPS/JSON 契约交互，不共享数据库、消息总线或 Agent 进程。

P1 只验证一个价值切片，不扩大场景数量。

## 2. 当前事实（作为规划基线）

### LEVEE

- `internal/conversation/change_bridge.go` 已把模型草稿限制为 parse/validate 后的 draft；不执行。
- `internal/diagnosis/llm_diag` 已标注模型自报置信度，并要求跨轮同假设收敛。
- `internal/recommend/feedback/learner.go` 仍可能把一次成功直接合成为正式知识；必须改造。
- `Resolution` 仍未成为闭环：旧集成设计中的 `/alerts/{id}/resolution` 在 OpsMesh 不存在，LEVEE 当前只能 404 warn。
- 旧 `docs/opsmesh-integration-design.md` 的“自动诊断并自动修复”是过期愿景，已被 ADR-009/010 取代。

### OpsMesh

- `docs/ai-product-decision.md` 已确认 AI 提案层与 L2 上限；但代码仍存在 AI 直接下发路径。
- `ExecuteRemediation` 只检查模型提供的 `Safety.RequiresConfirm`/`riskLevel` 与请求布尔 `AutoExecute`；创建任务时未强制 `ApprovalRequired`。
- 自动化规则循环会以 `AutoExecute: true` 调用 AI 修复；这绕过了前端确认，也不具备 LEVEE 级计划/审批语义。
- 任务审批状态机本身存在：`ApprovalRequired=true` → `pending_approval`，审批后才可领取。缺的是 AI 路径没有使用它。
- `feat/alert-resolution` worktree 有一份未合并的 Resolution 端点实现草案；P0 应审计并收敛它，而不是重写第三套。

## 3. P0 阶段

### 3.1 P0-0：安全止血（先于契约实现完成）

目的：在契约接线完成前，先消除已知的 AI 直接执行旁路。

| ID | 仓库 | 任务 | 依赖 | 验收 |
| --- | --- | --- | --- | --- |
| OPS-AI-P0-01 | OpsMesh | AI 修复输出改为 `ChangeProposal`，不得创建可领取任务；旧执行入口返回明确拒绝/兼容迁移错误 | 无 | token/unit 证明 AI 路径不再调用 `CreateTask`；现有确定性任务路径不变 |
| OPS-AI-P0-02 | OpsMesh | 自动化规则中的 AI `AutoExecute: true` 路径关闭或降级为仅提案/通知 | 无 | 规则命中时无新任务；提案/告警可见；无 `autoExecute` 授权旁路 |
| OPS-AI-P0-03 | OpsMesh | 模型提供的 `riskLevel`/`requiresConfirm` 不再作为授权依据；先用确定性策略计算 `ApprovalRequired` | ADR-010 | 模型把 high 说成 low 不会降低审批；模型把 low 说成 high 可提高 |
| LEV-API-P0-00 | LEVEE | 为提案接收端点预留 fail-closed 模式（未实现时拒绝，不是静默接受） | ADR-010 | 未完成接线前，OpsMesh 不会假装提交成功。**订正（2026-12-04 账实核对）：已落地，本行不再作为待办**。证据：`internal/grpc/rest_proposal.go` 的 `dispatchAIChange`/`acceptAIProposal`/`getAIProposalAcceptance` 与 `internal/grpc/proposal_intake.go` 的 `ChangeService.AcceptAIProposal`；两层 fail-closed——端点层 `gw.change == nil` 即 503，服务层 store 不实现 `state.ProposalAcceptanceStore` 即 `ErrAIProposalUnavailable` 503（注释明写拒绝优于重启即消失的进程内幂等）。**超出本行要求的额外收紧**：`internal/grpc/rest.go` 的 AI 提案凭据被 path-scope 限定只能访问 `/ai-change/proposals`（3686 行附近），调其他 API 直接 403，故该凭据不能当万能钥匙；错误码逐一定义（403/409/410/422/400/404），未落 500 兜底。 |

**P0-0 退出条件**：攻击性测试显示 AI 无法直接产生可领取任务；现有手工/确定性任务功能不回归。

### 3.2 P0-1：契约与提案接线

| ID | 仓库 | 任务 | 依赖 | 验收 |
| --- | --- | --- | --- | --- |
| LEV-CTC-P0-01 | LEVEE | 冻结 `contracts/ai-change/v1`：schema、样例、摘要算法、版本规则；生成/手写 Go 类型并严格校验 | ADR-010 | 合法样例通过，非法字段/枚举/版本被拒；两仓样例一致 |
| LEV-API-P0-01 | LEVEE | 新增 `POST /api/v1/ai-change/proposals` 与状态读取；幂等、租户、过期、revision、摘要校验 | LEV-CTC-P0-01 | 重放同键同内容返回原结果；同键异内容 409；跨租户拒绝；数据库失败不产生半条 Change |
| LEV-API-P0-02 | LEVEE | 提案经 parse/validate/compile 后只创建 draft Change；返回 `ProposalAcceptance` | LEV-API-P0-01 | 非法 workflow 不创建 Change；创建后不自动 plan/apply |
| LEV-API-P0-03 | LEVEE | 预案/计划/回滚/目标/策略/证据摘要进入 `ApprovalManifest`；审批接口绑定 `manifest_digest` | LEV-API-P0-02 | 改目标/命令/回滚/关键证据后旧审批失效；GET manifest 可复核。**订正（2026-12-04 账实核对）：本行缺的是「聚合绑定层」，不是底层治理不变式——不要因为这一行就推断审批链没落地**。契约 §6.2 的八条不变式已逐条对到代码：① 风险地板与审批等级由 `internal/grpc/proposal_intake.go` 的 `proposalApprovalFloorIssue` 强制，且比契约更严——地板由 `route=levee` 推导而非读 producer 自报的 `routing_context.risk_floor`，注释明写“a proposal that calls itself low must not thereby earn a weaker approval chain”；② 精确匹配 `high` 而不用 MaxLevel，因为 emergency 是单人快速通道，让 AI 声明它是“包装成升级的降级”；③ 审批人以 `service:` 开头即拒（“AI proposals require human approvers”）；④ `plan_hash` 由 `PlanChange` 从已解析目标确定性重算，不采用模型自报值；⑤ targets 经 `proposalTargetHosts` → `PlanChange` 落到 run，非模型自由文本；⑥ 凭据只允许不透明引用（契约层 `ErrProposalSecret`）。**仍缺的就是把这些已存在的字段聚合成带 `manifest_digest` 的单一对象，并让执行前一次性校验 manifest 未过期/审批仍有效/证据仍满足策略**——即 §6.2 末条“执行前必须同时校验”的那一层；这部分与本仓 2026-12-03 在下方“实现状态”里自行记录的一致（原文：“`ApprovalManifest` 与审批绑定尚未实现，P0-1 退出条件 draft + manifest 尚未满足”）。因此本行不是零起步：先读 §6.2 与上面的既有记录，再决定是做只读聚合视图（从 run/approval/proposal 现算、无 schema 变更）还是新的持久化对象（要定 schema 与迁移），后者是设计决策。**落地（2026-12-10 订正）：已按「持久化对象」路线由 PR #498（2026-12-06 合入）交付**——schema v14 `ai_proposal_manifests` 双侧存储、intake 编译成功即写治理快照、apply 前门禁 `verifyAIProposalGovernance`（快照过期 + 现读审批链人数，`internal/grpc/proposal_execution_gate.go`）。证据摘要已入 manifest 绑定防篡改；执行时点独立的「证据仍满足策略」校验未做，属后续增量。 |
| OPS-OUT-P0-01 | OpsMesh | 向 LEVEE 提交提案的客户端与持久化 outbox：服务身份、幂等键、重试、退避、可观测 | LEV-API-P0-01 | LEVEE 成功前告警保持未解决；5xx/超时重试；4xx 不无限重试；重启不丢 |
| JOINT-CTC-P0-01 | 两仓 | 双向契约测试：schema、样例、摘要、错误码、版本拒绝 | LEV-CTC-P0-01 | 两仓 CI 任一契约摘要漂移即红 |

**2026-12-03 实现状态（P0-3 切片）**：LEV-API-P0-01/02 已落地——持久 `ai_proposal_acceptances`（tenant+proposal_id+revision 唯一、幂等键唯一、编译租约与 fencing、精确 proposal payload 快照）、`POST/GET /api/v1/ai-change/proposals`、仅 `service:opsmesh` 静态命名令牌且该令牌只能访问 intake REST、真实 `CreateChange → PlanChange`（生成 draft + 持久计划，不审批不执行）；`state=needs_repair` 在无引擎/计划失败时诚实返回，不伪造 `plan_hash`/审批。已接受提案过期后同 digest 重放返回原回执；计划已落库但审批链缺失时重放保持 needs_repair。真实跨进程验证（LEVEE `--engine-enabled`、目标已注册、OpsMesh 配置两位人类审批人）得到 `state=awaiting_approval`、64 位工件 SHA-256、run 审批等级 `high`；同一 payload 重放返回同一 Change。**LEV-API-P0-03 已实现并合入（PR #498，2026-12-06 18:16 UTC merged）**：schema v14 `ai_proposal_manifests` 双侧存储、intake 编译成功后写入治理快照、apply 前的执行门禁（过期/审批人数）。快照由确定性路径装配——tier/approvers/min_approvers/targets 取自编译产物，风险下限由 `route=levee` 推导而非 producer 自报；`manifest_digest` 最后按显式规范表计算，不用 struct marshal，避免零值与缺失混淆。**该 PR 已合并，P0-1 退出条件“draft + manifest”已满足。**生产 mTLS 证书 claim 到 `service:opsmesh` 的映射已由 PR #544 落地（2026-12-10 合入：claim→租户映射、intake claim 加固、单租户限制），命名 Bearer 服务令牌保留为非 mTLS 部署的承载方式。

**2026-12-11 审批绑定补口**：`ApprovalManifest` 的聚合与 apply 检查已随 #498 合并；本次补上 P0 总门要求的“所有审批绑定 `manifest_digest`”：审批链在 chain JSON 中保存 digest，intake 在快照落库后绑定 Pending 链（只填空值，不回写旧 revision），apply 门只计 `approved` + `plan_hash`/`manifest_digest` 匹配 + 链内去重 approve 人数，并拒绝快照计划与当前 run 计划漂移。PostgreSQL 升级路径补 v14（`ai_proposal_manifests`）迁移。证据见 CHANGELOG 与 `internal/grpc/proposal_gate_manifest_binding_test.go`。

**命名与范围说明**：本切片按“提案接收即编译计划”实现（否则 Acceptance 无法给出真实 `plan_hash`），但仍不自动批准、不自动 apply。`LEV-API-P0-02` 验收中“创建后不自动 plan”按上述决策调整为“不自动 approve/apply”；变更仍需人工审批。

**P0-1 退出条件**：一条 AI 提案可从 OpsMesh 安全送达 LEVEE，形成 draft + manifest，且任何自动执行路径都不存在。

### 3.3 P0-2：Resolution 与学习闭环

| ID | 仓库 | 任务 | 依赖 | 验收 |
| --- | --- | --- | --- | --- |
| LEV-RES-P0-01 | LEVEE | 终态/验证/回滚/审计生成 `ChangeResolution`，计算 `content_digest`，进入 outbox | P0-1 | 成功/失败/部分/回滚/取消均可表达；验证失败不标成功 |
| OPS-RES-P0-01 | OpsMesh | 收敛现有 alert-resolution 草案到 v1：独立记录、sequence、幂等、摘要校验、租户/审计；不改 ack/silence | ADR-010 / 草案审计 | 重复投递不重复写；旧 sequence 不覆盖；失败/回滚信息保留；GET 可对账 |
| JOINT-RES-P0-01 | 两仓 | Resolution 重试与未知结果对账：LEVEE 本地结论不被投递失败改写；OpsMesh 显示待回传 | LEV-RES-P0-01, OPS-RES-P0-01 | LEVEE 停机后恢复可补投；OpsMesh 停机后告警仍显示未解决/待回传 |
| LEV-KB-P0-01 | LEVEE | 学习器改为候选模式：候选知识、适用条件、负样本、人工策展、版本化发布/回退 | ADR-009 | 单次成功不进入正式知识；回滚/失败保留；未策展候选不参与自动推荐 |
| JOINT-P0-EXIT | 两仓 | 失败矩阵：AI down / LEVEE down / OpsMesh down / 证据过期 / 重放 / 跨租户 / 摘要篡改 / 审计未验证 | P0-1, P0-2 | 每一项有自动化测试或明确人工演练证据 |

**P0-2 退出条件**：变更结果可追溯、可重试、不可伪装成功；正式知识不会被一次成功自动污染。

### 3.4 JOINT-P0-EXIT 失败矩阵 — LEVEE 单侧测试证据（2026-12-13）

8 行故障面的 LEVEE 单侧自动化映射（测试名以 master + PR #578 的 outbox 系列为准）：

| 故障面 | LEVEE 单侧自动化证据 | 两仓联合项 |
| --- | --- | --- |
| AI down | `TestAcceptAIProposalWithoutEngineReportsNeedsRepairHonestly`、`TestAcceptAIProposalPlanFailureKeepsDraftAndReportsNeedsRepair`、`TestAcceptAIProposalRejectsUnparseableWorkflowDraft`、`TestAcceptAIProposalUnderprovisionedHighApprovalKeepsPlanButNeedsRepair`（needs_repair 诚实返回，不伪造 plan_hash/审批） | OpsMesh 对 needs_repair 的展示（OPS-OUT-P0-01 侧） |
| LEVEE down | `TestReportOpsMeshResultOutboxSweepReplaysAfterRestart`（停机留下的到期行被补投、未到期不碰、终态不重投）、`TestChangeResolutionOutbox_EnqueueIdempotentReplay`、v15 迁移形状测试、`TestAcceptAIProposalConcurrentSubmissionsReserveOneChange` | 联合演练：LEVEE 重启期间 OpsMesh 告警保持未解决（JOINT-RES-P0-01） |
| OpsMesh down | `TestReportOpsMeshResultOutboxConnectionRefusedThenSweepDelivers`（真实 connection refused → pending → 同端口恢复后 sweep 恰好投递一次）、`TestReportOpsMeshResultOutboxRetainsPendingOnFailure`（HTTP 500 保留 pending + 退避）、`TestReportOpsMeshResultOutboxUnsupportedTerminalizes`（404 终态化）、state 层 CAS 终态/退避系列 | OpsMesh 进程停机后告警仍显示未解决/待回传 —— **两仓进程级人工演练仍未做**；连接不可达与恢复补投已自动化 |
| 证据过期 | `TestApplyGate_ExpiredManifestRefuses`、`TestAcceptAIProposalExpiredReplayReturnsOriginalReceipt`、`TestAIProposalRESTExpiredIsGone` | — |
| 重放 | `TestAcceptAIProposal_ManifestIsIdempotent`、`TestChangeResolutionOutbox_EnqueueIdempotentReplay`、`TestChangeResolutionOutbox_DeliveredTerminal`、`TestAcceptAIProposalReusedIdempotencyKeyConflicts`（同键异内容 409） | OpsMesh 重复投递不重复写（OPS-RES-P0-01 侧） |
| 跨租户 | `TestGetAIProposalManifest_CrossTenantReturnsNil`、`TestListAIProposalManifestsForChange_ScopedByTenantAndChange`、`TestChangeResolutionOutbox_TenantScopedMarks`、`TestAIProposalServiceCredentialIsScopedToIntakeRoutes`/`TestAIProposalServiceCredentialCannotInvokeGRPC` | — |
| 摘要篡改 | `TestPutAIProposalManifest_RejectsDifferentContentForSameRevision`、`TestPutAIProposalManifest_RejectsEmptyDigest`、`TestChangeResolutionOutbox_EnqueueDigestConflict`、`TestAcceptAIProposalSameRevisionDifferentContentConflicts`；pg 侧 schema_db checksum 篡改用例（`subtle.ConstantTimeCompare`） | — |
| 审计未验证 | `internal/audit/verify_test.go` ChainVerify_*/ChainVerifyStrict_* 全系列（Success/TamperDetail/EmptyRun/EmptyRunID/UnbuiltChain/Strict_Failure）、`internal/recommend/feedback/curation_audit_test.go` 五测（publish/reject/rollback 落审计行、审计失败不阻塞决策、无审计存储行为不变、`LastAuditErr()` 可见） | — |

标注「需两仓人工演练」的项属于 OpsMesh 侧行为，LEVEE 单侧无法自动化；其余各行 LEVEE 单侧部分均已有自动化测试覆盖。

**2026-12-04 实现状态（LEV-KB-P0-01）**：学习器已落地候选状态机 `pending/published/rejected/rolled_back`。成功只生成候选及其适用条件、来源证据，不进入推荐目录；人工通过 `knowledge:curate` 发布后才进入正式 KnowledgeBase，发布版本递增，回退立即移除并保留完整决策历史。失败/回滚负样本独立保留。`GET /knowledge/candidates`、`GET /knowledge/negative-samples` 与 `publish/reject/rollback` REST 路径及 `levee knowledge` CLI 共用同一学习者；`service:` 身份不得策展。旧快照中未经策展的自动学习模式在加载时隔离为待审候选，不再自动恢复为正式知识。所有写决策要求 `expected_version`，过期请求返回 409；发布/拒绝/回退只有在快照落盘成功后才返回成功，写盘失败会补偿内存与 KnowledgeBase，重启不得复活已撤销知识。**2026-12-05 订正**：候选决策已接入 WORM 审计哈希链（PR #498 最后一提交 `55b1245`）——publish/reject/rollback 各落一条 `audit.Record`，带 actor、候选 ID 与结果状态。语义与 `audit.Record` 一致：审计写失败不阻塞决策（快照仍写），但失败经 `LastAuditErr()` 暴露，一次没留下证据的策展恰恰是链要防的状态。原文“尚未接入防篡改审计哈希链”已作废。

## 4. P1：MySQL 复制延迟闭环

目的：证明 AI 诊断与确定性治理组合能缩短真实诊断时间、提高一次修复成功率，而不是只增加 AI 功能。

场景：

```text
OpsMesh 观察到复制延迟/backlog
→ EvidenceBundle（机器事实 + 拓扑 + 历史变更）
→ AI Diagnosis + ChangeProposal（引用证据，标注不确定性）
→ LEVEE 编译/校验/风险评估/ApprovalManifest
→ 人工审批（L2，绝不自动切换）
→ 执行（仅在 GTID 覆盖、候选可写、目标只读、relay 排空等前置通过时）
→ 验证复制恢复
→ ChangeResolution 回传 OpsMesh
→ 人工 RecommendationAssessment
→ 候选知识（不自动发布）
```

| ID | 仓库 | 任务 | 验收 |
| --- | --- | --- | --- |
| OPS-P1-01 | OpsMesh | MySQL 复制延迟证据包：延迟、IO/SQL 状态、relay backlog、拓扑和历史变更引用；不得只给模型一段裸日志 | 证据引用全覆盖；过期/缺失显式失败 |
| LEV-P1-01 | LEVEE | MySQL 复制延迟提案模板与编译路径；复用安全 `replica_switch` 前置检查；人工审批 | 无证据不编译；候选/旧主/GTID/依赖不满足时拒绝或 `needs_repair` |
| JOINT-P1-01 | 两仓 | 三节点实验室闭环：A 旧主、B 候选、C 目标；模拟 relay backlog；提案→审批→切换→验证→Resolution | 成功路径、证据过期、GTID 不覆盖、执行失败/回滚均有证据 |
| OPS-P1-02 | OpsMesh | 告警详情展示证据、推断、提案、审批、Resolution；独立聊天只做追问 | 用户无需重贴上下文；模型置信度不伪装成系统事实 |
| JOINT-P1-02 | 两仓 | 评估记录：诊断时长、采纳/编辑/拒绝、一次修复率、回滚率、证据覆盖、成本 | 预注册离线场景集全部执行；失败案例不剔除 |

P1 必须包含的负例：

1. 临时抖动，relay 自行追平 → 建议不执行；
2. 候选新主缺少目标事务 → 拒绝；
3. 证据过期 → 不进入审批或重新取证；
4. 目标不是 super_read_only → 拒绝；
5. 执行后验证失败 → 记录失败，禁止学习正样本；
6. 回滚成功但业务未恢复 → `alert_resolution=not_resolved`，不得写成成功；
7. LEVEE/Resolution 投递失败 → 告警不清除，待重试；
8. 重放同一提案/Resolution → 不重复执行、不重复写入。

## 5. 依赖顺序

```text
P0-0 安全止血（可并行）
  ↓
ADR-010 + contract v1 评审
  ↓
LEV-CTC + 两仓契约测试
  ↓
提案接入（LEV-API + OPS-OUT）──→ P0-1 exit
  ↓
Resolution（LEV-RES + OPS-RES）──→ P0-2 exit
  ↓
MySQL 复制延迟 P1
```

不允许跳过 P0-0 直接做 P1；不允许在契约未过评审前新增第二种提案/Resolution 格式。

## 6. P0 验收总门

P0 完成需同时满足：

- 所有 AI 修复路径都没有直接任务创建；代码搜索与测试双重证明。
- 所有跨产品 AI 提案都有同一 `proposal_id`/`revision`/`proposal_digest`。
- 所有审批都绑定 `manifest_digest`；改任一执行相关字段后旧审批失败。
- Resolution 只在验证通过且审计可验证时 `learning_eligible=true`。
- OpsMesh 收到 Resolution 后不修改 LEVEE 的失败/回滚结论。
- AI 不可用、LEVEE 不可用、OpsMesh 不可用三种情形都有自动化或演练证据。
- 单次成功无法直接发布正式知识；候选策展可通过测试回退。
- 契约样例在 LEVEE 与 OpsMesh 两侧 CI 都通过；契约摘要漂移会使 CI 红。

## 7. 明确不做

- 不在 P0 做跨产品共享 RAG、统一 Prompt 平台或共享知识库。
- 不开放 L3、任意模型 shell、自动主库切换。
- 不把 `ack`/`silence` 扩写成伪 Resolution。
- 不重构 OpsMesh 全部 AI 模块，只收敛执行边界。
- 不用共享数据库“简化”同步。
- 不在本计划中发布新版 LEVEE 或 OpsMesh。

## 8. 实施默认决定（已定）

以下默认值与 ADR-010 §7A 一致，不再留待实现 PR 临时决定：

1. **API**：复用现有 ChangeService 业务装配，新增提案接收/状态/审批清单 REST 路径；gRPC 仅作后续薄适配。
2. **认证**：生产默认 mTLS；短期服务令牌仅作实验室替代，带租户 scope、过期与轮换，凭据只从环境变量或密钥服务读取。
3. **Outbox**：沿用主 SQL 存储的 `ai_change_outbox`，`(tenant_id, kind, idempotency_key)` 唯一；状态变更与 outbox 写入同事务，fencing epoch 租约防重放；未投递/未知记录不删除。
4. **权限**：`recommendation:assess` 只允许人工评估建议；`knowledge:curate` 只允许人工发布/回退候选知识；Provider service identity 不得代替人类作最终决定。
5. **证据**：默认 `internal`，只传引用、摘要和有界脱敏片段；`restricted` 不出部署边界，`confidential` 需显式 allowlist 和脱敏规则。

除这些事项外，P0-0 安全止血可以立即开始。

## 9. 后续项（契约已就绪，待消费方接入）

| ID | 仓库 | 任务 | 依赖 | 状态 |
| --- | --- | --- | --- | --- |
| JOINT-CTC-P0-02 | 两仓 | OpsMesh 提交 `ChangeProposal` 时声明 `proposed_change.credential_refs` | ADR-010 两仓评审 | LEVEE 侧契约能力已就绪，消费方接入待定 |

**背景**：`ApprovalManifest.credential_refs` 的存储、写入与引用校验已随 PR #498 落地（契约 `ProposedChange.CredentialRefs` + intake 校验每个引用真实存在于租户可见的 credential store）。但若 OpsMesh 侧不在提案中声明引用，该字段仍恒为空——追溯闭环依旧缺“这个 AI 变更消耗了哪些凭据”这一段，而 ADR-009 要的正是这一半。

**为何不阻塞 P0**：LEVEE 侧不依赖任何 producer 填字段即可自洽。空 = “该变更不依赖凭据”，非空 = “依赖这些，且已逐个校验存在”，契约第一次能区分两种状态而非恒空地沉默。因此本项不进入 P0-1/P0-2 退出条件。

**开门问题（需与 OpsMesh 确认）**：生产路径上真的会声明凭据依赖吗？

- 会 → 字段兑现其追溯价值，按 ADR-010 走两仓契约测试。
- 短期不会 → 契约能力已就绪、消费方后到即可，**不需要**为等人而改动契约或回退本项。

**安全边界（已由测试固定）**：放行的是“声明依赖”这个动作，不是凭据材料。`ErrProposalSecret` 仍在 parse 前拦住材料；引用项逐项按 `resource_id` 形态校验；跨租户引用拒绝。
