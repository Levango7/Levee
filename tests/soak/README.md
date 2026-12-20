# LEVEE soak / load driver（审计写路径）

`tests/soak` 是一个零依赖的 Go 负载/浸泡驱动，用来回答一个单测 benchmark 回答不了的问题：
**当审计链已经很大、又有并发写者时，`audit.Record` 的写路径与 `audit.Verify` 的全链校验
分别是什么延迟分布，链是否仍然有效？**

## 用法

```bash
# 60 秒，4 个并发写者，预置 1 万行已封链
go run ./tests/soak -duration 60s -writers 4 -preload 10000

# 跑到 Ctrl+C（例如 72h soak 的场景），把 JSON 摘要写到文件
go run ./tests/soak -duration 0 -writers 8 -preload 100000 -out soak-$(date +%F).json

# 保留数据库，供事后跑 audit verify
go run ./tests/soak -duration 5m -writers 4 -preload 10000 -db ./soak.db -keep-db

# PostgreSQL 模式（-pg-dsn 或 $LEVEE_PG_TEST_DSN；优先用一次性测试库，数据不会自动清理）
LEVEE_PG_TEST_DSN='postgres://levee:levee-ci@127.0.0.1:5432/levee_soak?sslmode=disable' \
  go run ./tests/soak -duration 30s -writers 4 -preload 2000
```

参数：`-duration`（0 = 直到 Ctrl+C）、`-writers`、`-preload`、`-verify-interval`（0 关闭周期校验）、
`-db`、`-keep-db`、`-out`、`-pg-dsn`（非空即走 PostgreSQL，忽略 `-db`/`-keep-db`）。

## 测什么

- **写负载**：N 个 goroutine 并发调用生产路径 `audit.Record(ctx, store, audit)`（INSERT + `SealTail`）。
  记录每次调用的延迟，输出 count / errors / ops_per_sec / mean / p50 / p95 / p99 / max。
- **周期全链校验**：每隔 `-verify-interval` 调一次 `audit.Verify`，记录耗时与是否 valid；
  结束时再做一次最终校验，输出 `final_count` / `final_unsealed` / `final_valid` / `final_errors`。
  校验时会短暂暂停写者（写者持读锁、Verify 持写锁）：`Verify` 跨多条语句走链，
  不暂停会把「封链更新到一半」的中间态误读成 invalid。周期校验因此测的是校验耗时，
  不是校验与并发写同时进行时的行为。
- **SQLite 文件大小**（主文件 + WAL/SHM）与最多 20 条错误样本。
- 写者使用 `context.Background()` 完成已开始的一次 `Record`，截止只停止发起下一次——不会把取消导致的
  半截写入算进错误；写完最后一个请求后，Verifier 停止，再做 final verify。

退出码：0 = 最终校验 valid 且 0 写错误；1 = 校验失败/有写错误；2 = 参数错误。

## 不测什么（如实）

- 不是全系统容量测试：不包含 plan/apply/审批/目标通道/回滚。默认 SQLite 文件；`-pg-dsn` 时走 PostgreSQL（每次 10k 行 / 30s 会在该库留下数据），但仍不是全系统容量测试。
- 不是内存/CPU 上限测试；不采样 pprof。写者只在内存中保留各自延迟切片。
- 不能替代生产 HA 验收 / 多节点 PRI 测试（见 `docs/ha-capability-matrix.md` §4）。
- 数据是本机单实例、单 SQLite 文件；耗时绝对值不可用于招投标。

## 已跑的一轮（2026-12-20，WSL2，单机）

环境：WSL2，AMD Ryzen 9 7945HX，`GOMAXPROCS=4`，共享磁盘，同时有其它 agent 会话
（数值仅作形状/回归参考，不是容量承诺）。

- **首版（无锁）立刻暴露 bug**：8s / 4 writers / preload 2000 →
  10,866 次写后周期 `Verify` 连续 3 次 invalid，`final_valid` false、348 个失败。
  根因是并发增量封链把同一行用不同前缀覆盖成「自相自洽但链接错」的状态；详见
  `docs/adr/ADR-012-incremental-audit-sealing.md` 的「同日事后更正」。
- **修复后**（8s / 4 writers / preload 2000 / verify 2s）：`count` 2890，
  `ops_per_sec` 420，p50 6.1ms / p95 39.2ms / p99 68.9ms / max 141ms；
  4 次校验（3 周期 + final）全 valid；`final_count` 4890、`final_unsealed` 0、
  `seal_failures` 0；`verify` p50 31ms / p95 49.5ms；DB 9,378,152 字节。
- **60 秒版本**（60s / 4 writers / preload 10000 / verify 10s，SQLite）：`count` 20286、
  `errors` 0、`ops_per_sec` 358.6、p50 5.3ms / p95 32.1ms / p99 188.9ms / max 641ms；
  6 次校验全 valid；`final_count` 30286、`final_unsealed` 0、`seal_failures` 0；
  DB 30,783,312 字节。说明持续 1 分钟仍收敛、没有悬挂未封行或锁泄漏。
- **PostgreSQL 16（Docker 容器）**（15s / 4 writers / preload 500 / verify 3s，`-pg-dsn` 走 PG）：
  `count` 1118、`errors` 0、`ops_per_sec` 74.3、p50 46.7ms / p95 84.0ms / p99 97.9ms / max 309ms；
  5 次校验全 valid；`final_count` 1618、`final_unsealed` 0、`seal_failures` 0；DB 9,961,999 字节。
  单机容器数据，不是生产容量。`-duration` 现在只算写负载窗口（此前把预加载算进去：PG 预加载
  2000 行约 13 秒，旧口径下 20s 只给写负载剩 ~6 秒）。
- **没有**完成 72 小时长跑；这仍需要在安静/专用的机器上进行并把 JSON 摘要作为证据归档。
  当前 WSL 噪声下加锁后的单写者 benchmark 绝对值也不宜引用（见 ADR-012）。

## 与其它测试的关系

- `internal/audit/benchmark_audit_seal_test.go`：单 goroutine 的 `Record`/`Seal` 形状基准
  （证明 ADR-012 之前是 O(N)、之后是常数）。
- 本工具：并发写者 + 真实 SQLite 文件 + 周期性全链校验 + 延迟分布。
- `scripts/replay_pg_schema.py` 等：真实数据库 / 通道回放，不是负载测试。
