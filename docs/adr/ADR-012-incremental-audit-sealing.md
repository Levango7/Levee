# ADR-012: 审计链增量封链（SealTail）

| 字段 | 内容 |
|------|------|
| 编号 | ADR-012 |
| 标题 | `audit.Record` 的写路径从全链 Seal 改为自第一个未封行起的增量 SealTail |
| 状态 | **已定案并实现**（2026-12-20） |
| 日期 | 2026-12-20 |
| 关联 | `docs/audit-chain-scale-design.md` §6/§8（触发条件与复测）、`internal/audit/auditchain.go`、`internal/state/store.go` |
| 依据版本 | `master @ 1b308456`（v1.27.0-rc.1） |

## 上下文

`audit.Record` 在每次审计写时调用 `AuditChainBuilder.Seal`，而 `Seal` 走
`walkChain` **重读并重算整条可见链**。`docs/audit-chain-scale-design.md` 已把这笔
代价量化：修复 keyset 谓词之后每行仍约 2.4–3.0 µs，**10 万行时一次 `Record`
约 275 ms**，且随行数线性增长（100 万行约 2.5–3 s）。审批、apply、登录、凭据
轮换、目标机变更都写审计；一次中等变更产生几十到几百条。这是一个随部署年龄
单调变慢的写路径。

该文档 §4 的 C/D 两案（只封尾部 / 尾部增量 + 后台全链校验）当时被定为**不做**，
理由是它们会改变"每次写都做全链完整性校验"的安全姿态，属维护者/产品决定，
不是一次性能 PR 能顺手改的（§6 要求维护者明确接受，且先补前置工程）。

2026-12-19 的评审把这条列为 P0 技术债；维护者于 2026-12-20 决定采纳 C（不做 D
的后台校验器），并补齐 §6-4 的前置工程。

## 决策

1. **新增 `AuditChainBuilder.SealTail(ctx)`**，`Record` 改调它；`Seal` 保持原样，
   仍是全链重算（`Verify` 与显式全链校验继续走全链）。
2. **`SealTail` 从链序中最早的一行为 `curr_hash = ''` 的行开始**，向前走完所有
   行，套用与 `Seal` 相同的三分支判别（稳态 / 未封 → 写入 / 自洽但错位 → 重链 /
   自不自洽 → `ErrChainBroken`）。
3. **前置定位用部分索引**：SQLite/PG 各新增
   `idx_audit_unsealed (timestamp, id) WHERE curr_hash = ''`；SQLite 为 schema v17，
   PG 为 schema v16。`FirstUnsealedAudit` 与 `AuditChainPredecessor` 进入
   `state.Store` 接口（SQLiteStore / PGStore / TenantStore 各自按租户语义实现）。
4. **每次写仍检查紧邻前驱**：`SealTail` 拿到第一个未封行的前驱后，先重算它的
   `ComputeAuditHash(row, row.PrevHash) == row.CurrHash`；不符即拒绝扩展并返回
   `ErrChainBroken`（不会把新行接到被篡改的证据上）。
5. **并发与晚到行**：尾封经过的已封行若因更早排序的新行而错位，照旧重链；一次
   遍历结束后若仍有未封行（并发写落在游标后方），最多重试 4 轮，剩下的由下一次
   `Record` 或显式 `Seal` 收口（与原 `Seal` 对并发边界的既有语义一致）。

## 明确改变的语义（必须如实对外）

- **写时不再重算已封前缀的每一行**。此前：任何一次审计写都会发现前缀里任意一行
  的内容篡改（`Record` 会打 WARN，`Seal` 返回 `ErrChainBroken`）。此后：
  - 紧邻前驱：每次写仍检查（1 行）；
  - 从第一个未封行到链尾：每次写都检查（与 `Seal` 同规则）；
  - **第一个未封行之前、紧邻前驱之外的已封行：只在 `Verify` / 全链 `Seal` 时检查**。
- 因此"内容被改 → 下一次审计写立刻发现"这条性质**只对紧邻前驱与尾段成立**。
  前缀内的篡改由下列三道之一发现：
  1. **数据库 WORM 触发器**（第一道、主力；在数据库层拒绝 `UPDATE`/`DELETE` 内容列）；
  2. `levee audit verify` / 任意全链 `Seal`（完整走链）；
  3. 后续封链时该篡改行成为"紧邻前驱"（例如它恰好位于未封段之前）。
- 该 ADR 不新增后台全链校验器（方案 D）；`audit verify` 的调用时机由运维/定时
  任务决定——这一点与变更前相同（`Verify` 从来不是自动周期运行的）。

## 被否方案

| 方案 | 否决理由 |
|---|---|
| 维持全链 Seal | 100k 行 275 ms/写、1M 行 2.5–3 s/写；部署越久越慢，且与"审计是热路径"的事实冲突 |
| 仅新增 `SealTail` 但 `Record` 仍调 `Seal` | 无收益（设计文档 §4-B） |
| 后台低频全链校验（D） | 需要可取消、可观测、不与写争锁的新组件；本 ADR 取更小的步子。触发条件见 §复评 |
| 把排序键换成插入序列（seq） | 需要加列、回填、重建 hash 与 WORM 邻域迁移；本 ADR 不动链序（仍是 `(timestamp,id)` 的全序） |
| 缩窄读取列 | 设计文档 §3 已证明不可行：hash 覆盖全部内容字段 |

## 成本与效果（本机实测，2026-12-20）

`go test ./internal/audit/ -run '^$' -bench BenchmarkAuditRecordSealTail -benchtime 10x`：

| 已封行数 | `Record`（旧：Seal 全链）文档记录 | `Record`（新：SealTail）本次实测 |
|---|---|---|
| 100 | 0.53 ms | 0.21 ms |
| 1,000 | 3.41 ms | 0.24 ms |
| 5,000 | 18.34 ms | 0.23 ms |
| 25,000 | （未记录） | 0.35 ms |
| 100,000 | 275 ms | 0.29 ms |

新曲线的形状是**常数**（约 0.2–0.35 ms，随 `alloc` 波动），不再随已封前缀增长；
100k 行约 **1000×** 的改善。代价是每次写多一次部分索引探测和一次前驱查询，
数据量对它们的影响是 O(log N)。

全链 `Seal` / `Verify` 的成本不变（约 2.4–3 µs/行，100k 行约 0.25–0.3 s），这是
有意的：全链校验现在是一个显式、可测量、可按需安排的操作。

## 验收（已落入测试）

- `internal/audit/auditchain_tail_test.go`
  - 稳态 `SealTail` 0 写；`Record` 对 50 行已封前缀只读取 ≤2 行（计数包装 store）；
  - 追加后缀 / 中间空位 / 回填更早的行 → `SealTail` 修复且 `Verify` 通过；
  - 前驱篡改 → `ErrChainBroken` 且新行保持未封；
  - 尾段内篡改 → `ErrChainBroken`；
  - 已封前缀篡改 → `SealTail` 不报错（显式记录取舍），`Verify`/`Seal` 必须报；
  - 8 并发 `SealTail` 不分叉。
- `internal/state/audit_chain_plan_test.go`
  - `firstUnsealedAuditSQL` 的计划使用 `idx_audit_unsealed` 且无临时排序；
  - `auditChainPredecessorSQL` 使用 `idx_audit_chain`。
- 迁移：SQLite v17 / PostgreSQL v16 的单步 `CREATE INDEX IF NOT EXISTS … WHERE curr_hash = ''`；
  fresh 与 upgraded schema shape 对比测试继续通过。

## 复评触发条件

- 若生产（或基准）出现"前缀篡改需要在下一次写时立刻发现"的合规要求，则升级到
  方案 D：在 `serve` 侧加一个可取消、失败可观测（`ErrChainBroken` 点亮为指标/告警）
  的全链校验器，周期从配置读取；在此之前 `audit verify` 是显式动作。
- 若 `FirstUnsealedAudit` 的查询计划退化（例如某次 SQLite/PG 升级后不再走部分索引），
  `internal/state/audit_chain_plan_test.go` 的测试必须先红——不要让计划退化无声地
  回到 O(N)。
