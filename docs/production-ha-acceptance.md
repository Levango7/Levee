# PostgreSQL 生产 HA 验收运行手册

本文是 `pg.schema_snapshot_db` / `pg.schema_restore_db` 在**真实生产 HA 集群**上的验收程序。它把 D-5 剩余的唯一外部阻塞（生产 HA 验收）从「没有步骤」转成「窗口打开即可照单执行」。

实验室级证据已落地：`docs/pg-schema-restore-2026-11.md` §12 的 `REAL_PG_HA_REPLAY`（一次性容器内 primary+standby 流复制，捕获→DROP DATABASE 流式传播→只读备库拒绝→停主提升备→提升节点恢复→目录断言与逐字节 dump 校验）。2026-12-28 又追加多节点容器仿真 `docs/ha-lab-multinode.md`（两个独立 PostgreSQL 容器、独立 volume、专用网络、断网切换、并发 CRUD 与接管后 schema 恢复）——仍是实验室级证据，不替代本文要求的真实生产 HA 验收。本文只规定生产验收的执行口径。

## 1. 验收什么、不验收什么

| 验收 | 不验收（不在本手册范围） |
| --- | --- |
| 库级快照在真实 HA 接管后可恢复 | 自动选主 / 自动提升 |
| 提升后的新主接受整库重建并逐字节一致 | 旧主 fencing、双主防护、脑裂自动收敛 |
| 只读备库拒绝写恢复（fail-closed 不变） | 生产故障域、多机房、真实网络分区 |
| 既有库拒绝（存在性探测不覆盖） | 行级数据一致性校验（超出 schema 恢复口径） |

生产 HA 验收通过前，不得向客户承诺 HA 能力（见 `docs/compatibility-matrix.md` §4）。

## 2. 前置条件（外部，owner 侧）

1. **真实生产 HA 集群**：primary + standby 流复制已就位，`pg_is_in_recovery()` 分别为 f/t。
2. **凭据**：目标 `~/.pgpass`（mode 0600）或 peer auth。pg 模块**不接受密码参数**。
3. **变更窗口**：已批准的停写窗口，含回滚预案与负责人。
4. **只读探测权限**：`levee capabilities --target <目标>` 可用（复用 inventory、credential resolver 与 `Engine.Dial`，只执行只读命令）。
5. 仓内证据就绪：§12 实验室级回放通过（合并前提）。

## 3. 执行步骤

0. **冻结**：停止对目标库的业务写入；记录当前 WAL 位置与复制槽 lag。
1. **基线捕获**：primary 上 `pg.schema_snapshot_db`，留痕清单 `{format, database, ddl, sha256}` 与 SHA-256。
2. **复制状态**：记录 `pg_is_in_recovery()`、复制槽 `pg_replication_slots` lag。
3. **故障与接管**：按生产预案停 primary 并提升 standby（或利用一次真实故障）。确认新主 `pg_is_in_recovery()=f`。
4. **恢复**：新主上 `pg.schema_restore_db`（目标库不存在时重建）。
5. **验证**：重新整库 dump 逐字节比对；目录断言（表/序列/索引/约束计数）；确认只读备库拒绝写恢复、既有库拒绝。
6. **回滚**（验收失败时）：停止写入，从基线快照在原主或备机重建，恢复业务写入前重新校验。

## 4. 证据门禁（缺一不可）

- 捕获清单与 SHA-256 留痕；
- 恢复前后整库 dump 逐字节一致；
- 目录断言通过（计数与基线一致）；
- 只读备库拒绝写恢复、既有库拒绝的负向证据；
- 变更窗口、审批与回滚预案记录。

## 5. 诚实边界

- 本手册验收的是**库级快照在 HA 接管后的可恢复性**，不是自动选主/fencing/双主防护。
- 实验室证据（§12）证明真实 PostgreSQL 16 双实例流复制下的接管恢复，**不证明生产多机或故障域**。
- 通过后在 `docs/compatibility-matrix.json` 将 `pg.schema_snapshot_db` / `pg.schema_restore_db` 的 `postgres16` 环境从 `real-single` 升为生产级证据，并销 `docs/blocked-items.md` D-5 行的「生产 HA 验收」外部阻塞。
