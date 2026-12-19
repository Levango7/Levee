# LEVEE 恢复能力矩阵（Recovery Capability Matrix）

| 元信息项 | 内容 |
| --- | --- |
| 文档标题 | LEVEE 恢复能力矩阵 |
| 文档类型 | 参考（恢复能力的对外口径） |
| 日期 | 2026-12-20 |
| 关联 | `internal/rollback/recovery.go`、`internal/rollback/manager.go`、`internal/wiring/snapshotter.go`、`docs/leveelang-spec.md` §7、`docs/mysql-schema-restore-2026-11.md`、`docs/pg-schema-restore-2026-11.md` |
| 生成 | 第 2 节动作表由 `internal/docgen` 生成；CI 的 `go run ./internal/docgen -check` 会校验本文件 |

> 一句话：LEVEE 没有「任意步骤都能自动撤销」的能力。**自动回滚执行的是计划里已经声明的补偿**——
> 作者写的 undo steps，或快照恢复；没有声明就没有恢复。

## 1. 是否回滚、怎么回滚：运行时的真实分支

来自 `internal/rollback/manager.go`（每个 target、每个已执行 step，逆序）：

1. **没有 `rollback` 声明** → 该 step 记为 skipped，原因 `no rollback spec`。这是
   **compensation gap（补偿缺口）**，不是「无需回滚」；失败 run 的回滚 verdict 不得声称干净回滚。
2. **`strategy: snapshot`** → 只做快照恢复，**不执行** `rollback.steps`（二者互斥，作者声明了
   undo steps 也不会跑）。
   - 没有安装 snapshot restore 回调 → skipped，原因 `snapshot restore not wired`，不会降级为 undo。
   - 快照没有 payload（例如 `snapshot_paths` 为空、动作也不是 `mysql.query` / `pg.query`）→
     采集的是一个 **audit-only 记录**；restore 会明确报错（`no payload to restore`），
     不会被算作已补偿（2026-12-20 前它返回 nil，会被误记为成功——现已 fail-closed）。
3. **其他 strategy（`undo-action` / `config-revert` / 未填）** → 按声明顺序执行
   `rollback.steps` 里的 undo 步骤；`steps` 为空等同于没有实际撤销命令。
4. **`rollback.on_failure: manual`（workflow 级）** → 失败时执行器**不发**任何补偿指令，保留已应用
   状态等操作员手动触发（`RollbackChange` / `levee rollback`）；该手动路径与自动路径共用同一份
   快照 store 与同一组 undo 声明。
5. **`Irreversible` 判定不改变上面四条**。回滚 manager 不读 `plan.PlanStep.Irreversible`；
   wiring 用的是 `WithWhitelistAll()`。不可逆判定只用于 `allow_irreversible` 编译白名单与审批升档；
   `LE108` 是对「不可逆且没有任何补偿声明」的**警告**。**「不可逆」不等于「回滚时跳过」**。

## 2. 内置动作一览（生成）

下表只覆盖**内置模块**。运行期插件的 action 不在表内：按插件 manifest 的三态分类（破坏性 / 可逆 /
未分类，未分类按不可逆处理），其恢复完全取决于作者声明的 undo / snapshot。任意动作都可以声明
`snapshot_paths`（平台按路径逐字节采集）或 `rollback.steps`（作者自己写撤销命令）；「—」列的意思是
**该动作没有动作级的内置前像采集**，不是「这个动作不能快照」。

<!-- BEGIN GENERATED: action-recovery -->
<!-- 本块由 internal/docgen 从执行器动作注册表 / dsl 不可逆词表 / rollback.BuiltinSnapshotDomain 生成；请勿手编。 -->
<!-- 刷新：go run ./internal/docgen -->
| 动作 | 天然不可逆 | `strategy: snapshot` 时的内置前像采集 |
| --- | --- | --- |
| `file.copy` | 否 | —（只能靠声明的 `snapshot_paths`） |
| `file.delete` | **是** | —（只能靠声明的 `snapshot_paths`） |
| `file.exists` | 否 | —（只能靠声明的 `snapshot_paths`） |
| `file.template` | 否 | —（只能靠声明的 `snapshot_paths`） |
| `mysql.preflight` | 否 | —（只能靠声明的 `snapshot_paths`） |
| `mysql.pt_osc` | **是** | —（只能靠声明的 `snapshot_paths`） |
| `mysql.query` | 否 | `mysql.schema_snapshot`（仅 DDL-only 步骤） |
| `mysql.replica_switch` | **是** | —（只能靠声明的 `snapshot_paths`） |
| `mysql.schema_restore` | 否 | —（只能靠声明的 `snapshot_paths`） |
| `mysql.schema_snapshot` | 否 | —（只能靠声明的 `snapshot_paths`） |
| `mysql.schema_undo` | 否 | —（只能靠声明的 `snapshot_paths`） |
| `pg.preflight` | 否 | —（只能靠声明的 `snapshot_paths`） |
| `pg.query` | 否 | `pg.schema_snapshot*`（按表：DDL / 行 / 混合） |
| `pg.schema_restore` | 否 | —（只能靠声明的 `snapshot_paths`） |
| `pg.schema_restore_db` | 否 | —（只能靠声明的 `snapshot_paths`） |
| `pg.schema_snapshot` | 否 | —（只能靠声明的 `snapshot_paths`） |
| `pg.schema_snapshot_db` | 否 | —（只能靠声明的 `snapshot_paths`） |
| `pg.schema_snapshot_ddl` | 否 | —（只能靠声明的 `snapshot_paths`） |
| `pg.schema_snapshot_full` | 否 | —（只能靠声明的 `snapshot_paths`） |
| `pg.schema_snapshot_full_db` | 否 | —（只能靠声明的 `snapshot_paths`） |
| `pg.schema_undo` | 否 | —（只能靠声明的 `snapshot_paths`） |
| `pg.schema_undo_apply` | 否 | —（只能靠声明的 `snapshot_paths`） |
| `pkg.install` | 否 | —（只能靠声明的 `snapshot_paths`） |
| `pkg.remove` | **是** | —（只能靠声明的 `snapshot_paths`） |
| `pkg.upgrade` | 否 | —（只能靠声明的 `snapshot_paths`） |
| `shell.exec` | 否 | —（只能靠声明的 `snapshot_paths`） |
| `shell.script` | 否 | —（只能靠声明的 `snapshot_paths`） |
| `svc.disable` | 否 | —（只能靠声明的 `snapshot_paths`） |
| `svc.enable` | 否 | —（只能靠声明的 `snapshot_paths`） |
| `svc.reload` | 否 | —（只能靠声明的 `snapshot_paths`） |
| `svc.restart` | 否 | —（只能靠声明的 `snapshot_paths`） |
| `svc.start` | 否 | —（只能靠声明的 `snapshot_paths`） |
| `svc.stop` | 否 | —（只能靠声明的 `snapshot_paths`） |
| `user.add` | 否 | —（只能靠声明的 `snapshot_paths`） |
| `user.modify` | 否 | —（只能靠声明的 `snapshot_paths`） |
| `user.remove` | **是** | —（只能靠声明的 `snapshot_paths`） |
<!-- END GENERATED: action-recovery -->

读法：

- **天然不可逆**（**是**）是 `internal/dsl/inherent_irreversible.go` 的词表（5 个：`pkg.remove`、
  `file.delete`、`user.remove`、`mysql.replica_switch`、`mysql.pt_osc`）：作者未显式声明也判为不可逆；
  需 `allow_irreversible` 白名单，并把审批下限抬到 high。
- **内置前像采集**只在 `strategy: snapshot` 时生效：`mysql.query` 只有 DDL-only schema 捕获；
  `pg.query` 按受影响的表捕获 schema / 行 / 混合负载。其他动作的 snapshot 只能依赖作者的
  `snapshot_paths`。

## 3. 各数据域能恢复什么、不能承诺什么

| 数据域 / 机制 | 前像从哪来 | 能恢复 | 明确不承诺 / 会拒绝 |
| --- | --- | --- | --- |
| 文件路径（任何动作 + `rollback.snapshot_paths`，或 run 级 `snapshot {}`） | apply 前逐字节读取声明路径 | 恢复这些路径（step 级每 (target,step) 一次；run 级在首个 batch 前一次性采集、补偿后恢复） | 未声明的路径、进程内存/连接状态、外部副作用（已发的通知、调过的 API）、数据库（除非另有 DB 捕获） |
| `mysql.query` + `strategy: snapshot` | `mysql.schema_snapshot`（按表 canonical `SHOW CREATE TABLE`） | DDL-only：目标表缺失时重建并逐字校验；或在 `mysql.schema_undo` 生成器支持的差异子集内就地 undo（列/索引等；外键、表选项变更会被拒绝） | **DML、DDL+DML 混合、DBDDL、影响面不完整的 SQL 在捕获前就拒绝**；现存表时 `schema_restore` 不覆盖（绝不 DROP 重建）；行数据；触发器/跨表副作用 |
| `pg.query` + `strategy: snapshot` | `pg.schema_snapshot_ddl` / `_full` / 按表组捕获（`levee.pg.*/v1`）；整库基线另走 `pg.schema_snapshot_full_db` | 缺表 schema 重建；纯 DML 的 `allow_existing` 行基线恢复；DDL+DML 混合按表；受限的就地 undo（列/索引/约束/拥有序列增删等，见 `docs/pg-schema-restore-2026-11.md`） | 继承/视图/库级 DDL/自定义 IDENTITY 序列选项；带用户触发器的**按表** full-DML 路径拒绝（需整库基线路径）；库级一致性快照；不完整/不可读 SQL 拒绝；跨表（组外）依赖 |
| 作者 undo（任何动作） | 作者写的 `rollback.steps` | 按作者命令执行；结果进 ledger / 审计；非 `idempotent: true` 的 undo 在补偿不确定时会被拒绝重跑 | 平台不验证 undo 的语义正确性；作者写错就是写错；undo 也可能失败 |
| 上述 5 个天然不可逆动作 | — | 只有作者显式写了 undo 或 snapshot 才会尝试恢复 | 「不可逆」本身不生成任何补偿；没有声明 = compensation gap |
| 插件动作 | 作者声明 / 插件自带 | 取决于作者声明与插件实现 | 未分类按不可逆；不在本表 |
| 快照缺失/丢失/无 payload | — | 显式 skipped 或 failed | 不会静默变成「回滚成功」 |

## 4. 本次订正的旧文字

`docs/leveelang-spec.md` §7.2 与 `docs/levee-design.md` §4.4.6.1 此前写：
「不参与自动回滚：回滚协议跳过该动作，仅回滚可逆部分」与「强制 snapshot 回滚…」。这些说法在代码里
**没有实现**（`internal/rollback` 不读 Irreversible；wiring 用 `WithWhitelistAll`；snapshot 策略与
前像采集依赖作者声明与动作域）。本次按代码事实订正那两条规范文字——不再承诺不存在的「自动跳过」
或「强制 snapshot」。

## 5. 仍存在的缺口（如实）

- 只有 `mysql.query` 与 `pg.query` 有动作级的前像采集；其余动作的 snapshot 全靠作者把路径写对。
- 没有「自动生成 undo 步骤」的通用能力（D-5 的各切片是显式动作，不是自动推断）。
- 没有对 undo 正确性的验证，也没有「回滚后与 before-image 逐格比对」的通用断言；只有回滚后
  门禁（`verify_after`，默认 opt-in）与各恢复动作自己的逐字校验。
- 上述边界是**计划声明层的分类**；某个动作的真实回放证据级别另见 `docs/compatibility-matrix.md`。
