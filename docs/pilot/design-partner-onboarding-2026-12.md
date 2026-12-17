# LEVEE 设计伙伴接入包（v1.5，2026-12）

适用定位：[ADR-011](../adr/ADR-011-execution-control-plane-positioning.md) 的数据库执行与回滚控制面。
配套材料：[数据库高危变更试点包](db-change-package-2026-12.md)。

状态：**接入流程与门槛已定义，尚无已签约设计伙伴**。本文不声称已有客户、收入或生产验收。

## 1. 接入门槛（先过机器检查，再排演示）

设计伙伴的信息先填成一份**脱敏 JSON**，用仓库内检查器判定，不靠口头确认：

```bash
python scripts/check_partner_intake.py \
  --input docs/pilot/partner-intake.example.json
```

退出码：

- `0`：可以进入排期（仍可能带 ICP 偏差 warning）；
- `1`：存在 blocker，先补齐，不排演示；
- `2`：JSON 不可读。

检查器强制的最小条件：

| 条件 | 为什么 |
|---|---|
| `scenario.environment` 是 `non_production` / `staging` / `lab` | 试点第一条变更不得在生产库上试错 |
| `scenario.contains_production_data=false` | 不把真实生产数据带进试点证据 |
| DBA、审批人、审计人三个角色是不同的人 | 防止「DBA 自己批自己」，也是试点要验证的审批分离 |
| 回滚策略是 `snapshot` / `undo` / `compensating` 且有 ≥20 字具体说明 | 没有回滚方案的变更不适合作为第一条试点 |
| 凭据只给 `vault://` / `secret://` / `env:` 引用 | 原始 DSN/密码不得进入仓库、聊天或证据包 |
| 承诺真实非生产变更、两次反馈、接受无 SLA | 只愿看 PPT 的伙伴不进入试点 |

`partner.headcount` 或年变更量超出主 ICP（50–500 人、100–1,000 次/年）只给 warning，
但必须在试点记录里写明偏差及原因，不能静默忽略。

检查器还会递归扫描所有字符串字段：任何位置出现 `user:pass@tcp(...)`、`mysql://`、
`postgres://`、`password=` 或私钥 PEM 都会拒绝整份 intake，而不只检查
`security.dsn_secret_reference`。凭据只能以 `vault://`、`secret://` 或 `env:` 引用出现。

## 2. 角色与职责

| 角色 | 伙伴侧职责 | LEVEE 侧对应 |
|---|---|---|
| 试点负责人（`partner.contact`） | 排期、场景选择、内部协调 | 交付负责人 |
| DBA（`roles.dba`） | 提供非生产库、执行/核对变更 | 不代替客户操作生产库 |
| 审批人（`roles.approver`） | 按 plan hash 审批，不接受口头改计划 | 演示审批绑定与换计划重批 |
| 审计人（`roles.auditor`） | 独立看证据包，确认可对外/对内交代 | 演示 audit verify/export |
| 证据负责人（`roles.evidence_owner`） | 收集、脱敏、保存证据，决定保留期 | 提供导出命令与清单 |

## 3. 接入时间线

| 阶段 | 时间 | 交付 | 退出条件 |
|---|---|---|---|
| D-10 | 接入前 | 脱敏 intake JSON + 检查器 `READY` | 无 blocker |
| D-7 | 环境 | 非生产库副本、最小权限账号、secret 引用、网络可达性确认 | DBA 与审批人确认场景 |
| D-3 | 演示 | 30 分钟试点包演示（`docs/pilot/db-change-package-2026-12.md` §3） | 伙伴指出至少一个不信任点或书面确认可进入第一条变更 |
| W1–W2 | 第一条真实非生产变更 | 发起→计划→审批→执行→回滚/验证→证据包 | 审计人看过 `dbchange show` 与 audit 导出 |
| W3–W4 | 复盘 | 指标记分卡 + 失败点清单 | 决定第二条变更或停止 |
| W5–W8 | 付费决策 | 试点结论 | 达到止损判据或明确不继续 |

时间线是上限，不是承诺；不承诺驻场、7×24 或 SLA。

## 4. 环境与数据边界

- **只用非生产副本**；第一条变更不碰生产库，不做生产故障注入。
- 数据库账号最小权限：只授予试点库/表所需权限，不用 root；凭据通过 `vault://`、
  `secret://` 或 `env:` 注入，不进 JSON、日志、截图或聊天。
- 证据包脱敏：去掉 DSN、密码、token、私钥、完整主机名/IP；保留数据库引擎与版本、
  表名（如客户允许）、plan hash、审批人标识（可用化名）、run id、时间与判定。
- 试点环境与 LEVEE 控制面之间只走客户允许的通道；不使用 AWS 资源，不引入外部 SaaS。
- 证据默认保留 30 天（`evidence.retention_days`，最低 7 天），到期删除；客户要求更长时
  在试点协议里单列。

## 5. 证据包清单

一次试点 run 交付一个目录（命名 `pilot-<partner>-<run-id>-<date>/`）：

1. `intake.json`：脱敏 intake 与检查器 verdict；
2. `plan.json` / `plan_hash.txt`：审批绑定的计划制品与 hash；
3. `approvals.json`：审批人、时间、批准的 hash；
4. `execution.json`：步骤、状态、失败/回滚 verdict；
5. `rollback/`：快照或补偿证据、恢复后核对结果；
6. `audit-verify.txt`、`audit-export.*`：`valid=true` 与导出文件；
7. `dbchange.txt`：`levee dbchange show <run-id>` 合成的发布单；
8. `boundaries.md`：本次未覆盖项（HA、裸机、2FA、国密、录像等）。

`dbchange show` 只从既有制品派生，不重算、不写回；若它显示缺失字段，就如实记录缺失，
不要手工补一份「看起来完整」的证据。

## 6. 指标记分卡（ADR-011 §2.5）

每个伙伴每次试点 run 记录一行；没有数据的格子写 `not_measured`，不要填 0 冒充。

| 指标 | 定义 | 采集点 |
|---|---|---|
| `time_to_first_change` | 环境就绪到第一条变更完成/回滚的分钟数 | D-7 到 W1 结束 |
| `change_duration` | 发起→完成/回滚的分钟数 | run 时间戳 |
| `rollback_success` | 回滚成功 run 数 / 触发回滚 run 数 | 执行与回滚 verdict |
| `rollback_evidence_complete` | 证据包第 5 项齐全的 run 数 / 回滚 run 数 | 证据验收 |
| `audit_export_pass` | 一次导出即通过（无手工修补）的次数 / 总次数 | 审计人验收 |
| `unapproved_execution_blocked` | execution pin/审批绑定拦截次数 | 审计/执行日志 |
| `paid_pilot_intent` | 明确进入付费流程（是/否/待定） | W7–W8 |
| `can_explain_three_points` | 客户能复述 plan hash 绑定、回滚、审计三点（是/否） | 复盘访谈 |

止损判据沿用试点包 §8：6–8 周内至少 2 家跑完一条真实非生产变更、至少 1 家愿意进入
付费流程；达不到不加功能救场，先判断楔子是否不够痛或定位不对。

## 7. 明确不承诺

- 不承诺生产就绪、HA、裸机验收、SLA、7×24、驻场；
- 不承诺替代堡垒机/4A/等保审计平台、CMDB、通用 workflow 或 AIOps；
- 不把 Mimosa/静态扫描通过说成安全审计通过；
- 不把「演示通过」写成「客户已验收」；
- 不在试点期间接新的 AI/集群/插件/跨资产需求，不为单个客户改核心状态机。

## 8. 当前缺口（如实登记）

- 尚无已签约设计伙伴，本文是接入工具与流程，不是客户名单；
- 尚无真实客户环境的第一条变更记录与指标数据；
- 试点包 §3 的 30 分钟演示仍以实验室 MySQL/PG 为准，未在客户网络内复跑；
- `dbchange show`、`audit verify/export` 已有自动化测试，但客户侧证据保留与脱敏
  仍需人工复核。

补齐顺序：先用检查器接收 2–3 家候选伙伴的脱敏 intake → 排 30 分钟演示 → 跑第一条
真实非生产变更 → 用第 6 节记分卡复盘。没有 intake `READY` 的伙伴不进入演示排期。
