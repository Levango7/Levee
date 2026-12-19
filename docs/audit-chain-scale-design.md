# audit 链封链的读放大：量化、方案与定档

| 元信息项 | 内容 |
| --- | --- |
| 文档标题 | audit 链封链的读放大——量化、方案与定档 |
| 文档类型 | 设计评估（含实测数据） |
| 日期 | 2026-11-02 初版；**2026-11-17 复测与修复（§8）** |
| 触发 | `internal/audit/auditchain.go` 的 `walkChain` 注释长期登记"sealing still walks every visible row, and Record calls it per write … Making that incremental … is a change to what a broken chain means, so it is not folded in here"——**这句话从未被量化，也没有任何测试或基准钉住它** |
| 结论 | **维持现状**；本笔补基准测试与本文档，把 C/D 两个方案与重新立项的触发条件写死，交给维护者决定，不由一次性能 PR 顺手改掉安全姿态。**2026-11-17 补**：走读成本里的 O(N²) 项已定位并修掉（分页谓词改 row-value 比较），**成本曲线现在是真直线**，§2 的外推表随之重开（§8）；安全姿态未动 |

---

## 1. 问题：一个"越用越慢"的写路径

`audit.Record`（`internal/audit/record.go`）= `store.CreateAudit` + `AuditChainBuilder.Seal`。而 `Seal` 走 `walkChain`，后者**分页读完整条审计链**再逐行判定。于是每写一条审计，就要读并哈希此前每一条审计。

这不是冷路径：审批、apply、pause/resume、登录、凭据轮换、目标机变更都写审计。一次中等变更产生几十到几百条；一个跑了几个月的部署，审计表轻易过万行。

## 2. 实测（本机 SQLite，2026-11-02）

> **2026-11-17 订正（必读）**：本节的「线性 ≈3.5 µs/行」与下方的外推表**只在 5 000 行以内成立**。
> 超过之后它**不成立**——2026-11-17 的归因实测发现分页谓词退化成 **O(N²)**，修复前 100 000 行的
> 整链走读是 **1.9–3.8 s**，不是这里外推的 ~350 ms。**本节的外推表作废**，订正与新数见 §8。
> 本节保留原样，是为了让「当时的判断错在哪」可查——那正是本文档的用途。

`go test -run XXX -bench 'BenchmarkAuditRecordSealsWholeChain|BenchmarkAuditChainSealSteadyState' -benchtime 20x ./internal/audit/`

链已封到稳态（每条 seeded 行都已封，这也是 `Record` 里第二次 `Seal` 的真实前置——没有新行可写，只有旧行要读）：

| 已封行数 | `audit.Record`（插入+封链） | `Seal`（仅封链） | Seal 占 Record |
| --- | --- | --- | --- |
| 100 | 0.53 ms | 0.27 ms | 51% |
| 1 000 | 3.41 ms | 2.39 ms | 70% |
| 5 000 | 18.34 ms | 17.45 ms | **95%** |

线性，约 **3.5 µs/行**（17.45 ms ÷ 5000），分配约 56 B / 24 allocs 每行。据此外推：

| 已封行数 | 每次审计写的封链耗时 |
| --- | --- |
| 10 000 | ~35 ms |
| 100 000 | ~350 ms |
| 1 000 000 | ~3.5 s |

**第一行结论：瓶颈是封链而不是插入**（5 000 行时 95% 的时间花在 Seal 上）。任何只优化插入的方案都动不了真问题。

## 3. 为什么不能"顺手"改成只封尾部

这是本文档的核心。当前 `Seal` 的三分支判定里，与安全性直接相关的那一支是：

```go
case ComputeAuditHash(a, a.PrevHash) == a.CurrHash:
	// Relocated, not altered: relink it here.
default:
	return fmt.Errorf("… record content no longer matches the hashes it was sealed with: %w", ErrChainBroken)
```

注意它**只用这一行自己存的 `PrevHash`**，不依赖顺序累积的 `prev`。也就是说，**"这行的内容是否被改过"是一个单点可判定的性质**——不需要走到它之前的所有行。

推论，也是全部风险所在：

> **跳过已封前缀 = 跳过对前缀内部每一行的"内容 vs 自身哈希"写时校验。**

现状下，任何审计写都会顺带把整条链重判一遍，因此"前缀里某行被改了内容"会在下一次审计写时立刻变成 `ErrChainBroken`（`Record` 记 WARN，`Verify` 报 `FailureEmptyHash`/断链）。改成只封尾部后，这类改动**只在有人运行 `Verify` 时才被发现**。

这里必须把两道防线分清楚：

1. **WORM 触发器**（`internal/audit/worm.go`）：`BEFORE UPDATE`/`BEFORE DELETE` 直接 `RAISE(ABORT)`，在数据库层挡下对已存行内容列的改写。这是**第一道**，也是主力。
2. **Seal 的逐行判定**：纵深防御，覆盖"触发器被 drop"或"绕过应用直连库"的场景。

把 (2) 从"每次写"降为"只在 Verify"，是把纵深防御降级。这个取舍**不由性能动机决定**，所以本笔不做——这正是 `auditchain.go` 原注释那句 "a change to what a broken chain means" 的确切含义。

### 顺带排除一个看似更安全的选项：窄投影读取

"稳态行只需要 `(timestamp, id, prev_hash, curr_hash)`，少读几个内容列总能省 IO"——**不成立**。稳态判定的第一支是

```go
case a.PrevHash == prev && a.CurrHash == want:   // want = ComputeAuditHash(a, prev)
```

`want` 是对**内容字段**算出来的哈希。不算它就无法知道这行是否稳态、也无法算出下一行的 `prev`。所以内容列一行都省不掉，这个方案直接出局。

## 4. 方案对比

| 方案 | 写延迟 | 篡改检测面 | 成本 / 风险 |
| --- | --- | --- | --- |
| **A. 维持现状** | O(N)，~3.5 µs/行 | 每次审计写都全链判定（最大） | 零代码风险；随日志线性变慢 |
| B. 新增 `SealTail`，`Record` 仍调 `Seal` | O(N) 不变 | 不变 | 无收益——`Record` 的延迟一点不降 |
| C. `Record` 改用尾部增量（opt-in 配置，**默认关**） | O(未封尾部) | 前缀内篡改只在 `Verify` 时被发现 | 需部分索引 + 配置面 + 文档明说削弱的检测面；并需重新论证多进程并存两个 builder 时的末端定位（现状靠 cursor 分页天然容忍并发追加） |
| D. C + 后台低频全链校验 | O(1) 写 | 最终一致 | 在 C 的全部前提上再加一个可取消、可观测的后台校验器；复杂度最高 |
| E. 窄投影读 | 常数略降 | 不变 | **不可行**，见 §3 末段 |

## 5. 定档与交付

**选 A。** 写延迟的增长是**可预测、已量化、已记账**的；C/D 换掉的是"每次写都做一次全链完整性校验"这一安全姿态，属产品/维护者决定。本笔交付三件可机器验证的东西，把这次调查钉住，让下一个人不必从零开始：

1. **`internal/audit/benchmark_audit_seal_test.go`**：把 §2 的两个基准固化为可复现输出。它不是 CI 门禁（CI runner 测的是 runner），但其**形状**（随行数线性）是结论的一部分——哪天它不再线性，"sealing still walks every visible row"那句话就过期了，本文档的定档也需要重议。
2. **本文档**：量化、方案、定档理由、C/D 的重新立项条件。
3. **`internal/audit/auditchain.go` 的 `walkChain` 注释**：把原来自说自话的长段改为指向本文档，保留一句话事实，避免两处各自过期。

## 6. 重新立项 C/D 的触发条件（按顺序全部满足才动手）

1. 用本笔基准（或该部署的真实数据）测出审计行数与 `Record` 的 p99。
2. p99 超过运维可接受阈值——建议以 **100 ms** 为讨论起点（§2 表：约 3 万行触达）。
3. 维护者明确接受"写时检测降级为读时检测"（C）或接受引入后台全链校验（D）。**这一步不可跳过**：它是安全姿态变更，不是实现细节。
4. C 的前置工程：`curr_hash` 的**部分索引**（PostgreSQL 与 SQLite 都支持 `CREATE INDEX … WHERE curr_hash = ''`），并把"最后一个已封行"的定位做成能走该索引的查询；否则增量路径退化为一次全表扫，白改。
5. D 的前置工程：serve 侧一个后台校验器——可取消、失败可观测（把 `ErrChainBroken` 点亮而不是吞掉）、不与写路径争锁。

## 7. 已知边界（如实）

- 基准只在 **SQLite** 上跑。PostgreSQL 的执行计划不同，绝对数字会变；"随行数线性增长"这个形状判断不变，但换引擎应重测。
- 基准用 `b.TempDir()`，测的是单连接本地库，**不含网络往返**。部署到远端 PG 时，每页读都要算 RTT，实际代价只会更高。
- §2 的"95% 是 Seal"是稳态测量；首行插入后的第一次 Seal 还要写那一行，略高。
- 本文档**没有**改变任何运行时行为。`Seal`、`Record`、`Verify`、`Rebuild` 的语义逐字未动。

---

## 8. 复测与修复（2026-11-17）：「线性」只在 5 000 行以内成立

### 8.1 订正 §2 的哪一句

§2 的定档（「维持现状 + 用基准钉住形状」）**当时是对的**：它钉住的是**封链要全链走读**这件事，
以及"成本随行数近似线性"这个**在 5 000 行以内观察到的**形状。错的是把那个形状**外推**到
10 万行与 100 万行：外推表写着 100 000 行 ~350 ms，而**修复前的真实值是 1.9–3.8 s**。

错因不是外推算错了，是**被外推的那条曲线本身不是直线**：走读成本里混进了一个 O(N²) 项，
它在 5 000 行时只贡献 ~1.5×，到 100 000 行就贡献 ~8×。**「看起来线性」与「线性」在这里差着一个数量级。**

### 8.2 根因（一句话）

keyset 分页谓词写成了 OR 形式 `(timestamp > ? OR (timestamp = ? AND id > ?))`；
**SQLite 不能把 OR 用作索引区间**，于是该谓词变成施加在全索引扫描上的过滤条件，
而全扫描意味着**每一页都从最左端重来**——整链走读的总量是 O(N²)。
（PostgreSQL 的 planner 本来就能用 OR 的两臂走索引，不是二次方；同形改写是为了两个后端读法一致。）

证据链、剖析数据与 A/B 实测见 `docs/benchmark-report.md` §17.2 的「归因」段。

### 8.3 修法与新的形状

谓词改为 row-value 比较 `(timestamp, id) > (?, ?)`，SQLite 侧计划从
`SCAN audit USING INDEX idx_audit_chain` 变成
`SEARCH audit USING INDEX idx_audit_chain ((timestamp,id)>(?,?))`。

**修复后的走读成本曲线是真的直线**：每行 2.71 µs（100 行）→ 2.94 µs（100 000 行），
100 000 行的整链校验 **0.28–0.39 s**（16 个样本，中位数 0.296 s）。

于是 §2 的外推表**重新成立**，且以新的常数：

| 已封行数 | 每次审计写的封链耗时（修复后，µs/行 ≈ 2.4–3.0） |
| --- | --- |
| 10 000 | ~25 ms |
| 100 000 | ~275 ms（实测：封链 276 ms、单条插入 <1 ms、Record 275 ms，同进程交错计时） |
| 1 000 000 | ~2.5–3 s |

### 8.4 对 §6 触发条件的影响

§6 的触发条件（p99 超 100 ms 建议值）**不变**：按新常数，100 ms 对应约 3–4 万行，
与 §2 的结论同量级。**但这条结论现在是建立在一条真直线上**——修复前它在 3 万行处就已经
触达（每行成本随规模爬升），只是没人知道。

**§6 的第 4 条（C 的前置工程）要补一句**：C（只封尾部）若实现，其「最后一个已封行」的定位
查询**必须同样是 row-value/索引区间形式**——否则增量路径会从一次全表扫变成另一种全表扫，
白改。这正是本次踩到的坑的教训：**读法本身就是架构的一部分**。

### 8.5 本次交付的机器可验证物

1. **`internal/state/audit_chain_plan_test.go`**（新）：钉住**计划形状**——必须是 `SEARCH`、
   不许 `SCAN`；钉住 **row-value ≡ OR 的逐页对账**（语义没变）；钉住**参数记账**
   （OR 形式绑两次时间戳，row-value 绑一次＋id，绑错是运行时错误且只在第二页起才暴露）；
   PostgreSQL 侧同一条（`LEVEE_PG_TEST_DSN` 门控）。
   **为什么断言计划而不只是结果**：两种谓词返回同一批行，只断言结果的测试**永远抓不到这个退化**。
2. **`internal/audit/benchmark_audit_seal_test.go`**：大规格（25 000 / 100 000）改为
   `LEVEE_BENCH_EXTENDED=1` 门控——CI 的 benchmark 腿是存活门，播种 10 万行在 runner 上要 ~25 s。
3. **`docs/benchmark-report.md` §17**：修复前后的数、归因证据链、剩余杠杆。

### 8.6 下一个杠杆（已量化，定档「现在不做」）

`audit.timestamp` 列声明为 `DATETIME`——**在 SQLite 里 DATETIME 的 affinity 是 NUMERIC**，
而列里存的是 RFC3339 文本，于是每行都要尝试一次「文本→浮点」转换
（剖析里的 `_applyNumericAffinity` 34.41% / `_sqlite3AtoF` 24.45% 就是它）。

同进程 A/B 实测（10 万行）：

| timestamp 列声明 | OR 谓词 | row-value 谓词 |
| --- | --- | --- |
| `DATETIME`（现状） | 1.937 s | 235 ms |
| `TEXT` | 1.055 s | **166 ms** |

**定档：现在不做。** 收益 1.4×（235 → 166 ms）；代价是**重建 audit 表**——连带 WORM 触发器、
迁移路径、以及一条「链的存储形态变更」的安全邻域。**这个交换不划算**：
WORM 邻域的迁移风险与「读路径快 1.4×」不成比例，而 §8.3 之后这条路径已经不是瓶颈
（审计校验不是写路径的瓶颈，见 benchmark-report §17.2）。

**重新立项的触发条件**：① 10 万行级别的整链校验成为**日常操作**（而不是偶发的审计动作），
且 p99 确实被它顶住；② 或 SQLite 侧出现比 affinity 更大的读放大（届时应先重新做剖析，
而不是凭这份记录直接动手）。届时**先重建表并保住 WORM 触发器**，再谈收益。

---

## 9. 2026-12-20：触发条件已被接受，采纳方案 C（增量封链）

外部评审把 O(N) 写路径列为 P0，维护者接受"写时检测降级为（部分）读时检测"。
完整决策与验收见 [`ADR-012`](adr/ADR-012-incremental-audit-sealing.md)。

实现事实：

- `audit.Record` 改调 **`SealTail`**：先靠部分索引 `idx_audit_unsealed
  (timestamp, id) WHERE curr_hash = ''` 找到**最早未封行**，再只走它之后的后缀；
  紧邻前驱仍做自洽自检（`ComputeAuditHash(pred, pred.PrevHash) == pred.CurrHash`）。
- `Seal` / `Verify` 未变，仍是全链走读。`FirstUnsealedAudit` 与
  `AuditChainPredecessor` 进入 `state.Store`（SQLite / PG / TenantStore 实现）；
  SQLite schema v17、PostgreSQL schema v16 各加同一个部分索引。
- 语义变化已写进 ADR-012：**已封前缀内、非紧邻前驱的行，不再在每次写时重验**；
  它们由 WORM 触发器、`audit verify`、全链 `Seal` 覆盖。§6 的"写时检测降级为
  读时检测"这一步由此正式成立。
- 首版本机实测（`BenchmarkAuditRecordSealTail`，10x/3x，**尚未加并发锁**）：100 / 1k /
  5k / 25k / 100k 已封行下 `Record` 约 **0.21 / 0.24 / 0.23 / 0.35 / 0.29 ms**；改动前
  文档记录为 0.53 / 3.41 / 18.34 ms / — / 275 ms。形状从线性变为常数。
- 原 benchmark `BenchmarkAuditRecordSealsWholeChain` 已更名为
  `BenchmarkAuditRecordSealTail`（它测的是 Record，而 Record 不再是全链 Seal）；
  `BenchmarkAuditChainSealSteadyState` 仍量全链 Seal 本身。
- **同日事后更正**：`tests/soak` 的 4 写者 / preload 2000 / 8s 负载在首版上打出分叉
  （10,866 次写后 `Verify` invalid，348 个失败）：两个并发增量 walker 从不同前缀
  封同一行，留下「自洽但链接错」的状态。`SealTail` 现由进程内 `sync.Mutex` +
  `locks` 表 scope `audit:chain-seal`（TTL 60s，条件释放/过期接管）串行化；
  `sealUnsealedTailPass` 发现前驱仍为空时改从新的首未封行重来；上限 8 轮。新增
  `levee_audit_seal_failures_total` 与回归测试 `TestAuditChain_ConcurrentRecordsRemainValid`。
  重跑 soak：`final_valid:true`、`seal_failures:0`，约 420–440 ops/s（含暂停写者的校验）。
  **加锁后的单写者绝对延迟需在安静机器上重测**；修完前请勿引用上面首版数字作为现值。

§4/§5/§6 的原文保留：那是当时的决定，本文档的口径是**追加而非改写**。
