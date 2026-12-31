# LEVEE 高可用与容量边界矩阵（HA / Capacity Capability Matrix）

| 元信息项 | 内容 |
| --- | --- |
| 文档标题 | LEVEE 高可用与容量边界矩阵 |
| 文档类型 | 参考（对外口径） |
| 日期 | 2026-12-20 |
| 关联 | `docs/design-cluster-failover.md`、`docs/design-cluster-dispatch.md`、`docs/production-ha-acceptance.md`、`docs/deployment.md`、`internal/takeover/`、`internal/dispatch/`、`internal/cluster/` |

> 一句话：**集群模式解决的是「执行节点挂了，在途 run 有一个诚实的终态，旧执行者被围栏挡住」，
> 不是一整套高可用。** 它不托管 PostgreSQL 的主备，不做自动选主，不做多机房，不做跨节点回滚，
> 接管也不自动续跑。

## 1. 能力矩阵

| 能力 | 单节点 SQLite | 单节点 PostgreSQL | 多节点 PG 集群（`--cluster`） | 依据 / 边界 |
| --- | --- | --- | --- | --- |
| 存储 | 本地 SQLite 文件 | 外部 PG | 共享外部 PG | `internal/state`；PG 集群不是 SQLite |
| 单节点进程重启后数据保留 | 是（文件还在） | 是（PG 还在） | 是（PG 还在） | |
| 多实例同时服务 API / CLI | 不承诺（SQLite 单写者） | 不承诺（没有集群成员语义） | 是（共享 PG） | 节点注册见 `internal/cluster` |
| leader / 成员心跳 | — | — | 是（`cluster_nodes`，stale 检测） | `internal/cluster/pg_registry.go` |
| 执行租约 + epoch 围栏 | — | — | 是 | `run_execution`、`cluster.ExecutionGuard`；失主写入被拒 |
| 节点崩溃后的在途 run | 无人接管，停在运行态 | 无人接管 | leader 接管循环把 `running` 收敛为 **`interrupted`** | `internal/takeover`；默认租约 30s、扫描 10s，设计口径崩溃后约 TTL+interval（约 40s）收敛 |
| 接管后自动续跑 / 自动重放 | — | — | **不做** | 接管只收敛终态并留审计；不调用任何目标端命令 |
| 接管后人工回滚（`RollbackChange`） | — | — | **被拒绝**（`interrupted` 不在 `RollbackAdmitted`） | 测试 `TestRollbackChange_InterruptedRefused`；设计 §7.5 Q1/Q3 |
| 接管后的入口 | — | — | **`RetryChange`**（`interrupted` 在 `RetryAdmitted`） | 显式重驱动；见 §2 |
| 跨节点回滚 | — | — | **不自动做** | 默认 emptyDir 快照只在执行节点可见；Helm 可设 `cluster.snapshotClaimName` 挂共享 RWX 卷，此时其它节点能读到快照；但 `interrupted` 仍不接受 `RollbackChange`，须 `RetryChange`；见 §3 |
| 跨节点派发（run 级） | — | — | 是（leader → 空闲 worker；默认每 worker 4 个并发 run） | `internal/dispatch`；不拆 batch/step 到多个节点 |
| PostgreSQL 主库自动选主 / 提升 / 旧主 fencing / 双主防护 | — | — | **不做（不在 LEVEE 范围）** | `docs/production-ha-acceptance.md` §1；需要外部 PG HA |
| 多机房 / 多地域 | — | — | **不做** | `docs/cross-region-run-split-cost.md`（E-5）；跨地域 run 拆分不在范围 |
| 备份 / 恢复 | 有（`levee backup` / `restore`） | 有（PG） | 有 | 是备份恢复，不是自动 DR |
| 审计 WORM 哈希链 | SQLite 表 + WORM 触发器 | PG 表 + WORM 触发器 | 同 PG | 信任根是同一个数据库实例；不是独立 WORM 存储 |
| 生产多节点故障演练 / 长时浸泡 | — | — | **未做**（`docs/blocked-items.md` A-5 等外部条件） | 现有是实验室/单测证据，不是生产 HA 验收 |

## 2. 「接管 → 接下来会发生什么」的真实语义

1. **接管（takeover）**：leader 扫描过期执行租约 → `UpdateRunStatusIf(running → interrupted)`，写
   `interrupted_by_takeover` trace 与审计行；**不重跑副作用**，也不尝试任何恢复。
2. **`interrupted` 是终态**：可 archive，不可 cancel、不可直接 running；可 `RetryChange`。
3. **`RetryChange` 不是「续跑」的同义词，也不是「从零重来」的同义词**：
   - 只有**整批的所有 step × 所有 host 都成功、且每个 step 的 module 都声明幂等**时，该 batch 才被跳过并写
     `skipped on resume: already completed by idempotent module` 证据；
   - 其余 batch **整批重跑**（不拆到 host/step），依赖模块幂等声明；非幂等步骤可能再次产生副作用
     （这是显式 retry 的语义，须由操作员 / 审批、或重规划后重新审批来承担）；
   - 证据判定为「结果不明」时依然允许 retry，但在 run trace 上记录
     `EventRetryOverUnknownOutcome`（不阻止、只留事实）；
   - 默认需要显式 host 子集；`replan=true` 会重新生成计划，新计划**必须重新获批准**才能执行，否则回到审批流程。
   - 代码：`internal/wiring/run.go` `retryChange`、`internal/wiring/persist.go` `completedIdempotentBatches`。
4. **节点死在手动回滚中途**：`RollbackChange` 不登记执行租约、不持 epoch（设计 §7.5 Q3）。run 停在原来的终态，
   不会有人接管；操作员可以重新发起一次回滚（幂等性由补偿账本与 `idempotent: true` 门槛兜底）。

## 3. 快照在哪里：本地目录、emptyDir，还是共享 RWX 卷

- step 级 / run 级快照由 **`--engine-snapshot-dir`** 指定的目录存储（未配置时，声明 snapshot 回滚的
  计划在执行前就被拒绝——fail-closed。见 `internal/rollback/snapshot.go`、
  `internal/wiring/snapshotter.go`、`internal/wiring/run.go`）。元数据与 payload 都在该目录，不在 PostgreSQL 里。
- 该目录**由哪个节点挂载，就只对那个节点本地可见**。
- **Helm 集群部署**：
  - 默认给 worker 的 snapshot 目录挂 **emptyDir**——Pod 重建（或调度到别的节点）即丢；
    chart 注释写明「只在回滚窗口内 Pod 不重建的约定下够用」。
  - 可设 **`cluster.snapshotClaimName`** 指向现场提供的**共享 RWX 卷**；chart 会让 master 与 workers
    都挂这同一卷（`deploy/helm/levee/templates/deployment.yaml`、`cluster-worker.yaml`）。此时一个节点
    捕获的快照对另一个节点可见，chart 注释推荐生产使用共享卷。
  - 平台**不提供**这块存储，也**不验证**它的并发/锁/一致性语义（RWX 由现场存储保证）；共享卷不是
    LEVEE 的 HA 能力，只是给快照目录一个跨 Pod 可见的挂载点。
- 不挂共享卷时，节点 A 捕获的快照节点 B（或接管后的新执行者）看不到：`RestoreForStep` 找不到快照
  **返回错误**（由回滚 manager 记为失败，不会静默成功）。
- 共享卷也不会把 `interrupted` 变成可回滚状态：`RollbackAdmitted` 不含 `interrupted`，接管后只能
  `RetryChange`；retry 重驱动后的新执行若再声明 snapshot 会按同一 change id 读取最新捕获（共享卷下才可能
  读到他节点留下的旧捕获）。
- PG 的备份/恢复（`levee backup`）与 capture snapshot 是两套东西：前者是数据目录级备份，不是 step 补偿。

## 4. 容量相关的已知默认值与未验证项

以下是**代码默认值**（均可用旗标覆盖，单位/作用域以 `levee serve --help` 为准）：

| 项 | 默认值 | 作用域 | 来源 |
| --- | --- | --- | --- |
| `--engine-max-parallel-runs` | 4 | 单进程同时执行的 run 上限；超出 fast-fail | `internal/wiring` `DefaultMaxParallelRuns` |
| `--cluster-dispatch-capacity` | 4 | 每个 worker 节点被分派的活跃 run 上限 | `internal/dispatch` `DefaultWorkerCapacity` |
| `--rate-limit` / `--rate-burst` | 200 rps / 400 | **每进程** REST + gRPC 共享令牌桶（不是分布式限流） | `internal/grpc` `DefaultRatePerSec` / `DefaultRateBurst` |
| `--cluster-exec-lease-ttl` | 30s | 执行租约 TTL（TTL/3 续约；决定崩溃后接管延迟上界） | `internal/cluster` `DefaultExecLeaseTTL` |
| `--cluster-takeover-interval` | 10s | 接管循环扫描周期（leader-only） | `internal/takeover` `DefaultInterval` |
| `--cluster-dispatch-interval` | 10s | 派发循环扫描周期（leader-only） | `internal/dispatch` `DefaultInterval` |
| 审计链写入 | 增量封链后的 `Record` 为常数级；全链 `Verify` 仍随行数线性 | 单 SQLite 实测；见 ADR-012 | `docs/audit-chain-scale-design.md` |
| SQLite 写并发 | 单写者（`BEGIN IMMEDIATE` 串行） | 单节点；集群需 PG | `internal/state/sqlite.go` |

可复跑的写路径负载/浸泡驱动：`tests/soak`（`go run ./tests/soak -duration 60s -writers 4 -preload 10000`，或 `-pg-dsn` 走 PostgreSQL；见 `tests/soak/README.md`）。覆盖 `audit.Record` / `audit.Verify`，不是全系统；一次 8s 的 4 写者 SQLite 试跑抓出了并发封链分叉并已修复（见 ADR-012 的「同日事后更正」）。已另跑：60s SQLite（20,286 次写、6 次校验 valid、0 seal failures、final_unsealed 0）与 15s PostgreSQL 16 容器（1,118 次写、5 次校验 valid、0 seal failures、final_unsealed 0）。2026-12-28 追加多节点 Docker HA 仿真 `docs/ha-lab-multinode.md`（独立容器/volume/网络，流复制 + 并发 CRUD + 断网切主 + 接管后 schema 恢复；`python scripts/ha_lab_multinode.py`），仍属实验室证据。**2026-12-30 完成 72h 单节点 durable soak**（`docs/soak/soak-72h-2026-12-30.json`：288 次校验全 valid、final_count 2,578,394、0 seal failures）。**A-5 多节点 4 周长跑驱动**：`deploy/lab/container-lab/soakdrive.py`（container-lab 集群拓扑上反复变更闭环 + 周期性 `kill -9 worker` 接管，见该目录 README §7.5）；仍属实验室级，不替代生产 HA 验收。

**未验证 / 不承诺**：

- 没有生产规模 soak / 压测 / 故障演练报告（`docs/blocked-items.md` A-5 等仍是外部阻塞项）；现有性能数字来自本机
  benchmark、真实单实例回放与实验室容器，不代表生产容量或 SLO。
- 没有 p99 延迟、可用性百分比、RPO/RTO 的对外承诺；不要引用型号级的「可支撑 N 节点/N 变更」数字。
- `docs/production-ha-acceptance.md` 的验收需要**真实生产 HA PostgreSQL**；在此之前不得向客户承诺 HA 能力。

## 5. 可以对外说 / 不能对外说

**可以说**

- 单机：SQLite 或 PostgreSQL 上跑完整的 计划 → 审批 → 执行 → 门禁 → 补偿 → 审计 闭环。
- 集群：多节点共享 PostgreSQL；节点心跳、租约锁、执行 epoch 围栏；执行节点崩溃后由 leader 把在途 run
  收敛到 `interrupted`（不自动续跑）；可显式 `RetryChange` 重驱动；支持 run 级跨节点派发。
- 边界都写在这里与 `docs/recovery-capability-matrix.md` 里。

**不能说**（说过头）

- 「LEVEE 自带高可用 / 自动故障转移 / 自动续跑」；
- 「PostgreSQL 挂了会自动切主」；
- 「跨节点 / 跨机房自动回滚」；共享 RWX 卷也不是这个承诺的实现；
- 「接管后回滚会自动完成」；
- 「经过生产规模验证 / 有 99.9% SLO / 可支撑任意规模」。
