# ADR-014：PG undo 维持拒绝列重命名与触发器函数重定义

| 元信息项 | 内容 |
| --- | --- |
| 日期 | 2026-12-19 |
| 状态 | 接受（Accepted，维持既有 fail-closed 边界的决策记录） |
| 关系 | 约束 `internal/executor/modules/pg/undo.go` 的 `refuseProbableRename` 与新增的 `refuseFunctionChange`；与 `docs/blocked-items.md` D-5 行一致 |
| 上游 | `docs/pg-schema-restore-2026-11.md`、`docs/blocked-items.md` D-5 行、`ADR-015` |
| 下游 | 无动作面变化、无 docgen 计数漂移（仅新增一条 fail-closed 守卫与对应测试） |

## 1. 背景

`pg.schema_undo` 从 before/after 两份 `pg_dump --schema-only` 快照生成就地逆向 DDL。其安全子集已覆盖列增删、索引增删/重定义、约束增删/重定义、拥有序列增删、序列选项修改、所有权附着/分离/重指向、触发器定义增删/重定义，以及列的非空与默认值就地子集。本 ADR 评估两条剩余边界并记录结论：**列重命名**与**触发器函数重定义**均维持 fail-closed 拒绝。

## 2. 评估

### 2.1 列重命名：无法与「删 A 加 B」区分，反转会销毁数据

快照只记录列名与定义，不记录重命名事件。当 before 仅有列 `A`、after 仅有列 `B` 且二者定义（类型、非空、默认、约束）完全一致时，`refuseProbableRename` 将其判为「可能重命名」并拒绝。反转的唯一安全语义是 `ALTER TABLE RENAME COLUMN`，但快照里没有重命名信号，无法把它与「真实删除 A 并新增同定义 B」区分开。若按 DROP(B)+ADD(A) 反转，会**销毁被重命名列的数据**——正是 undo 存在要杜绝的假成功。维持拒绝。

### 2.2 触发器函数重定义：可执行对象，生成器不发射 CREATE/DROP FUNCTION

触发器函数是可执行对象，其函数体可含任意 SQL。生成器刻意**从不发射 `CREATE FUNCTION` / `DROP FUNCTION`**（`recreateDroppedTriggers` 头注与 `requireTriggerFunction` 均以此为由拒绝），因此函数的新增、删除、重定义都不在可逆子集内：

- 函数被**重定义**：回放 before `CREATE OR REPLACE FUNCTION` 意味着注册任意旧函数体，且函数可能被触发器、视图、默认值、生成列、其他函数引用，爆炸半径远超派生元数据对象（索引/默认值/所有权）。
- 函数被**删除**：反转需要 `CREATE FUNCTION`，越出安全子集。
- 函数被**新增**：反转需要 `DROP FUNCTION`，同样越出安全子集。

更关键的是，此前存在一条**静默漏判**：当触发器本身未变、仅其函数被重定义时，`recreateDroppedTriggers` 不重建该触发器（触发器文本未变），也没有任何函数级 diff，`GeneratePGUndo` 会返回空或部分 undo，声称回滚完成却把函数留在 after 状态——假成功。新增 `refuseFunctionChange` 守卫在生成早期对「任意被捕获函数的新增/删除/重定义」一律拒绝，关闭该洞。

### 2.3 哲学一致

`undo.go` 头注明示「trigger function add/drop/redefinition … refused, never guessed」。本 ADR 与该声明一致，并用守卫把它从「触发器重建路径的局部拒绝」提升为「全函数面拒绝」。

## 3. 决策

**维持拒绝。**

1. 列重命名继续由 `refuseProbableRename` fail-closed 拒绝，不生成 `DROP COLUMN` + `ADD COLUMN` 反转。
2. 触发器函数的新增/删除/重定义继续拒绝；新增 `refuseFunctionChange` 守卫在 `GeneratePGUndo` 早期对任意函数面变化拒绝，关闭「触发器未变 + 函数变」的静默漏判。

### 3.1 复审条件

出现下列任一明确需求时重开设计：

1. 捕获期记录**重命名事件**（使列重命名可被高置信识别并反转为 `RENAME COLUMN`）；
2. 明确要求函数体重放，并有依赖面（触发器/视图/默认值/生成列/其他函数）的完整依赖图与回放证据；
3. 真实用户要求「DDL 自动回滚」覆盖列重命名或函数重定义，而非「由作者写 undo」。

### 3.2 既有钉死

- `TestGeneratePGUndoColumnRenameRefused`（`undo_test.go`）断言列重命名被拒（`probable column rename`）；`TestGeneratePGUndoDropAddDifferentDefsStillInverted` 钉死真实 drop+add 仍可逆。
- `TestGeneratePGUndoTriggerRecreateRefusedWhenFunctionChanged` 与新增 `TestGeneratePGUndoTriggerUnchangedFunctionChangedRefused` 断言函数重定义被拒（`trigger function redefinition`）；`TestGeneratePGUndoTriggerAddedIsDropped` / `TestGeneratePGUndoTriggerDroppedBeforeConstraints` 更新为断言「新增触发器连同其函数」整体被拒。
