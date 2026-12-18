# ADR-012：PG undo 维持拒绝列类型修改

| 元信息项 | 内容 |
| --- | --- |
| 日期 | 2026-12-18 |
| 状态 | 接受（Accepted，维持既有 fail-closed 边界的决策记录） |
| 关系 | 约束 `internal/executor/modules/pg/undo.go` 的 `columnReverseDDL`；与 `docs/blocked-items.md` D-5 行「列类型修改仍拒绝」一致 |
| 上游 | `docs/pg-schema-restore-2026-11.md`、`docs/blocked-items.md` D-5 行 |
| 下游 | 无（无生成器代码、无动作面、无 docgen 计数变化） |

## 1. 背景

`pg.schema_undo` 从 before/after 两份 `pg_dump --schema-only` 快照生成就地逆向 DDL。其安全子集目前覆盖列增删、索引增删、约束增删/重定义、拥有序列增删、序列选项修改、所有权附着/分离、触发器定义增删，以及列的非空与默认值就地子集。**列类型修改被 fail-closed 拒绝**（`undo.go` 头注与 `columnReverseDDL`：`type changed … type inversion is not in the safe subset`）。

本 ADR 评估「是否放开列类型反转」并记录结论：维持拒绝。

## 2. 评估

### 2.1 逆向 cast 必须无损且可推导

undo 执行的是 `ALTER COLUMN c TYPE <before.typeText>`，把当前（after 类型）数据 cast 回 before 类型。before 类型文本已在 before 快照里（`parseColumnDef` 可提取），**信息可推导**；真正的约束是**安全**：

1. 逆向不得需要显式 `USING` 表达式（生成器不合成 USING，跨族修改一律需要）。
2. 逆向 cast 不得静默改数据。

### 2.2 价值与安全不对称

按「正向修改 → 逆向（undo 执行）」方向核对 PostgreSQL cast 语义：

| 正向修改（before→after） | 逆向（after→before） | 判定 |
| --- | --- | --- |
| `varchar(128)→varchar(64)`（收窄） | `varchar(64)→varchar(128)`（加宽） | 可逆 |
| `text→varchar(n)`（收窄） | `varchar(n)→text`（加宽） | 可逆 |
| `bigint→integer`（收窄） | `integer→bigint`（加宽） | 可逆 |
| `numeric(p',s')→numeric(p,s)`（收窄，p'≥p,s'≥s） | 反向加宽 | 可逆 |
| `int→bigint` / `varchar(64)→varchar(128)`（**加宽**） | **收窄** | 拒绝 |
| `text→varchar(n)` 的逆向为加宽，但 `varchar(n)→text` 的正向加宽其逆向 `text→varchar(n)` **静默截断** | 收窄 | 拒绝 |
| 跨族（`integer→text` 等） | 需 `USING` | 拒绝 |
| `timestamp→timestamptz` | 时区语义歧义 | 拒绝 |

关键结论：**能安全放开的只有「正向收窄」这一少数方向**；真实迁移里常见的是正向加宽（`varchar(64)→varchar(128)`、`int→bigint`），其逆向是收窄，必须拒绝。放开后覆盖的恰是少数方向，常见方向仍 fail-closed，收益薄。

更严重的是字符族收窄逆向（`text→varchar(n)`、`varchar(m)→varchar(n)`）在 PostgreSQL 赋值 cast 中**静默截断**，不报错——这正是 undo 存在要杜绝的「假成功」。整数族收窄逆向（`bigint→integer`）虽在溢出时运行时报错（apply 期 fail-closed），但要同时安全就得按族定不同规则，规则不一致且复杂。

### 2.3 职责重叠

列类型修改后的**数据**还原已由整表/整库 full-DML 快照恢复路径（`pg.schema_snapshot_full` / `pg.schema_snapshot_full_db` + `pg.schema_restore`）承担；`pg.schema_undo` 是纯 DDL 面。为 DDL 面加类型反转只恢复「类型文本」，恢复不了被截断的数据，反而容易给出「已回滚」的错觉。

### 2.4 哲学一致

`undo.go` 头注明示「type changes … refused, never guessed」。放开会引入类型解析器、族相关允许表与方向规则，新增失败面，对抗 fail-closed 哲学。

## 3. 决策

**维持拒绝。** `columnReverseDDL` 对 `before.typeText != after.typeText` 继续 fail-closed，不生成 `ALTER COLUMN TYPE`。无生成器代码、无动作面变化、无 docgen 计数漂移。

### 3.1 复审条件

出现下列任一明确需求时重开设计：

1. 捕获期记录**逆向 `USING` 表达式**（使跨族修改可无损反转）；
2. 明确要求「按族加宽且字符族收窄一律拒绝」的部分放开，并有对应回放证据；
3. 真实用户要求「DDL 自动回滚」覆盖列类型修改，而非「由作者写 undo」。

### 3.2 既有钉死

`TestGeneratePGUndoColumnChangeRefused`（`undo_test.go`）已断言列类型修改被拒（`not in the safe subset`），另有 collate/rename 变体。本 ADR 不改动这些测试。
