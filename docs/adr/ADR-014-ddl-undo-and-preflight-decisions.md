# ADR-014：DDL 自动 undo 的语义边界与强制 pre-apply 预检

- 状态：接受（2026-12-21）
- 关联：`docs/blocked-items.md` D-5 / D-7；`internal/plan/preflight_steps.go`；
  `internal/wiring/snapshotter.go`；`internal/executor/modules/{mysql,pg}/undo*.go`

## 背景

D-5 和 D-7 各自都有一半已交付，长期停在「等产品决策」：

- D-5：schema 快照已是证据，undo 生成器也已落地多刀；缺的是**快照的存放/还原语义**与
  **生成器的方言和安全边界**的正式决定。
- D-7：`mysql.preflight` / `pg.preflight` 动作与结构化解析已可用；缺的是**不可由作者遗漏的
  自动 pre-apply 钩子**。

本文把这两件事一次说清并给出落地方式。

## D-5 决定：快照语义与 undo 边界

1. **快照默认只是证据。** `mysql.schema_snapshot*` / `pg.schema_snapshot*` 的输出进入
   step 证据；没有 `rollback.strategy: snapshot` 的步骤，不会因为做过快照就自动获得恢复资格。
2. **自动 undo 的唯一入口是步骤级 `rollback.strategy: snapshot`**，只对内置的
   `mysql.query` / `pg.query` 生效（`rollback.BuiltinSnapshotDomain`）。snapshotter 在步骤
   执行前捕获 before（MySQL=SHOW CREATE TABLE；PG=DDL，DML/混合场景按已有 `capturePGSchema`
   规则补行级 before-image），执行后捕获 after（仅 PG/MySQL 的 DDL 部分）。Undo 基准就是这对
   before/after 快照，**不读语句文本猜逆向**。
3. **作用域按 (change, target, step, phase) 绑定**：恢复只取同一 change、target、step 的
   最新 before 快照，与同一 (change, target, step) 的 after 配对；不跨 change/target/step
   复用。重跑以最新捕获为准（同键新快照覆盖旧快照），旧捕获不参与自动恢复。
4. **还原选择**（按现有实现）：
   - 表仍在 → 生成最小逆 DDL。MySQL 走 `mysql.schema_undo` 后逐句执行；PG 走
     `pg.schema_undo_apply`（单个事务，原子全成或全败）。
   - 表已不存在 → 用 before 快照整表重建（`schema_restore`）；PG 的整表行恢复只在 schema
     先还原、且当前结构符合基线时执行。
   - 缺 payload（audit-only 快照）、缺 after、生成器拒绝、快照不可读 → **显式错误**，不得
     把 no-op / 部分恢复记成补偿成功。
5. **冲突与部分失败**：
   - 不尝试把窗口内的外部并发改动自动合并进 undo。若 live 状态已偏离 after 快照，生成器或
     数据库会拒绝；PG 的 undo 事务整体回滚，报告失败。MySQL DDL 无法单事务（隐式提交），
     失败时按实际已执行语句记录失败，需人工对账；不宣称原子。
   - 多步骤/多表各自记账，失败的那个补偿记 failure/gap；run 不因部分成功而算成功，也不自动
     重试或跨步骤再试。没有 rollback 声明的步骤仍记 compensation gap。
6. **生成器安全边界**：只做 before→after 的声明式 diff，只生成**可证明的逆**；遇到不能可靠
   反转的结构（列类型/重命名/重排、分区/表级变化、触发器函数/序列 START、不可读快照、
     方言未知等）一律拒绝，**宁可让作者手写 undo 也不猜**。`pg.schema_undo_apply` 只接受
   生成器输出，不能送作者 SQL。
7. **未承诺**：跨 change/跨方言快照复用、把任意快照升级成全库基线、自动合并 schema 漂移、
   MySQL 全表行 before-image 自动恢复（PG 已有 `pg.schema_snapshot_full` /
   `pg.schema_restore` 路径）。这些不在 D-5 的本次决策范围内；遇到即按 fail-closed 处理。

因此，D-5 原先登记的「两项产品决策」按上述条款关闭；仍被生成器拒绝的构造是**已知的
fail-closed 边界**，不是悬而未决的决策。

## D-7 决定：自动、不可遗漏的 pre-apply 预检

1. **在计划生成阶段自动插入 preflight 步骤。** `plan.Generator.Generate` 在 `convertSteps`
   前遍历 `orderedSteps`；对每个 `mysql.query` / `pg.query` 中 `ReviewableSQL` 可识别、且
   影响面有表的步骤，紧邻其前插入
   `Name = <原步骤名>__levee_preflight`（冲突时末尾追加 `_`）的 `<module>.preflight` 步骤。
2. **表从哪里来**：复用 SQL 审核同一遍解析的静态影响面
   （`sqlreview.Review` / `ReviewPostgres` 的 `Impact.Tables`）。**跳过**本批 `create` /
   `rename` 的目标（变更前不存在，EXPLAIN 会误伤建表/改名迁移）；`Impact.Incomplete`
   （SR-01 的 partial 读取）不猜表、不生成 preflight。表名排序稳定，便于 plan hash 复算。
3. **参数**：`tables` + 原 query 的 `database/host/port/user`（PG 另加 `schema`）；**不复制**
   `password`（preflight 拒绝密码参数，凭据走目标端客户端配置）。
4. **不可绕过**：preflight 是真正的 `PlanStep`，所以在 plan 制品里、被 `plan_hash` 覆盖、
   随审批展示与哈希；它先于 query 步骤执行，失败后该闭包不会派发 query。作者自己写的
   preflight 不会让系统省略自动步骤（自动步骤是额外保证）。去/改自动步骤 = 改计划 =
   重新审批。
   - **边界**：本次决策之前已批准/保存的旧计划没有自动 step；升级后需要重新生成计划才会
     带上。手动回滚不经过这条前向 preflight。
5. **证据与失败**：preflight 的 stdout（估算声明 + 结构化 JSON）成为该 step 的 run 证据
   （`Changed=false`）。参数错/表不存在/非零退出/空输出/解析失败 = step 失败 → 后续 query
   不执行；没有数字就不给数字，锁时长仍明确不报。
6. **没有锁时长**：EXPLAIN/catalog 只能给行数与计划估算，本决策不改变这一点。

## 后果

- D-7 之后，作者不再需要记得为每条 query 写 preflight；每有 preflight 表的一个 query
  步骤会多一个只读步骤（因此审批里的 step 数、plan hash、run 步骤数会增加）。这是有意
  的：预检结果才可审计、不可被绕过。
- D-5 之后，快照不会被隐性升级为「任意可还原基准」；自动 undo 仅服务声明了
  `strategy: snapshot` 的同一步骤，冲突与部分失败按 fail-closed/人工对账处理。
- 真正未做且在此外部性的只剩：国产库取证（D-7 已记）、超出安全边界的 undo 构造，以及
  生产 HA 验收等其它 blocked-items。

## 验证落点

- `internal/plan/preflight_steps_test.go`：MySQL / PG 自动 preflight 步骤、参数透传、
  过滤 create/rename/incomplete、顺序与唯一命名。
- `internal/executor/modules/{mysql,pg}/undo*_test.go`：生成器边界与 undo apply 的既有测试。
- 自动 preflight 生成的所有计划仍过既有 `internal/plan` 与 `internal/wiring` 套件。
