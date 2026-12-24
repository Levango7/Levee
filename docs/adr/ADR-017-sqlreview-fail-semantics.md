# ADR-017：SQL 审核剩余缺口的严重度边界

- 状态：已接受（Accepted，2026-12-25）；D-17.1 / D-17.2 / D-17.3 均取推荐选项 A（保持 warn）
- 关联：`docs/sql-review-counterexamples.md` §3、issue #633、ADR-011（首销楔子：MySQL/PostgreSQL 核心库高危变更）
- 涉及：`internal/sqlreview/`、`internal/wiring/snapshotter.go`、`internal/wiring/sqlreview_gate.go`、`internal/plan/review_steps.go`

## 决定（2026-12-25）

owner 于 2026-12-23 的接续会话里确认 **A0 + B0**：INSERT 不新增 fail 级规则；不引入 snapshot 上下文例外（SQL 审核结论保持纯 SQL 决定）。该授权与本 ADR 三项推荐一致，本 ADR 据此定为**已接受**：

- **D-17.1 → A**：MySQL `ALTER TABLE` / `CREATE INDEX` 保持 **SR-08 warn**（不新增 fail 规则）；
- **D-17.2 → A**：MySQL CTAS / LIKE 保持 **SR-01 warn**（部分解析 + 形态点名）；
- **D-17.3 → A**：INSERT 保持 **SR-13 warn**，不新增 fail 级规则。

后果：规则数仍 23、语料仍 56；不改任何规则行为、测试或语料。重新评估触发条件见各节。

## 背景

`internal/sqlreview` 现有 23 条规则（SR-01..SR-23），反例语料 56 条（31 MySQL / 25 PostgreSQL）。
issue #633 的本地可做项只剩三处已登记缺口；它们的共同点是**严重度（warn / fail）取决于产品语义，而不是解析能力**：

| 缺口 | 当前行为 | 卡点 |
| --- | --- | --- |
| MySQL `ALTER TABLE ...`（含 DROP 子句）/ `CREATE INDEX` | SR-08 warn | 内嵌语法（MySQL 5.7 冻结）只暴露 action 与 table，不暴露子句体；PR #654 已用 tokenizer 在文案中点名 DROP 子句，但未升 fail |
| MySQL `CREATE TABLE ... AS SELECT` / `LIKE` | SR-01 warn（部分解析） | strict parse 失败后只报 SR-01 warn 且不跑前缀规则；PR #655 已点名形态 |
| `INSERT`（顶层 / CTE） | SR-13 warn（无列名 VALUES 形态）；无 fail 级规则 | INSERT 没有 WHERE 式静态判据；PG 修改型 CTE 的 INSERT 已有 SR-13 warn（PR #635） |

## 约束（升 fail 前必须知道的事实）

1. **plan 期 fail 阻断**：`internal/wiring/sqlreview_gate.go:62-64` 对 `VerdictFail` 返回 `sqlreview.ErrReviewFailed`，计划无法生成；warn 则写入 plan artifact 并由 plan_hash 绑定（`internal/plan/review_steps.go` 头部注释）。
2. **snapshotter 对 fail 同样阻断**：`internal/wiring/snapshotter.go:652-657`（MySQL）与 `:704-710`（PG）在捕获 schema 快照前调用 `sqlreview.Review*`，fail 直接返回错误。
3. **MySQL in-place schema undo 路径依赖 ALTER DROP 通过审核**：`internal/wiring/snapshotter_schema_test.go:152` 的 `TestSnapshotterSchemaUndoInPlace` 用 `ALTER TABLE users DROP COLUMN name, ADD COLUMN age int NOT NULL`（`schemaStep` 固定 `rollback.strategy: snapshot`，同文件 :107-113）。若 SR-08 升 fail，该测试在 capture 阶段即失败，等价于砍掉已交付的 MySQL in-place schema undo 路径。
4. **CTAS / LIKE 当前本就不能快照恢复**：strict parse 失败使 `Impact.Incomplete=true`（`internal/sqlreview/review.go:204-210`），`internal/wiring/snapshotter.go:659-661` 已拒绝此类步骤的 schema 快照；升 fail 不会进一步破坏快照路径，但会在 plan 期阻断所有 CTAS 步骤（含合法的迁移初始化写法）。
5. **语料回归钉**：`internal/sqlreview/testdata/counterexamples.json` 中 ALTER DROP（:475）、AS SELECT（:493）、LIKE（:502）三条 `why` 明确写着「stays warn」；升 fail 需同步改 verdict 与文档 §3。
6. **规则实现位置**：SR-08 定义在 `internal/sqlreview/rules.go:97-106`，SR-13 在 `:148-157`；SR-01 部分解析在 `internal/sqlreview/review.go:351-393`，ALTER DROP 文案在 `:225-233`，tokenizer 在 `:245-268`，CTAS/LIKE 形态在 `:270-315`。

## 决策（2026-12-25 已拍板）

### D-17.1 MySQL ALTER / CREATE INDEX：保持 warn，不新增 fail 规则

**决定：选项 A（推荐并采纳；2026-12-25）。**

- **A（推荐）保持现状**：SR-08 warn + PR #654 的 DROP 子句文案提示。理由：升 fail 会同时触发约束 1/2/3，破坏已交付的 MySQL in-place snapshot undo 路径；warn 已进 plan artifact 与审批视图，且文案点名 DROP 子句。不改规则、不改语料、不改测试。
- **B 上下文感知豁免**：新增「带 `strategy: snapshot` 的步骤允许破坏性 ALTER」的审核入口（plan 期与 snapshotter 两处都要传策略），其余 ALTER DROP 升 fail。需要改 `plan.ReviewSteps` / `wiring.reviewWorkflowSQL` 的输入、plan_hash 语义与 snapshotter 调用点，属独立立项，非本轮范围。
- **C 直接升 fail**：否决——会破坏 `TestSnapshotterSchemaUndoInPlace` 与现有 MySQL in-place undo 路径。

**重新评估触发条件**：真实用户/安全评审要求「无 snapshot 的破坏性 ALTER 必须阻断」，或 B 方案立项。

### D-17.2 MySQL CTAS / LIKE：保持 warn

**决定：选项 A（推荐并采纳；2026-12-25）。**

- **A（推荐）保持现状**：SR-01 warn + PR #655 的形态点名。理由：CTAS / LIKE 在真实迁移脚本中是合法初始化写法；plan 期 fail 会误伤；快照路径已因 `Impact.Incomplete` 拒绝（约束 4），不存在「快照误称可恢复」的风险。
- **B 仅 CTAS 升 fail、LIKE 保持 warn**：语义上更贴近「复制行 vs 克隆定义」，但会阻断 `CREATE TABLE ... AS SELECT` 的初始化/备份写法；需先有真实需求证据。若拍板 B，需新增规则或让 SR-01 在 CTAS 形态下升 fail，并改语料 verdict 与 §3 文档。
- **C 全部升 fail**：否决——LIKE 不复制行，风险被高估。

**重新评估触发条件**：真实试点出现「CTAS 未拦截导致事故」的证据。

### D-17.3 INSERT：不新增 fail 级规则

**决定：选项 A（推荐并采纳；2026-12-25）。**

- **A（推荐）保持 SR-13 warn**（无列名 VALUES 形态；PG 修改型 CTE 的 INSERT 同样 warn）。INSERT 没有 WHERE 式静态判据；fail 规则会误伤 seed / 批量导入。
- **B 新增 fail 判据**：无证据支撑，否决。

**重新评估触发条件**：出现可静态判定的高危 INSERT 形态（如无列名且无主键约束）并有真实事故证据。

## 后果

- 三项均按推荐拍板（2026-12-25）：`docs/sql-review-counterexamples.md` §3 的「已知缺口」保持现状并链接本 ADR；issue #633 中「documented SQL-review gaps」关闭为「已决策：保持 warn」。
- 若将来改判 D-17.1 B：另开 ADR / PR，改动面见上；不在本 ADR 实施。
- 规则数仍 23、语料仍 56，不改任何测试或行为。

## 被否方案

- 直接升 fail（D-17.1 C）：破坏已交付 undo 路径（约束 3）。
- 把 `other-admin` 整体升 fail：会误伤 `COPY ... FROM STDIN` / `VACUUM` 等，已在 SR-23 明确排除。
