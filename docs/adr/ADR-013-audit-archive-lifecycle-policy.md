# ADR-013：审计归档文件不轮转，异地留存走对象存储 WORM

| 元信息项 | 内容 |
| --- | --- |
| 日期 | 2026-12-19 |
| 状态 | 接受（Accepted，用户授权下的产品决策记录） |
| 关系 | 约束 `internal/audit/retention.go` 的 `RetentionSweeper` 交付形态与运维手册 `docs/deployment.md` §10.1；回答 M-02 行遗留的「容量/生命周期/异地保存/对象存储 WORM 未做」缺口 |
| 上游 | PR #543（retention sweep 接线）、`docs/tender-evidence-pack-2026-11.md` M-02（留存 ≥6 月、防篡改、可导出）、招标登记 M-02/M-04 行 |
| 下游 | `docs/deployment.md` §10.1 运维流程；无代码行为变化、无动作面变化、无 docgen 计数变化 |

## 1. 背景

#543 把 `audit.retention_days`（默认 180，`audit.retention_sweep_interval` 默认 1h、`<=0` 禁用）接线为 serve 侧清扫：`RetentionSweeper.SweepOnce`（`internal/audit/retention.go:75`）把 `timestamp` 早于 `now - retention_days` 的审计行**导出**到追加式 JSONL（`<dataDir>/audit-archive/audit-archive.jsonl`，`os.O_APPEND|os.O_CREATE`，0600），并写一条 `retention_archive` 审计动作留痕。**活表行永不删除**：audit 表挂 WORM 触发器（`worm_prevent_audit_delete` 中止 DELETE）与全局哈希链，删行会断 `audit verify`。

遗留的产品决策（招标登记 M-02 行）：归档文件的**容量规划、生命周期（是否轮转/切割）、异地保存、对象存储 WORM** 均未定。本 ADR 在用户授权下补上这组决策。

## 2. 关键机制事实（决策依据）

`RetentionSweeper` 的幂等去重**以归档文件本身为账本**：

- `NewRetentionSweeper` 构造时调用 `loadArchived()`（`internal/audit/retention.go:172-186`）扫一遍既有 JSONL，把每行 `audit.id` 装进内存 `archived` 集合；
- `SweepOnce` 导出前逐行查 `archived[a.ID]`（`retention.go:99`），已归档的跳过；
- 由于活表行**永不删除**，任何仍在库内的超龄行永远满足重导条件——账本文件一旦缺失，重启后这些行会被**全部重新导出**。

推论：对活跃 JSONL 做 rename/truncate/按月切割，都会在下次 serve 重启后产生重复归档行（数据不丢——库与旧副本都在——但破坏「一行只归档一次」并使文件膨胀）。

## 3. 决策

1. **活表：维持永不删除**（现状，无新机制）。留存下限天然满足 M-02。
2. **JSONL：追加式永续，不做轮转/切割**。文件即去重账本，任何切割都需先给 sweeper 增加持久化水位（如按 id 高水位表），属产品级改动——**现阶段不做**；若未来确需，另行立项并修订本 ADR。
3. **异地留存：每日快照到对象存储，启用 WORM/合规保留**。保留期底线 180 天（对齐 `retention_days` 与 M-02「≥6 个月」），**建议 1 年**；每个副本附带 `.sha256` 校验和（与 `levee backup` 的 sidecar 口径一致）。LEVEE **不内置上传**——归档本地 JSONL 之外的上传、WORM 设置由运维以 cron/rclone 等标准工具执行（诚实边界：产品交付的是归档文件本身）。
4. **容量估算与监控**：每行 0.5–2 KiB（`state.Audit` 的 JSON 序列化）。估算公式：`日均审计条数 × 1.5 KiB × 天数`；参考值：1 万条/天 ≈ 5.5 GB/年。数据卷使用率 80% 告警（接 §9 监控）。
5. **恢复演练**：异地副本的恢复（下载 → `.sha256` 校验 → 抽行比对 `audit list`）每年至少一次，纳入 `docs/deployment.md` §10 检查单。

## 4. 重开条件

出现下列任一情况时重开设计：

- 审计量级使单文件不可运维（如 >50 GB 或扫尾 `loadArchived` 启动耗时不可接受）——届时先做「持久化水位 + 安全切割」立项；
- 标书/客户要求归档直导第三方 SIEM 或双活容灾；
- 对象存储不可用但合规要求异地上链/磁带留存。
