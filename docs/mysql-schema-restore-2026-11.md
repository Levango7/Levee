# MySQL schema 恢复切片（2026-11-22）

| 元信息项 | 内容 |
| --- | --- |
| 范围 | `mysql.schema_restore` + 既有 rollback snapshotter 接线 |
| 目标 | 用一条真实、非破坏的恢复路径证明「变更前快照可用于恢复」，而不是只用于展示 |
| 边界 | MySQL、DDL-only、仅目标表不存在时重建；**不含行数据恢复，不含 PG 内省恢复** |

## 1. 恢复契约

一次恢复必须依次满足：

1. 快照是**一条完整的 CREATE TABLE**，且表名与恢复目标完全一致；多语句、DROP、ALTER、不可读前缀全部拒绝。mysql 客户端输出中的 `\n`、`\t`、反斜线等转义先按顺序解码，再做校验。
2. 目标表在恢复时**不存在**。只要表仍存在，就拒绝继续，绝不 DROP 后重建——现存表的数据和失败后的定义必须留给操作员人工判断。
3. 执行 CREATE 后，再次 `SHOW CREATE TABLE`，要求服务端返回的定义与快照逐字一致（忽略首尾空白）。执行失败或校验失败都不能记为恢复成功。标准 FOREIGN KEY 元素逐元素做受限语法校验，其余 DDL 继续走严格解析，不把约束静默删掉。

这是一项 **schema 恢复**，不是行数据恢复，也不是通用 undo 生成器。`Changed=true` 只在真实创建并通过验证时产生。

## 2. 与既有快照生命周期的关系

- apply 前：`remoteSnapshotter.captureMySQLSchema` 复用 `sqlreview` 的写目标，逐表调用 `mysql.schema_snapshot` 获取服务端 canonical DDL，并按 `__mysql_schema__/<table>` 写入既有 snapshot store。
- rollback：`RestoreForStep` 对相同快照键调用 `mysql.schema_restore`，沿用 change id 而非 execution run id，所以自动回滚和手动 RollbackChange 都找到同一份快照。
- 文件快照与 schema 快照继续共用原有存储和 change key；文件恢复路径不变。
- 2026-11-23 恢复契约补强：step/run 两条恢复入口按 `CreatedAt` 选择最新捕获（同时刻按 ID 确定性决胜），不再依赖随机快照 ID 的文件遍历顺序；重试后恢复的是最新基准。

## 3. 明确拒绝的情况

- 任意 DML（INSERT/UPDATE/DELETE），包括 DDL 与 DML 混合：schema 快照恢复不了行变化，不能声称完整回滚。
- DBDDL（CREATE/DROP DATABASE）：本切片不覆盖库级恢复。
- 不完整 SQL 影响面：无法证明覆盖了所有受影响表。
- 目标表已存在：禁止覆盖。
- 快照表名不匹配、多语句、非 CREATE、校验不一致：禁止宣称恢复。

## 4. 验证证据

- `internal/executor/modules/mysql/restore_test.go`：成功重建并校验、现存表拒绝、表名不匹配、多语句、CREATE 失败、校验不一致、限定 schema。
- `internal/wiring/snapshotter_schema_test.go`：真实 snapshotter 链路「捕获→模拟 DROP→恢复→SHOW CREATE 验证」；现存表不覆盖；混合 DML 在捕获前拒绝。
- 既有 `internal/wiring` 全套回归通过，文件快照恢复不变。
- 全量 `go test ./...` 零失败、vet/gofmt 干净。
- **真实单实例回放（2026-11-26）**：`python scripts/replay_mysql_schema.py` 启动一次性 `mysql:8.0.46` + SSH 容器，使用 strict known_hosts 与临时 root 公钥，完成 SHOW CREATE 捕获（366 字节）→ DROP → 恢复 → SHOW CREATE 定义一致；再次恢复因现存表拒绝，追加 DROP 的快照在触达服务端前拒绝。日志为 `MYSQL_SCHEMA_REPLAY PASS`，容器与密钥自动清理。真实用例同时覆盖标准 FOREIGN KEY 和 mysql 客户端 `\n` 转义。

## 5. 后续边界

- PostgreSQL 的 `pg.schema_snapshot` 仍是 information_schema/pg_catalog 内省结果，不能直接复用 MySQL 的 SHOW CREATE 路径。后续已有独立的 `pg.schema_snapshot_ddl/full` / `pg.schema_restore` 与版本化 pg_dump 格式，支持表组、plain IDENTITY、整表行基线和受限纯 DML 恢复；分区、混合 DDL+DML 与表外副作用仍拒绝。详见 `docs/pg-schema-restore-2026-11.md`。
- MySQL 行数据恢复需要独立的数据备份格式、冲突处理、部分恢复与一致性验证，不在本切片。
- MySQL schema 与 GTID 副本改指向均有真实实验证据，但生产集群和故障域验收仍未做；`mysql.pt_osc` 不因这些切片被视为已验收。切换证据见 `docs/mysql-replica-switch-2026-11.md`。
