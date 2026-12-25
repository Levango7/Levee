# ADR-010：AI 变更的跨产品契约与权力边界

| 元信息项 | 内容 |
| --- | --- |
| 日期 | 2026-11-30 |
| 状态 | **已接受（Accepted，2026-12-26）**——LEVEE / OpsMesh 两仓评审完成；LEVEE 侧 P0-1/P0-3 实现（提案接收、持久 outbox、Resolution 回传）已交付，契约 `1.0.0` 冻结 |
| 关系 | 落实 [`ADR-009`](ADR-009-ai-assisted-change-governance.md) 与 OpsMesh `docs/ai-product-decision.md` 的跨产品部分 |
| 契约正本 | [`contracts/ai-change/v1`](../../contracts/ai-change/v1/README.md) |
| 实施计划 | [`docs/plans/ai-change-p0-p1-2026-11.md`](../plans/ai-change-p0-p1-2026-11.md) |
| 取代 | `docs/opsmesh-integration-design.md` 中“LEVEE 自动诊断并自动修复”的旧愿景仅保留为历史材料，不再作为实现依据 |

## 1. 背景

两仓已经分别确认：

- LEVEE 是数据库及高危变更的治理内核，Change 是公开主语；AI 只做诊断、提案和候选学习。
- OpsMesh 是私有化网段运维自动化控制面，AI 是能力放大器，不是公开产品身份，也不是执行主体。
- 两侧当前最高自动化等级都是 L2「审批后执行」；`autoExecute` 不是审批证明，也不等于 L3。

剩下的问题不是“是否让 AI 进核心”，而是跨产品交接时的五个硬问题：

1. 哪一侧拥有哪一类事实；
2. 谁有权把提案变成可执行制品；
3. 审批到底绑定了什么；
4. 一侧不可用或结果未知时，另一侧能做什么；
5. 契约如何版本化，避免两仓各长一套。

本 ADR 回答这些问题。它不引入共享 AI 平台、共享数据库或共享执行运行时。

## 2. 决策摘要

> **AI 进入证据到提案的价值链，但不进入审批、授权、执行与审计的信任链；OpsMesh 与 LEVEE 共享版本化契约和证据引用，不共享权力。**

具体为：

1. AI 输出只能是 `ChangeProposal`，不能直接成为 OpsMesh 可领取任务或 LEVEE 可执行计划。
2. OpsMesh 用确定性规则判断“本地任务”还是“送 LEVEE 治理”，并把高危提案交给 LEVEE。
3. LEVEE 独立编译、校验、评分并生成 `ApprovalManifest`；审批绑定执行制品，不绑定模型文本。
4. LEVEE 是 Change、审批、执行证据和变更结果的权威来源；OpsMesh 是告警、运维证据和任务执行结果的权威来源。
5. `ChangeResolution` 由 LEVEE 产生，OpsMesh 接收并保存告警侧回执；两者用同一 `resolution_id` 和内容摘要防止漂移。
6. 任何一侧不可用时都不得回退到 AI 直发生产命令；高危动作保持阻塞并显式报告依赖不可用。
7. 正式知识必须经过人工策展；单次成功、回滚和失败分别保留，不能只积累成功叙事。

## 3. 数据与事实所有权

“事实”按产生它的系统归属，不按哪个系统展示了它归属。

| 数据 | 权威来源 | 跨边界内容 |
| --- | --- | --- |
| 设备、拓扑、指标、日志、告警状态 | OpsMesh | 通过引用或有界快照提供；LEVEE 不复制原始日志 |
| 日常任务、任务执行结果、任务审批 | OpsMesh | 任务 ID 和结果摘要可进入证据引用 |
| Change、计划、计划哈希、审批、执行证据、审计链 | LEVEE | OpsMesh 只保存关联 ID、状态摘要和回执 |
| 原始 `ChangeProposal` | 发起侧（OpsMesh 或 LEVEE） | 提交后 LEVEE 保存不可变接收快照和 `proposal_digest` |
| `ApprovalManifest` | LEVEE | OpsMesh 可读，但不得改写；执行以 LEVEE 的摘要为准 |
| `ChangeResolution` | LEVEE | OpsMesh 保存告警侧回执，保留 `resolution_id` 与 `content_digest` |
| `RecommendationAssessment` | 建议展示/评估侧 | v1 不跨产品合并训练集；只交换已策展摘要 |
| AI 推理、Prompt、模型调用记录 | 调用方各自保存 | 不是审批依据；按租户、保留期和出网策略管理 |

### 3.1 Proposal 的双记录规则

- 发起侧保存原始提案，包括模型原始输出和输入证据引用。
- LEVEE 接收后保存规范化快照，计算 `proposal_digest`，并以该快照参与编译。
- 两侧记录必须共享 `proposal_id`、`tenant_id`、`proposal_digest`；字段不一致时 LEVEE 拒绝编译。
- 之后对提案的任何编辑都产生新的 `proposal_id` 或递增 `revision`，不得覆盖已提交版本。

### 3.2 Resolution 的单向权威

- LEVEE 是变更结果的权威来源；OpsMesh 不得根据本地猜测把 `failed` 改成 `success`。
- OpsMesh 可以因租户、格式、证据或审计校验失败而**降级或拒绝**回执，但不能提升结果。
- OpsMesh 的 `ack` 只表示知晓，`silence` 只表示暂时抑制；两者都不等于处理结果。
- Resolution 投递失败进入 outbox 重试；LEVEE 的本地变更结论不因投递失败而改写，告警保持未解决并显示“结果回传待重试”。

## 4. 权力矩阵

`权威` 表示拥有最终决定权；`执行` 表示可以改变目标状态；`协助` 表示只能产生输入。

| 能力 | OpsMesh | LEVEE | AI | 人 |
| --- | --- | --- | --- | --- |
| 观测设备/告警/指标/任务结果 | 权威 | 读取 | 读取引用 | 读取 |
| 诊断与证据解释 | 协助 | 协助 | 协助（必须引用证据） | 可推翻 |
| 生成 `ChangeProposal` | 协助 | 协助 | 协助（不得执行） | 可编辑/拒绝 |
| 判断本地任务还是送治理 | 权威（确定性策略） | 可复核 | 无 | 可覆盖为更严格路径 |
| 编译计划、决定目标和批次 | 无 | 权威 | 无 | 可拒绝，不可跳过策略 |
| 计算最终风险与审批等级 | 提供路由下限 | 权威（不得低于路由下限） | 只提供 `risk_hints` | 不口头降级 |
| 批准/拒绝 Change | 无 | 权威 | 无 | 唯一批准主体 |
| 执行本地低风险任务 | 权威（原任务治理） | 无 | 无 | 可发起/审批 |
| 执行高危 Change | 提供执行通道或事实 | 权威 | 无 | 批准后触发 |
| 验证结果 | 提供指标/证据 | 变更验证权威 | 可解释，不可判定成功 | 可复核 |
| 回滚/补偿 | 本地任务补偿 | Change 回滚权威 | 无 | 可发起人工回退 |
| 生成 `ChangeResolution` | 接收/校验/镜像 | 权威 | 无 | 可评估 |
| 发布正式知识 | 本域策展 | 本域策展 | 只生成候选 | 策展人批准 |

## 5. 风险路由与单调升级

OpsMesh 的路由只回答“这个提案应归哪套治理”，不替 LEVEE 决定审批等级。

确定性路由输入至少包括：

- 是否不可逆或包含破坏性动作；
- 是否触及生产数据、生产网络或高业务等级目标；
- 目标数量、批量扇出和影响半径；
- 是否具备可验证回滚/补偿；
- 当前系统健康和变更窗口；
- 动作是否在预定义低危模板白名单内。

规则：

1. 任何 AI 生成、无法证明在低危模板白名单内的生产动作，至少进入 L1 提案，不得直接创建可领取任务。
2. 路由判定为高危时，OpsMesh 必须送 LEVEE，不得保留本地 `AutoExecute` 旁路。
3. LEVEE 独立计算风险后取 `max(OpsMesh 路由下限, LEVEE 计算等级)`；LEVEE 不得把高危降成低危。
4. 模型给出的 `risk_hints`、`confidence`、`requiresConfirm` 不进入审批等级计算。
5. L3 在 v1 中未开放；未来必须另行决策，只允许预定义、可验证、可回滚的动作模板，不接受任意模型 shell。

## 6. 审批绑定

审批对象是确定性的执行制品，不是模型建议。`ApprovalManifest` 至少绑定：

- 规范化计划及其 `plan_hash`；
- 工作流、回滚方案和各自的摘要；
- 目标集合及 inventory 快照摘要；
- 策略、插件和审批规则版本；
- 凭据引用与作用域（只允许引用，不包含秘密）；
- 变更窗口、批次、并发和预算；
- 证据快照摘要、证据有效期；
- `proposal_digest` 与 `manifest_digest`。

只要上述任一执行相关字段变化，旧审批失效，必须重新编译并重新审批。模型解释文本或展示措辞变化本身不使执行审批失效，但如果它改变审批人看到的证据或执行制品，则必须重新审批。

## 7. 契约、传输与版本

- 正本位于 LEVEE `contracts/ai-change/v1/`，原因是 Change、审批和 Resolution 的语义归 LEVEE。
- OpsMesh 以版本化依赖消费，固定契约摘要并运行双向契约测试；不得自行复制一套字段定义。
- v1 使用 HTTPS + JSON。认证使用服务身份（mTLS 或短期服务令牌），租户由身份上下文推导，不从请求体信任。
- 所有写操作携带幂等键；同键同内容返回原结果，同键不同内容返回 `409 idempotency_conflict`。
- 契约对象是封闭对象：未知字段拒绝。需要新增字段时先在两仓升级消费者并提升契约版本；不得静默忽略。
- v1 不引入共享数据库、共享消息总线和共享 Agent 运行时。

## 7A. 实施默认决定（2026-11-30）

为避免实现阶段再次开一轮方案讨论，v1 固定以下默认值。若日后要偏离，必须先修订 ADR 和契约版本，不得在 PR 内临时改变。

### 7A.1 API 承载

- LEVEE 复用现有 ChangeService 的业务装配、授权、状态机和审计，不新建第二个 Change 服务。
- REST 路径固定为 `POST /api/v1/ai-change/proposals`、`GET /api/v1/ai-change/proposals/{proposal_id}`、`GET /api/v1/changes/{change_id}/approval-manifest`。
- v1 先实现 REST；gRPC 只有真实客户端需要时增加薄适配器，共用同一 schema 校验、幂等和状态转换，不复制业务逻辑。
- OpsMesh 使用既有 `POST /api/v1/alerts/{alert_id}/resolution` 接收 Resolution。

### 7A.2 跨服务认证

- 生产默认 mTLS；租户由证书主体/映射的 service identity claim 推导。
- 短期服务令牌只作为开发/实验室或暂时不能部署 mTLS 的替代，必须有过期时间、租户绑定、最小 scope 和可轮换的密钥来源。
- 密钥、证书和令牌只从环境变量或密钥服务读取，不进入 schema、日志、Prompt、样例或提交物。
- 请求体中的 `tenant_id` 只用于一致性核对，不用于提升或改变身份。

### 7A.3 Outbox 存储

- 沿用各自主 SQL 存储，不引入 Kafka/RabbitMQ/新数据库。开发可用 SQLite，生产用既有 PostgreSQL/MySQL。
- 新增 `ai_change_outbox`：`tenant_id`、`kind`、`idempotency_key`、`payload`、`payload_digest`、`state`、`attempts`、`next_attempt_at`、`lease_owner`、`lease_until`、`fencing_epoch`、`created_at`、`updated_at`。
- `(tenant_id, kind, idempotency_key)` 唯一；payload 更新不能改变既有 key 的语义，异内容同键返回冲突。
- 状态变更与 outbox 写入在同一数据库事务；worker 使用带 fencing epoch 的租约领取，禁止双 worker 重放。
- 只有确认投递完成且满足既有审计保留策略后才归档/清理；未投递、未知、重试中记录永不删除。

### 7A.4 评估与策展权限

- `recommendation:assess`：允许人工提交 `RecommendationAssessment`，不代表批准 Change。
- `knowledge:curate`：允许把候选知识发布、回退或调整适用范围。
- 两类权限都按租户和真实人类 principal 校验，不授予模型/Provider service identity；模型只能读候选和生成建议。
- 审批人、评估人、策展人可以不同，审计中保留各自身份，不能互相冒名。

### 7A.5 证据分级与出网

- 证据等级固定为 `public`、`internal`、`confidential`、`restricted`，默认 `internal`。
- `public` 仅允许公开资料；`internal` 仅可在脱敏后发送给批准的 Provider/推理服务；`confidential` 仅在显式部署 allowlist 与脱敏规则下出网；`restricted` 永不离开部署边界。
- 默认只传证据引用、摘要、必要指标和有界脱敏片段，不传完整日志、Secret、连接串或未脱敏 Prompt。
- Prompt、模型输出、证据快照、评估记录使用同一租户和保留策略；访问和转发均记审计。

## 8. 失败语义

| 失败 | 必须发生 | 禁止发生 |
| --- | --- | --- |
| AI 不可用/超预算 | 标记 AI 不可用；告警、任务、审批、执行、回滚、审计继续 | 伪造诊断、跳过审批、直接执行 |
| 证据过期/摘要变化 | 阻断基于旧证据的自动编译；要求重新取证或重新审批 | 把旧证据当作当前事实 |
| LEVEE 不可用 | OpsMesh 将提案放入 outbox，告警保持未解决 | 回退到 `autoExecute` 或本地自由命令 |
| OpsMesh 不可用 | LEVEE 治理不受影响；缺新鲜证据时拒绝 AI 自动提案 | 用过期拓扑/指标冒充实时事实 |
| 编译/策略失败 | 提案标为 `needs_repair` 或 `rejected`，不创建可执行 Change | 放宽校验让提案通过 |
| 执行失败/部分完成 | 按确定策略回滚；Resolution 如实记录 | 把回滚成功写成业务修复成功 |
| Resolution 投递失败 | outbox 重试；保留本地结论；告警显示待回传 | 用 `ack`/`silence` 伪装完成 |
| 未知结果 | 明确 `unknown`，等待对账或人工确认 | 重放非幂等动作、猜测成功 |

## 9. 交互与展示

主入口是告警详情、任务详情和 Change 详情；独立聊天页只是追问入口。展示顺序固定：

1. 机器事实与证据；
2. 模型推断及 `confidence_source`；
3. 拟变更目标、差异和影响半径；
4. 回滚与 dry-run；
5. 策略检查和审批状态；
6. 执行与验证结果。

模型置信度只有在有校准数据时才显示为数值；否则显示来源、证据覆盖和“未校准”，不得把自报百分比包装成生产事实。

## 10. 采纳影响

正面：

- 两仓不再各写一套高危审批、回滚和结果语义；
- AI 能力可以继续增强，但无法绕过治理；
- 审批、回滚和审计有可机器校验的绑定；
- OpsMesh 和 LEVEE 可以独立部署、独立演进。

代价：

- OpsMesh 需要改造 AI 执行的直接下发路径；
- LEVEE 需要落地提案接收、审批清单绑定和 Resolution 回传；
- 两侧需要维护契约测试和版本兼容；
- 初期只能做 L2，L3 需要另行评估。

## 11. 不采纳的方案

- **共享 AI 平台/统一知识库**：制造第三个事实源，扩大租户数据边界，否决。
- **继续使用 `autoExecute=true` 作为审批**：布尔开关不能绑定内容、目标、回滚和策略版本，否决。
- **模型直接决定风险等级或审批人**：模型输出不是已验证事实，否决。
- **把 OpsMesh 的高危路径全部复制到 LEVEE，或把 LEVEE 的治理复制到 OpsMesh**：双实现会漂移，否决。
- **P0 就开放 L3**：没有真实结果、回滚率和越权数据，否决。

## 12. 落地顺序

1. **P0-0 安全止血**：OpsMesh AI 修复路径停止直接创建可领取任务；`AutoExecute` 不再构成授权。
2. **P0-1 契约与接线**：落地 v1 schema、提案接收、Resolution 回传、outbox 与契约测试。
3. **P0-2 学习收口**：LEVEE 学习器改为候选 → 人工策展 → 发布。
4. **P1 单一价值切片**：MySQL 复制延迟闭环；全程 L2，人工审批。
5. **P2 再评估有限自动化**：只有真实评估和回滚数据达标后才讨论 L3。

具体任务、依赖和验收见 [`docs/plans/ai-change-p0-p1-2026-11.md`](../plans/ai-change-p0-p1-2026-11.md)。
