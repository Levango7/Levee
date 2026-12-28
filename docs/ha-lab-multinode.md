# PostgreSQL 多节点 Docker HA 仿真验收（LAB-ONLY）

状态：**2026-12-28 在本机 Docker 实跑通过**。这是 **#633 的本地可做项「多节点容器 HA 仿真验收」**，不是
[`docs/production-ha-acceptance.md`](production-ha-acceptance.md) 规定的真实生产 HA 验收。后者仍需要真实生产集群、凭据与变更窗口，不能拿本文件销它的项。

## 1. 为什么不是旧的单容器 `pg-ha`

旧的 `scripts/replay_pg_schema.py --suite pg-ha`（`REAL_PG_HA_REPLAY`）在一个容器里起 primary（5432）和 standby（5433）两个进程，二者共享同一个容器的文件系统与网络命名空间。

本实验更进一步：

- 两个独立 PostgreSQL 16 容器（primary / standby），各自一个 Docker named volume，挂到各自 `/var/lib/postgresql/data`，**不共用数据卷**；
- 同一专用 user-defined bridge（本次 `172.19.0.0/16`），不接入默认 bridge/host 网络；PostgreSQL 的 5432 **不发布到主机**，只发布 loopback 的随机 SSH 端口；
- PostgreSQL 物理流复制（`pg_basebackup -R` + physical replication slot）；等待 `pg_stat_replication.state = streaming`，并配置 `synchronous_standby_names='*'` 后确认 `sync_state = sync`；
- 故障是**网络隔离**：`docker network disconnect <network> <primary>` 断开旧主的网络但保持容器 `running`，随后在备库上 `pg_ctl promote`。不是 graceful shutdown，也没有共享存储兜底。

## 2. 2026-12-28 实跑结果

| 项 | 值 |
| --- | --- |
| Git head | `2e089888`（origin/master，`ci(test): pass-through retries run on ubuntu, re-runs on macOS`） |
| run id | `20261228-210704-8dd6` |
| Docker server | 29.10.2 |
| PostgreSQL | 16.16（`postgres:16-alpine`，image `sha256:38fc304a…`） |
| 节点 | 2 个容器；独立 volumes：`…-primary-data`、`…-standby-data`；private bridge，无共享卷 |
| 负载 | `pgbench -i -s 5`（500,000 `pgbench_accounts` 行）；12 客户端、4 线程、20s 并发 CRUD |
| 负载结果 | 8,411 事务，0 失败（0.000%）；平均延迟 28.525 ms；420.33 TPS；采样到的最大 replay lag 2,216 bytes |
| 负载后 quiesce | 主库基线 `accounts=500000, abalance_sum=-458504, history=8411, branches=5, tellers=50`；等待回放 lag ≤ 0 |
| 故障切换 | `docker network disconnect` 后旧 primary 仍 `running=true`、`NetworkSettings.Networks={}`；网络只剩 standby；`pg_ctl promote` 后 `pg_is_in_recovery()` 由 `t` 变 `f` |
| 负载数据跨切换 | 新主上上述五项负载计数/余额汇总逐项完全相等（本次 `pgbench` 历史没有丢失） |
| schema 恢复 | 在新主上用真实 `pg.schema_snapshot_db` 捕获 `levee_ha_multinode`（2,281 bytes）；`DROP DATABASE` 流到备库；只读备库 `schema_restore_db` 被拒绝；切换后在提升节点 `schema_restore_db` 成功 |
| 恢复验证 | 模块自己的 fresh `pg_dump` 逐字节比对通过（`schema_db.go`）；目录断言 `4|1|1`；既有数据库再次恢复被拒绝；`captured` 为只读（Changed=false），restore Changed=true |
| 见证 | `REAL_PG_HA_MULTINODE_REPLAY PASS`、`HA_LAB_MULTINODE PASS` |

**实验直接验证的核心断言**：在两个真实 PostgreSQL 节点、独立存储、独立容器网络、无共享存储、真实流复制的条件下，负载后仍能把 standby 提升为新主，Levee 的整库 schema 快照恢复路径只会在新主上成功，不会误把只读备库/既有库当作成功；切主前后大量 CRUD 的已提交状态没有丢失。

## 3. 复跑

前置：Docker（本机 29.10.2）、Python 3.12、`go`（满足 go.mod 的工具链要求；本机需要 `GOSUMDB=sum.golang.org`）、`ssh-keygen` 与 `ssh-keyscan`。无需发布 PostgreSQL 5432 端口，也无需预先装好镜像外的服务。

```powershell
# 在 Levee 仓库根目录
python scripts/ha_lab_multinode.py --scale 5 --duration 20 --out-dir <一个不存在或空的输出目录>
```

脚本会：

1. 用临时 SSH key 构建带 sshd 的 `postgres:16-alpine` 实验镜像，起两个独立容器 + 两个 named volume + 一个专用 bridge；
2. 建复制角色与物理 slot，`pg_basebackup -R` 到 standby 自己的 volume，确认 streaming/sync；
3. 跑 pgbench 数据初始化与并发 CRUD，等待 replay 追平，记录基线；
4. 运行 `go test -tags=pgreplay ./internal/executor/modules/pg -run '^TestRealPostgresMultiNodeHARestore$' -count=1 -v`（`LEVEE_PG_HA_MULTINODE` 由脚本设置；测试复用现有真实 SSH channel）；
5. 核对负载数据跨切主一致、旧主仍 running 且无网络、备库已提升、schema 恢复/拒绝路径通过；
6. 正常或失败退出时都清理两个容器、两个 volume、专用网络与临时 key（`--keep` 可保留现场调试）。

## 4. 证据产物

本次本机原始日志（**未入库**，位于该 workspace 的 `levee-ha-lab-runs/20261228-2108/`）：

- `summary.json` — 拓扑、镜像/版本、负载、切换前后统计、pass/fail；
- `commands.log` — 完整命令与输出；
- `pgbench.out` — pgbench 报告；
- `go-test.out` — `REAL_PG_HA_MULTINODE_REPLAY PASS` 及 Go 测试日志。

运行资源已清理（无残留 `levee-ha-lab-*` 容器/网络/volume）。

## 5. 明确边界（不宣称）

- 这是**单宿主机的多容器网络命名空间 + 独立 Docker volume**，不是独立电源/内核/磁盘控制器的多机；不能证明真实机房断电、宿主机内核崩溃、跨可用区网络或存储故障；
- 不验收自动选主/自动提升、旧主 fencing、双主防护或脑裂自动收敛；本次故障切换由测试显式 `docker network disconnect` + `pg_ctl promote` 驱动；
- 不验证真实生产凭据、审批与停写变更窗口；不把 `REAL_PG_HA_MULTINODE_REPLAY` 当作生产验收证据，不放宽 `docs/production-ha-acceptance.md`；
- `pg.schema_snapshot_db` 是 **schema-only** 快照；本实验的 CRUD 数据存活验证走复制与新主查询，不等于整库 schema 快照会恢复行数据；也不承诺生产规模、SLO、RPO/RTO。
