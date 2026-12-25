# AI Change Contract v1

| 项目 | 内容 |
| --- | --- |
| 契约版本 | `1.0.0`（2026-12-26 冻结） |
| JSON `schema_version` | `ai-change/v1` |
| 状态 | **Frozen**（1.0.0）：ADR-010 已接受、两仓评审完成；LEVEE 侧 P0 接收链（提案接收 / 持久 outbox / Resolution 回传）已交付。后续变更须递增版本号，不得原地修改本目录 schema |
| 正本 | 本目录 |
| 决策 | [`ADR-010`](../../../docs/adr/ADR-010-ai-change-cross-product-contract.md) |

本目录定义 LEVEE 与 OpsMesh 之间唯一允许的 AI 变更交接格式。它规定形状、状态、失败语义和校验不变量，不规定共享数据库、共享消息总线或共享 Agent 运行时。

## 1. 文件

| 文件 | 用途 |
| --- | --- |
| `common.schema.json` | 共享基础类型：租户、摘要、目标、证据引用、模型信息 |
| `change-proposal.schema.json` | 模型/诊断侧提交给 LEVEE 的提案 |
| `proposal-acceptance.schema.json` | LEVEE 对提案的确定性接收结果 |
| `approval-manifest.schema.json` | 审批实际绑定的执行制品 |
| `change-resolution.schema.json` | LEVEE 产生的确定性执行结果 |
| `recommendation-assessment.schema.json` | 人工对建议质量与采纳情况的评估 |
| `error-response.schema.json` | HTTP 错误响应 |
| `examples/` | 合法样例；不是规范性内容的替代 |

规范优先级：JSON Schema 决定结构与枚举；本文件决定语义、传输和不变量。两者冲突时先停止实现并修正契约，不得各自解释。

## 1A. Go 正本实现（P0-2）

本目录同时提供 `ChangeProposal` Go 类型与可执行校验：`ParseChangeProposal`、`ParseChangeProposalForLEVEE`、`ComputeProposalDigest`。`proposal_digest` 不进入对象本身，而是对完整 Proposal 做 RFC 8785/JCS 后计算 SHA-256；官方样例固定为 `a8c4f6db5dd3fc42b75ac8919553945d28e3397e1b8bae6e2b306432e03ce22e`。

实现额外覆盖 revision、目标唯一性/环境、Proposal 与证据过期、路由、重复 JSON 键和连接串凭据/私钥。OpsMesh builder 的真实 `workflow_draft` 另由 LEVEE DSL 解析器验证，避免外层合法而内层不可编译。P0-3 的接收端点、outbox 与高危提交链已后续交付（`AcceptAIProposal`/`GetAIProposalAcceptance`、`ai_proposal_acceptances`/`ai_change_outbox` 表，见 `CHANGELOG.md`）；合法样例与摘要由 `scripts/check_contract_examples.py`（CI release-gate）机器校验。

## 2. 传输与身份

- 协议：HTTPS + JSON。
- 认证：mTLS 或短期服务令牌。服务身份由部署配置/密钥服务提供，不得写入源码、日志、提案或审计载荷。
- 租户：从认证身份 claim 推导。请求体中的 `tenant_id` 必须与身份一致；不一致返回 `403 tenant_mismatch`。
- 幂等：所有 POST 必须携带 `idempotency_key`。同键同内容返回原结果；同键不同内容返回 `409 idempotency_conflict`。
- 关联：建议使用 `X-Request-Id` 与 `traceparent`；它们不进入内容摘要。
- 负载上限：提案 1 MiB，Resolution 1 MiB，审批清单 512 KiB；超限拒绝。
- 超时与重试：连接失败、`429`、`502`、`503`、`504` 可重试；`4xx` 语义错误不可盲目重试。非幂等执行不得因投递重试而重放。
- v1 不接受请求体覆盖租户、审批等级、审批人、风险等级或执行目标白名单。

## 3. 状态机

```text
proposal received
  -> compiling
     -> needs_repair | rejected
     -> draft_created
        -> awaiting_approval
           -> approved
              -> executing
                 -> completed | failed | cancelled | rolled_back
        -> rejected | expired
```

规则：

- `received`、`compiling` 只是处理状态，不代表接受执行。
- `draft_created` 只表示 LEVEE 创建了 draft Change；不是审批通过。
- `approved` 必须绑定最近的 `ApprovalManifest.manifest_digest`。
- 重新编译、目标变化、回滚变化或关键证据变化都会生成新 manifest，旧审批不能复用。
- `completed` 仍不等于告警已解决；`ChangeResolution.alert_resolution` 单独表达业务结果。

## 4. 接口

### 4.1 LEVEE：接收提案

```http
POST /api/v1/ai-change/proposals
Content-Type: application/json
Authorization: Bearer <service-token>
```

请求：`ChangeProposal`。响应：

- `200`：接收成功（首次接收与幂等重放都返回当前 `ProposalAcceptance`；`received_at` 与 `change_id` 稳定）；
- `409`：同一 `proposal_id`+`revision`/幂等键已被不同内容占用；
- `422`：结构合法但语义校验失败（过期、证据过期、凭据材料、无法解析的 workflow 等）；
- `503`：依赖不可用或 store 不支持持久幂等；提案可在 outbox 重试。

调用方必须是绑定到 `service:opsmesh` 的已验证服务凭据；普通用户 JWT 即使带 `aiops` 权限也不得创建高危 Change。该凭据只允许调用 `/ai-change/proposals` 的 REST 读写，其他 REST 路径与任何 gRPC RPC 一律拒绝。租户以凭据绑定值为准，`X-Tenant-ID` 只用于一致性核对，payload 的 `tenant_id` 必须与二者相同。生产 mTLS 证书 claim 到该 subject 的映射仍需在部署层完成。

**审批下限由路由此决定，而不是由生产者自报 `risk_floor` 决定**：`route=levee` 必须声明 `approval.level=high`，且 `approvers` 只能包含人类身份（不得出现 `service:`）；`emergency` 不能替代 high 双人审批。LEVEE 将该下限持久化到 Run，后续 `PlanChange` 也必须服从，不能通过直接重规划绕过。

LEVEE 必须：

1. 验证 schema、版本、租户、幂等键和内容摘要；
2. 将 `routing_context.route` 与自身策略复核；只接受 `route=levee`；
3. 解析、编译、验证并评估提案，不执行；
4. 创建 draft Change 和审批清单，或返回明确拒绝原因；
5. 保留原始提案快照、模型版本、证据引用和所有校验结果（`ai_proposal_acceptances.proposal_payload` 保存精确原文；查询接口不回吐该原文）。

### 4.2 LEVEE：读取提案状态

```http
GET /api/v1/ai-change/proposals/{proposal_id}?revision=1
Authorization: Bearer <service-token>
```

返回当前 `ProposalAcceptance`（同一 `service:opsmesh` 身份与租户校验）。状态查询不是审批入口；未找到返回 `404`，不会跨租户枚举。

### 4.3 LEVEE：读取审批清单

```http
GET /api/v1/changes/{change_id}/approval-manifest
```

返回当前 `ApprovalManifest`。若审批后制品或证据发生变化，该端点返回新的摘要，旧审批不再被接受。

### 4.4 OpsMesh：接收 Resolution

```http
POST /api/v1/alerts/{alert_id}/resolution
Content-Type: application/json
Authorization: Bearer <service-token>
```

请求：`ChangeResolution`。OpsMesh 必须：

- 校验 `alert_id` 与路径一致、租户归属、schema、内容摘要与幂等键；
- 只接受比当前记录更高的 `sequence`；旧 sequence 返回 `accepted=false, stale=true`；
- 校验成功类不变量，但**不得提升** LEVEE 给出的结果；
- 保存独立 Resolution，不改变 ack/silence 状态；
- 以 `resolution_id` 幂等；
- 写本地审计并发布有界事件，不把原始日志跨域回传。

`GET /api/v1/alerts/{alert_id}/resolutions/{resolution_id}` 可作为读取/对账端点，P0 可后置；POST 是 P0 必需项。

### 4.5 OpsMesh：人工评估

`RecommendationAssessment` 的提交端点在 P1 实现。它只能由具有评估权限的人提交；模型不得写入或自动生成最终 `diagnosis_quality`、`adoption` 或 `learning_decision`。

## 5. 内容摘要

- `proposal_digest = SHA-256(JCS(proposal))`；proposal 本身不携带该字段。
- `manifest_digest = SHA-256(JCS(manifest without manifest_digest))`。
- `content_digest = SHA-256(JCS(resolution without content_digest))`。
- JCS 使用 RFC 8785；输入必须是有限数值，不得出现 NaN/Infinity。
- 摘要只证明内容未被改写，不提供不可抵赖性；不可抵赖由 LEVEE 审计链和部署侧签名/密钥管理承担。
- OpsMesh 收到 Resolution 后重算 `content_digest`；不一致返回 `422 digest_mismatch`，不得落库为成功。

## 6. 语义不变量

实现必须在 schema 校验后执行以下检查。违者返回 `422`，不得“修正后继续”。

### 6.1 Proposal

- `expires_at > source.created_at`，且提交时未过期。
- 所有 `observed_at <= expires_at`；已过期证据仍可展示，但不得支撑自动编译成功。
- `targets` 按 `target_id` 唯一；所有目标环境与 `target_scope.environment` 一致。
- `routing_context.route=levee` 是 LEVEE 端点的准入条件。
- `routing_context.risk_floor` 只能作为 LEVEE 风险下限，不能降低 LEVEE 计算结果。
- `revision > 1` 时 `previous_proposal_id` 必须存在；低 revision 不得覆盖高 revision。
- `model_confidence` 只有在 `confidence_source=calibrated` 时才可作为校准置信度展示；其他来源必须显示为模型自报/未校准。
- 提案中不得出现密码、令牌、私钥、连接串中的凭据或完整 Secret；只能携带引用。
- `workflow_draft` 和 `rollback_draft` 是候选文本，只有 LEVEE 编译后的计划可以执行。

### 6.2 ApprovalManifest

- `plan_hash` 必须由确定性计划编译器产生，模型不得提供。
- `change_id`、`proposal_id`、`proposal_revision`、`proposal_digest` 必须与 LEVEE 接收快照一致。
- `targets` 必须是已解析目标，不是模型自由文本；重复 ID 拒绝。
- `target_snapshot_digest` 必须覆盖目标集合及生成时的 inventory 相关字段。
- `workflow_digest`、`rollback_digest`、`evidence_digest` 任一变化都会使 `manifest_digest` 变化。
- `policy.risk_level` 不得低于 proposal 的 `routing_context.risk_floor`。
- `policy.min_approvers`、`approval_tier`、`exclude_initiator` 由确定性策略计算，AI 无权设置。
- `credential_refs` 只能是不透明引用，不得包含凭据材料。
- 执行前必须同时校验 manifest 未过期、审批仍有效、证据仍满足策略。

### 6.3 ChangeResolution

- `execution` 计数满足 `steps_succeeded + steps_failed <= steps_total`，targets 同理。
- `final_state=rolled_back` 时，`rollback.status` 必须为 `succeeded` 或 `partial`；不得为 `not_needed`。
- `verification.status=passed` 至少包含一个 `checks` 项；自动生成空检查不能算通过。
- `learning_eligible=true` 当且仅当：
  - `final_state=succeeded`；
  - `alert_resolution=resolved`；
  - `verification.status=passed` 且检查非空；
  - `rollback.status=not_needed`；
  - `audit.verified=true`；
  - 至少一个证据引用。
- 只有 LEVEE 可以产生 Resolution；OpsMesh 可降级（格式、租户、摘要、审计未验证）但不能升级。
- `sequence` 单调递增；同一 `resolution_id` 内容不同视为契约冲突。

### 6.4 RecommendationAssessment

- 只能由人工身份提交。
- `diagnosis_quality` 与 `adoption` 分开记录，不得用“建议被采纳”推断“根因正确”。
- `learning_decision=candidate` 只表示进入候选池，不表示已发布正式知识。

## 7. 与现有实现的兼容

当前 OpsMesh 的 alert-resolution 开发稿使用 `outcome`、`success`、`workflow_id` 等字段。它是旧客户端兼容层，不是 v1 语义：

- v1 的 `final_state` + `rollback` 分开表达执行结果和回滚结果；
- v1 不接收 `success`、`workflow_id`、`ack`、`silence` 作为结果；
- 适配器可以把旧字段映射到 v1 字段，但映射只能降级，不能把“自称成功”提升为 `learning_eligible=true`；
- P0 实现必须为新字段落库，不能把 v1 压缩回布尔值。

## 8. 错误

HTTP 错误响应使用 `error-response.schema.json`。稳定错误码：

| 错误码 | HTTP | 重试 | 含义 |
| --- | --- | --- | --- |
| `invalid_request` | 400 | 否 | JSON、字段或大小不合法 |
| `unauthenticated` | 401 | 否 | 服务身份缺失/失效 |
| `forbidden` | 403 | 否 | 权限不足 |
| `tenant_mismatch` | 403 | 否 | 租户与身份或资源不一致 |
| `not_found` | 404 | 否 | 资源不存在 |
| `idempotency_conflict` | 409 | 否 | 同键不同内容 |
| `proposal_expired` | 410 | 否 | 提案过期 |
| `evidence_expired` | 422 | 否 | 关键证据过期 |
| `validation_failed` | 422 | 否 | 编译/语义校验失败 |
| `policy_rejected` | 422 | 否 | 策略拒绝 |
| `dependency_unavailable` | 503 | 是 | 对端或存储不可用 |
| `unknown_outcome` | 409 | 视情况 | 执行结果未知，需对账 |

## 9. 版本与演进

- `schema_version=ai-change/v1` 是主版本。
- 1.0.0 冻结后，只允许不改变语义的可选字段在同一大版本内加入；生产者必须先确认消费者已支持，再发送新字段。
- 删除字段、改变枚举含义、改变摘要口径或改变状态机必须发布 v2。
- 两仓必须固定契约摘要并在 CI 中运行双向样例校验；契约变更未同步时 CI 必须红。
- 合约示例是本目录的契约测试 fixture，不作为生产数据模板。

## 10. 明确不做

- 不在本契约中传输原始日志、Secret、完整连接串或无界的模型 Prompt。
- 不让 Proposal 携带最终 `plan_hash` 或审批等级。
- 不让 OpsMesh 修改 LEVEE 的 Change/审计结论。
- 不把 Resolution 简化成 `ack`、`silence` 或一个布尔 `success`。
- 不通过共享数据库实现“同步”；所有交接都是显式 API/outbox。
