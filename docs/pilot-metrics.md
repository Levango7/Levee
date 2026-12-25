# 试点指标口径（v1.27）

本文件把 `docs/release-candidate-v1.27.0.md` §5 提到的四项试点指标——**MTTR、采纳率、回滚成功率、证据完整性**——落成可测口径：定义、权威数据源、采集命令、口径陷阱。

**非目标**：不新增功能，不定义验收阈值（阈值由试点合同/验收方给出）。本文件只保证同一份数字在不同时间、不同人手里算出来一致。

适用对象：受控试点 / POC 现场（A-4 最小真实环境演练、A-5 多节点浸泡）。数据全部来自现有 CLI 与数据库，无需额外组件。

## 0. 数据源与时间口径

| 项 | 位置 |
|---|---|
| 数据库（SQLite，默认） | `<server.data_dir>/levee.db`，默认 `~/.levee/data/levee.db` |
| 数据库（PostgreSQL） | 同库名同表，SQL 基本通用（时间运算见 §2 说明） |
| 审计（哈希链 + 动作流水） | `audit` 表；CLI：`levee audit list <run-id>` / `levee audit export <run-id> [--format json\|csv]` / `levee audit verify <run-id>` |
| 步骤执行记录 | `steps` 表（`started_at` / `completed_at` / `status` / `not_executed`） |
| 审批链 | `approvals` 表；`levee audit report` 的每个 run 会渲染审批链 |
| 变更列表 | `levee list [--status ...] [--json]` |

时间纪律：

- 库内时间列是 **RFC3339 文本**（`internal/state/trend.go:1-16` 记录了实测结论：SQLite 的 `strftime` / `datetime` 对这类文本返回 NULL）。**不要用 SQL 做时间差**；时间运算放到脚本侧解析，或直接用 CLI 的 `--since/--until`（Go 解析，时区正确）。
- 周报统一用 UTC 记录，注明窗口（`since` 含、`until` 不含）。
- 试点数据与演示数据隔离：给试点建独立租户（`tenant`），统计时按租户过滤，避免 demo run 污染分母。

## 1. 变更采纳率（Adoption）

**定义**：统计窗口内，生产变更总数中「经 LEVEE 真实派发执行」的比例。

- 分子（LEVEE 侧可算）：窗口内至少有一个**真实派发**步骤的 change run 数。`steps.not_executed = 0` 排除「派发前拒绝」（v16 语义），`status IN ('success','failed')` 排除 skipped。
- 分母（LEVEE 侧不可算）：同期生产变更总数，来自工单/发布系统的**外部台账**。LEVEE 不持有未进入它的变更，任何「LEVEE 内分母」都会把采纳率算成 100%。

采集：

```sh
levee list --json --limit 10000 > runs.json   # 窗口内 run（建议按租户/时间过滤）
```

```sql
-- SQLite / PostgreSQL 通用：窗口内真实派发过的 run 数
SELECT COUNT(DISTINCT r.id)
FROM runs r
JOIN steps s ON s.run_id = r.id
WHERE s.not_executed = 0
  AND s.status IN ('success','failed');
```

窗口过滤：时间列是 RFC3339 文本，先查一行确认形态（`SELECT created_at FROM runs LIMIT 1;`）。若全部为 UTC（以 `Z` 结尾），字符串比较可用于窗口过滤；若含本地偏移（`+08:00`），在脚本里解析后再比较。

周报同时记录：分子、外部分母、比例、口径备注（如「仅统计核心库变更」）。

## 2. MTTR（失败 → 回滚完成）

**定义**：从「变更失败被发现」到「回滚完成并落账」的时长，只统计**失败后确实回滚**的 run。

- 回滚完成时刻（LEVEE 权威）：`audit` 表中该 run 的 `action = 'rollback'` 行，`result` 为 `rolled_back` / `rolled_back_partial` / `rollback_incomplete` 之一，`timestamp` 即落账时刻（`internal/grpc/change_service_lifecycle.go:838,900`）。
- 失败发现时刻：以工单/告警的「故障开始时间」为准（外部）。若试点只接受系统内近似，可用失败步骤的 `steps.completed_at`（`status='failed' AND not_executed=0`）。

**dry-run 不计**：回滚预演不写审计行，天然不在分母内。

采集（SQLite，脚本侧解析时间）：

```python
import sqlite3, datetime as dt

db = sqlite3.connect("<data_dir>/levee.db")   # 换成实际路径
q = """
SELECT r.id,
       (SELECT MAX(s.completed_at) FROM steps s
         WHERE s.run_id = r.id AND s.status = 'failed' AND s.not_executed = 0) AS failed_at,
       (SELECT MIN(a.timestamp) FROM audit a
         WHERE a.run_id = r.id AND a.action = 'rollback'
           AND a.result IN ('rolled_back','rolled_back_partial','rollback_incomplete')) AS rollback_at
FROM runs r
WHERE r.status IN ('rolled_back','rolled_back_partial','rollback_incomplete')
"""
for rid, failed_at, rollback_at in db.execute(q):
    if not failed_at or not rollback_at:
        continue
    t0 = dt.datetime.fromisoformat(failed_at.replace("Z", "+00:00"))
    t1 = dt.datetime.fromisoformat(rollback_at.replace("Z", "+00:00"))
    print(rid, round((t1 - t0).total_seconds() / 60, 1), "min")
```

**口径陷阱**：

- 分母是「失败且已回滚」的 run。失败但**未回滚**的 run 不进 MTTR，单独计数（见 §4 的证据完整性；`levee audit report` 的 `Failed` 计数含 `rollback_incomplete`）。
- 操作员在变更成功前主动回滚的 run 没有失败步骤，MTTR 不适用。
- 外部故障开始时间与 LEVEE 失败落账时间往往不同，周报必须写清用了哪个。

## 3. 回滚成功率（Rollback Success Rate）

**定义**：窗口内回滚尝试中，完整回滚（`rolled_back`）的比例。

分母：`audit` 表 `action='rollback'` 的行数（一次尝试一行；dry-run 不落审计，天然排除）。
分子：其中 `result='rolled_back'` 的行数。`rolled_back_partial`（部分回滚）与 `rollback_incomplete`（回滚未完成）计为**失败**，并逐条列出原因。

采集：

```sql
-- 全库分布（窗口过滤按 §0 的规则在脚本侧做）
SELECT result, COUNT(*) AS n
FROM audit
WHERE action = 'rollback'
GROUP BY result;
```

成功率 = `rolled_back / (rolled_back + rolled_back_partial + rollback_incomplete)`。

`levee audit report --since <date> --until <date> --output pilot-report.html` 会在每个 run 下渲染回滚记录（Action / Actor / Result / Timestamp），用于逐条复核。

## 4. 证据完整性（Evidence Completeness）

**定义**：窗口内每个终态 run 是否同时满足：

1. **哈希链完整**：`levee audit verify <run-id>` 退出码 0（退出码 6 表示校验失败）；
2. **审批链可见**：`levee audit report` 中该 run 渲染出审批记录（或该 run 命中自动批准规则且报告中标注）；
3. **回滚记录匹配**：若 run 状态为 `rolled_back` / `rolled_back_partial` / `rollback_incomplete`，存在对应的 `action='rollback'` 审计行且 `result` 与 run 状态一致。

采集：

```sh
levee audit report --since 2026-12-01 --until 2026-12-31 --output pilot-report.html
```

报告 Summary 已给出 `Total change runs` / `Completed` / `Failed` / `Rolled back` / `Cancelled` / `Interrupted` / `Hash chains verified intact` / `Hash chains broken`（状态归并见 `cmd/levee/cmd_audit_report.go:205-223`：`failed + rollback_incomplete` 计 Failed，`rolled_back + rolled_back_partial` 计 Rolled back）。

逐 run 复核：

```sh
levee list --status rolled_back --json | jq -r '.data[].id' |
  while read -r id; do levee audit verify "$id" >/dev/null 2>&1 || echo "BROKEN $id"; done
```

完整性 = 三项全满足的 run 数 / 终态 run 数（`completed`、`failed`、`cancelled`、`rolled_back*`、`interrupted`）。链断即 0 容忍：`Hash chains broken` 必须为 0 才可签署。

## 5. 试点周报模板

| 指标 | 本周 | 累计 | 分母来源 | 备注 |
|---|---|---|---|---|
| 变更采纳率 | | | 外部工单台账 | 分子=真实派发 run 数 |
| MTTR（分钟） | | | 失败且已回滚 run | 注明「故障开始」来源 |
| 回滚成功率 | | | rollback 审计行 | 失败项逐条列原因 |
| 证据完整性 | | | 终态 run 数 | 链断数必须为 0 |

每期附：`pilot-report.html`、`levee --version`、窗口起止（UTC）、租户过滤条件。

机器可检形态：周报数据落成一份 JSON 记分卡后，用
`python scripts/check_pilot_metrics.py --input <scorecard.json>` 过机器门禁
（退出码 0/1/2，与 `check_partner_intake.py` 一致）。合法形态与字段口径见
`docs/pilot/pilot-metrics.example.json`；该 example 已接入 CI release-gate。
记分卡不替代人工复核——它只钉「口径陷阱」（外部分母、失败未回滚单独计数、
dry-run 排除、链断 0 容忍、not_measured 不许填 0 冒充）。

## 6. 口径陷阱清单（先看再算）

- **分母外置**：采纳率的分母永远不在 LEVEE 里，不要用「LEVEE 内 run 数」当分母。
- **时间不落 SQL**：SQLite 时间列是 RFC3339 文本，`strftime`/`datetime` 返回 NULL；用脚本解析或 CLI 窗口。
- **dry-run 不出数**：回滚预演、计划预览都不写审计，不能算「已回滚」。
- **拒绝不是执行**：`steps.not_executed = 1`（派发前拒绝）不能算进采纳率分子，也不进 MTTR。
- **状态归并**：`rollback_incomplete` 在报告里计 Failed、在回滚成功率里计失败——两处都要说明。
- **租户隔离**：demo/演练 run 必须过滤，否则把「演示成功率」写成「试点成功率」。
- **审计归档**：`levee backup` 只覆盖数据库；`<data_dir>/audit-archive/audit-archive.jsonl` 需单独留存（见 `docs/deployment.md` §10），否则跨期复盘会缺证据。

## 7. 与其他文档口径的对照（单一权威声明）

仓库里存在三处与试点有关的指标清单，自 2026-12-26 起按以下映射统一，**不再各造定义**：

- **本文件 §1–§4（四项）是周报数字的唯一口径**：MTTR、采纳率、回滚成功率、证据完整性；机器门禁 `scripts/check_pilot_metrics.py` 只检这四项的记分卡。
- **`ADR-011` §2.5 的六项验收指标** 是决策层清单，逐项映射到下面字段：

| ADR-011 §2.5 | 落到哪里 |
| --- | --- |
| 一次安全变更的端到端时长（发起→完成/回滚） | `design-partner-onboarding` §6 的 `change_duration`（**不是 MTTR**：MTTR 只统计失败且已回滚的 run） |
| 回滚成功率与回滚证据完整率 | 本文件 §3 回滚成功率 + §4 证据完整性；逐 run 细项见 onboarding 的 `rollback_success` / `rollback_evidence_complete` |
| 审计导出一次通过率 | onboarding `audit_export_pass` |
| 被拒绝的未审批执行次数 | onboarding `unapproved_execution_blocked`（execution pin/审批绑定拦截） |
| 安装到首个成功变更的时长 | onboarding `time_to_first_change` |
| 试点转付费/续费意向 | onboarding `paid_pilot_intent` |

- **`design-partner-onboarding` §6 的八项**是 ADR-011 六项的字段化记录表（字段名见上表）；`can_explain_three_points` 是复盘访谈的定性项，不入数字口径。
- 冲突处理：数字对不上时以本文件 §1–§4 的算法为准，并回到 `check_pilot_metrics.py` 的报错项逐条核对；ADR-011 / onboarding 的文字只作决策与字段名引用，不改算法。
