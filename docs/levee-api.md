# LEVEE CLI 命令与 API 设计

| 元信息项 | 内容 |
| --- | --- |
| 文档标题 | LEVEE CLI 命令与 API 设计 |
| 文档类型 | API / 命令设计文档 |
| 版本 | v0.1 |
| 日期 | 2026-08-15 |
| 关联文档 | levee-design.md（LEVEE 设计文档 v1.0） |
| 适用范围 | LEVEE CLI 全部命令、REST API V1 端点、配置与退出码规范 |

---

## 第1章 设计原则

### 1.1 CLI 优先

LEVEE 遵循 R2 红线"变更必须可回滚"与 D2 中"CLI 优先"的体验约束：所有变更生命周期操作、SQL 审核（`sqlreview`）、模板管理、目标管理、审计、漂移检测、凭据、权限、系统管理操作均可通过 CLI 完成，不强制 Web UI。Web UI（V1 门户）是 CLI 的可视化层，不引入 CLI 没有的能力，二者共用同一编排后端。

CLI 输出结构化：默认人类可读（表格 + 彩色状态），`--json` 切换机器可读，便于嵌入 CI / CD 与脚本。所有命令均可在批处理 / 流水线中调用，退出码语义稳定（见第11章）。

### 1.2 命令风格

采用子命令式风格，统一前缀 `levee`，层级不超过三层：

```
levee <command> [subcommand] [positional] [options]
```

命令名采用小写连字符（kebab-case），选项采用 `--long` 形式（短选项仅保留高频 `-f` / `-o` / `-h`）。子命令按资源域分组（变更、模板、目标、审计、漂移、凭据、权限、系统），跨域操作挂在顶层（如 `apply` / `rollback` 属变更域）。

### 1.3 输出格式

默认人类可读：列表用表格，单对象用字段对齐块，状态用彩色（绿 = 成功 / 通过，黄 = 进行中 / 警告，红 = 失败 / 驳回，灰 = 跳过 / 归档）。`--json` 输出结构化 JSON（见第12章），`--quiet` 仅输出对象 ID，`--verbose` 输出调试日志。

### 1.4 退出码规范

退出码语义稳定，脚本可按退出码分支处理，详见第11章。

### 1.5 配置文件

全局配置位于 `~/.levee/config.yaml`，支持多 profile 切换（`--profile <name>`），环境变量 `LEVEE_*` 覆盖配置项，详见第14章。

---

## 第2章 变更生命周期命令

变更生命周期对应设计文档 D4 闭环：`创建（new）→ 审批 → apply → verify → (回滚 | 归档)`，其中验证门禁与失败回滚在 `apply` 阶段内部完成。CLI 没有独立的 `plan` 子命令——计划生成是 API 层能力（gRPC `ChangeService/PlanChange` 及对应 REST 端点），由 apply 流程内部调用。本章命令覆盖该闭环的全部操作，包括创建、克隆、查看、审批、执行、暂停 / 恢复、取消 / 重试、回滚、日志诊断、归档关联。

### 2.1 创建变更

从已注册模板实例化创建新变更（对应 D2 模板实例化）。

命令示例：从模板实例化创建变更

```bash
levee new db-migrate \
  --params table=orders,batch_pct=10%,grace_period=5m
```

表：new 命令参数说明表

| 参数 | 类型 | 必填 | 说明 |
| --- | --- | --- | --- |
| `<template>` | string | 是 | 已注册模板名（位置参数），实例化时填参数 |
| `--params key=val,...` | map | 否 | 输入参数，逗号分隔的键值对 |

可用模板通过 `levee template list` 查看，详情用 `levee template show <name>`。
创建成功后产出新的 run-id，状态为 `draft`、审批状态 `pending`，进入审批闭环。

### 2.2 克隆变更

基于历史 run 生成可编辑副本，保留原参数与批次结构，用于"上次成功再来一次"（对应 D2 变更克隆）。

命令示例：克隆历史变更

```bash
levee clone run-20260812-001 \
  --override table=order_items,batch_pct=5%
```

表：clone 命令选项参数说明表

| 选项 | 类型 | 必填 | 说明 |
| --- | --- | --- | --- |
| `<change-id>` | string | 是 | 源变更 run-id |
| `--override key=val,...` | map | 否 | 覆盖原参数，未覆盖项沿用原值 |
| `--new-label <text>` | string | 否 | 新变更标签，默认沿用原标签加 `-clone` 后缀 |

克隆产出新的 run-id，状态为 `draft`，需重新走 plan + 审批闭环，不复用原审批。

### 2.3 查看变更

命令示例：查看单条变更详情

```bash
levee show run-20260815-001
```

输出含四段：基本信息（Run id / Workflow / Template / Status / Approval / Creator / 创建与更新时间）、
`Batches`（每批 status / hosts / ok / fail）、`Steps`（host / action / status）、`Traces`（actor / at）。
实现见 `cmd/levee/cmd_show.go:135-163`，它只读 `GetRun` / `ListBatches` / `ListSteps` / `ListTraces`。

> **这里曾有五项过头声明，已按实测收回**：plan 摘要、plan_hash、门禁结果、当前阶段、关联工单
> **都不在 `levee show` 的输出里**。现状：`plan_hash` 只在 `levee diff` 的字段比较中出现
> （`cmd/levee/cmd_diff.go:132-133`）；门禁判定明细、run 当前阶段、ITSM 关联工单在 CLI 与 REST
> **都还没有读出口**（`levee gate` 只做 human gate 的 approve/reject 写侧；REST 侧只有
> `POST /gates/verify`，审批历史 `ListApprovals` 也只被服务端内部判定与 CLI 直连 store 使用）。
> 这一族缺口同时也是 Web UI 变更详情页（P0-1）做不出来的原因，登记在项目 roadmap 的 P0 项。

命令示例：列出变更

```bash
levee list --status running,approved --template group-web --limit 20
```

表：list 命令选项参数说明表

| 选项 | 类型 | 必填 | 说明 |
| --- | --- | --- | --- |
| `--status <s1,s2,...>` | enum list | 否 | 按状态过滤（逗号分隔，**精确匹配** `run.status`）：draft / planned / pending / approved / rejected / running / paused / completed / failed / cancelled / rolled_back / rolled_back_partial / rollback_incomplete / interrupted / archived。权威定义见 `internal/grpc/change_service.go`（`isValidTransition` / `terminalRunStatuses`）；CLI 不做白名单校验，未列出的值会被原样透传给 store 过滤 |
| `--target <label=val>` | label | 否 | 按目标标签过滤，如 `group=web`、`az=a` |
| `--template <name>` | string | 否 | 按模板名过滤 |
| `--initiator <user>` | string | 否 | 按发起人过滤 |
| `--from <date>` | date | 否 | 起始时间，ISO8601 |
| `--to <date>` | date | 否 | 截止时间 |
| `--limit <n>` | int | 否 | 返回条数，默认 20 |
| `--offset <n>` | int | 否 | 偏移量，分页 |

### 2.4 审批变更

对应 D4 审批阶段分级（标准 / 高危 / 紧急）。

命令示例：通过审批

```bash
levee approve run-20260815-001 --comment "影响面已确认，SLO 基线正常"
```

命令示例：驳回审批

```bash
levee reject run-20260815-001 --reason "未提供回滚演练记录，驳回重提"
```

命令示例：转授权

```bash
# 转授权（delegate）尚无 CLI 入口：命令未实现，也未在任何已发布版本登记。
# 需要他人代签时，当前可用做法是把 `--as <subject>`（见全局选项表）交由具备审批权限的本人执行，
# 或直接由该审批人自己执行 approve。本节保留是为了让读者知道这里**没有**一条命令。
```

表：审批命令选项参数说明表

| 命令 | 选项 | 必填 | 说明 |
| --- | --- | --- | --- |
| `approve` | `--comment <text>` | 否 | 审批意见，留痕 |
| `reject` | `--reason <text>` | 是 | 驳回理由，发起人基于理由修改重提 |
| ~~`delegate`~~ | — | — | **未实现**：命令不存在；让审批人本人执行 approve，或用 `--as` 代签 |

高危审批要求至少 2 人审批且不能是发起人，第二审批人通过同一 `approve` 命令追加审批。紧急审批通道超时自动驳回并升级 oncall。

### 2.5 执行变更

命令示例：执行已审批变更

```bash
levee approve run-20260815-001   # 先通过审批（或用 --force 跳过审批检查）
levee apply run-20260815-001
```

计划生成（目标预检、影响面分析、冲突检测、plan_hash 锁定）由服务端在
apply 流程内通过 `ChangeService/PlanChange` 完成；紧急情况可用
`levee apply <run-id> --force` 跳过审批检查强制执行。

`apply` 前强制校验 plan_hash 与审批时一致，不一致阻断（防止审批后偷改参数）。apply 阶段依次：快照创建 → 分批执行 → 批次间门禁 → 全量门禁 → 归档。

表：apply 命令选项参数说明表

| 选项 | 类型 | 必填 | 说明 |
| --- | --- | --- | --- |
| `<change-id>` | string | 是 | 已审批变更 run-id |
| `--batch <n>` | int | 否 | 仅执行到第 n 批后暂停，用于手动分批推进 |
| `--skip-gate <name>` | string list | 否 | 跳过指定门禁，需管理员权限，留痕 |
| `--no-rollback` | bool | 否 | 失败不自动回滚，需管理员权限，留痕 |

### 2.6 暂停 / 恢复

对应 D4 主动暂停与恢复（4.4.4.4）和全局暂停（4.4.7）。

命令示例：暂停单条变更

```bash
levee pause run-20260815-001
```

暂停后已完成批次保留，未开始批次不进。暂停 / 恢复留痕，需有权限操作。

命令示例：恢复单条变更

```bash
levee resume run-20260815-001
```

从暂停点恢复，不重跑已完成批次。

命令示例：全局暂停（紧急止血）

```bash
levee pause-all --reason "全局 SLO 异常，暂停所有变更止血"
```

`pause-all` 暂停所有进行中的 run，需高权限操作，留痕。用于全局故障止血。

命令示例：全局恢复

```bash
levee resume-all
```

恢复所有因 `pause-all` 暂停的 run，单独 `pause` 的 run 不受影响。

### 2.7 取消 / 重试

对应 D4 操作全集（4.4.8）中的 cancel、retry，以及单台重跑（4.4.4.5）。

命令示例：取消变更

```bash
levee cancel run-20260815-001 --reason "需求变更，取消执行"
```

取消未开始批次，已开始批次按策略（等待完成 / 强制中断）处理。需发起人或管理员权限。

命令示例：重试失败批次

```bash
levee retry run-20260815-001
```

从失败步骤继续，重试失败批次。重试次数有上限（默认 3），超限升级人工。

**上限由服务端强制，两个入口共用同一份预算**：CLI 与 `RetryChange` RPC（控制台走的那条）都按审计行计数——整轮重试数 `retry` 行、单台重跑数同主机同 Target 的 `retry_host` 行——达到 3 次后一律拒绝（CLI 退出码 5；RPC 返回 `ResourceExhausted`，REST 映射为 `429`），且**拒绝发生在执行之前**（被拒的重试不落地、不留行）。超限后的升级路径是重新规划并审批应用（`plan` → `approve` → `apply`）或克隆一条新变更——它们是不同的生命周期，不是"又一次重试"。

命令示例：单台重跑

```bash
levee retry-host run-20260815-001 web-03.example.com
```

批次内某台失败可单独重跑，不影响批次其他主机状态。对应 D4 单台重跑（4.4.4.5）。单台重跑按主机各自计数（每台独立 3 次上限）；主机列表为空的请求被拒绝，而不是当成"全部主机"——那是 `levee retry` 的语义。

### 2.8 回滚

对应 D4 回滚协议（4.4.6）：白名单 + 快照 + 按批逆序。

命令示例：回滚一条变更

```bash
levee rollback run-20260815-001
```

命令示例：先预览（只读，不补偿任何主机）

```bash
levee rollback run-20260815-001 --dry-run
```

CLI 走的是服务端同一套 `RollbackChange` 服务：准入检查、风险门禁、补偿派发、终态与审计行
都与控制台调用的是同一条路径。回滚按执行 batch 的逆序、batch 内步骤的逆序执行各步骤声明的
rollback 步骤；一条 run 的回滚已覆盖它声明的全部批次（没有 `rollback-all` 这条命令；跨 run
批量回滚由调用方按 run-id 循环 `levee rollback`）。回滚不受原 workflow 的变更窗口约束
（冻结期门禁管的是 plan/apply，不管回滚）。

**订正（2026-11-07）**：本节此前描述的 `--batch <n>`（仅回滚到第 n 批）与 `--force`
（跳过回滚后验证）两条选项从来不存在于 CLI——二进制里没有注册这两个 flag，表格写的是
一份没有实现的接口。同样地，「每批回滚后做回滚后验证」也不成立：手动回滚不经过闭包
执行器，`verify_after` 是前向执行路径上的门禁。

表：rollback 命令选项参数说明表

| 选项 | 类型 | 必填 | 说明 |
| --- | --- | --- | --- |
| `<run-id>` | string | 是 | 变更 run-id |
| `--dry-run` | bool | 否 | 预览：只报告会补偿与会跳过的主机，不补偿主机、不改写记录、不写审计行 |

> REST 侧另有 `POST /changes/{id}/rollback`，请求体支持 `runId` / `dryRun` / `autoApprove`，
> 响应含 `rolledBackHosts` / `skippedHosts`（见 §13 `dry_run` 语义）。

### 2.9 日志与诊断

对应 D4 实时日志（4.4.4.6）和 D7 审计 trace。

命令示例：查看变更日志

```bash
levee logs run-20260815-001 -f --target web-03.example.com
```

表：logs 命令选项参数说明表

| 选项 | 类型 | 必填 | 说明 |
| --- | --- | --- | --- |
| `<change-id>` | string | 是 | 变更 run-id |
| `-f, --follow` | bool | 否 | 实时跟随日志输出 |
| `--target <host>` | string | 否 | 仅显示指定目标机日志 |
| `--step <step>` | string | 否 | 仅显示指定步骤日志 |
| `--batch <n>` | int | 否 | 仅显示指定批次日志 |
| `--since <time>` | duration | 否 | 仅显示指定时间后日志 |

命令示例：变更前后 diff

```bash
levee diff run-20260815-001
```

对比变更前后目标机状态差异（基于快照）。两个 run-id 对比时：

```bash
levee diff run-20260812-001 run-20260815-001
```

对比两次 run 的参数与执行计划差异，对应 D4 操作全集（4.4.8）中的 diff。

命令示例：查看执行 trace

```bash
levee trace run-20260815-001
```

输出完整执行 trace：每个动作的输入、输出、耗时、目标机上下文、哈希链。对应 D7 审计 trace（4.7.1）。

### 2.10 归档与关联

命令示例：归档变更

```bash
levee archive run-20260815-001
```

归档需人工确认（回滚完成后不自动归档，对应 4.4.6.6）。归档写入 WORM 存储，不可篡改。

命令示例：关联 ITSM / Jira 工单

```bash
levee link run-20260815-001 --incident CHG-2026-0815
```

对应 D4 操作全集（4.4.8）中的 link，关联变更与 incident / 工单，用于审批留痕同步与复盘。

表：link 命令选项参数说明表

| 选项 | 类型 | 必填 | 说明 |
| --- | --- | --- | --- |
| `<change-id>` | string | 是 | 变更 run-id |
| `--itsm <ticket>` | string | 否 | ITSM 工单号（ServiceNow / 自研） |
| `--jira <issue>` | string | 否 | Jira issue key |
| `--incident <id>` | string | 否 | 事件 id，用于变更-告警关联 |

### 2.11 SQL 审核（数据库变更发布楔子）

`levee sqlreview` 按 LEVEE 的变更治理规则集审一批 SQL，逐条给 pass / warn / fail 判定。
它是**数据库变更发布楔子**的第一接触面（`product-positioning.md` §1）：解析器为嵌入的
Apache-2.0 组件（归属见根目录 `NOTICE`），20 条规则（SR-01..SR-20）的文案全部自撰。
两条诚实边界：整条读不了＝fail（带别方言标记语法时点名方言，说明是方言缺口而非语法错误）；
DDL 只读到一半（`PARTITION BY`、`CREATE TABLE … AS SELECT`、`FOREIGN KEY` 等）＝warn，
前缀的规则发现被抑制，由人工确认。

命令示例：审一批 SQL

```bash
levee sqlreview --sql "DELETE FROM t"
levee sqlreview --file change.sql --json
```

表：sqlreview 命令选项参数说明表

| 选项 | 类型 | 必填 | 说明 |
| --- | --- | --- | --- |
| `--sql <batch>` | string | 二选一 | 要审的 SQL 批，多条语句以分号分隔 |
| `--file <path>` | string | 二选一 | 存放 SQL 批的文件路径 |

`--sql` 与 `--file` 必须且只能给一个。verdict 为 **fail 时退出码 1**（按第11章「一般错误」），
便于 CI / 流水线卡点；warn 与 pass 退出码 0。`--json` 走第12章的标准信封（`data` 为完整结果，
含 `fail_count` / `warn_count`）。逐条规则清单与输出样例见 `cli-reference.md` 第29章。

**在治理链中的位置**：SQL 审核是「数据库变更发布」闭环的第一段——审过的 SQL 再经模板/工作流
进入 计划 → 审批 → 分批执行 → 验证门禁 → 自动回滚 → 审计留痕（本章第2章各节）。审核闸门
已接进 plan 生成前预检（失败即拒、结论入 plan 与审计报告；`internal/plan/generator.go` 的
`reviewWorkflowSQL`），执行器侧的破坏性语句判定已升到 AST 主判、审计报告接审核结论+plan_hash+
审批链（CHANGELOG Unreleased「接链三项」）；见 `product-roadmap.md` 的 P0「数据库变更发布楔子」行。

---

## 第3章 模板管理命令

模板管理对应 D2 模板实例化机制，模板带参数占位，实例化时填入具体值，编译期校验参数完整性。

命令示例：列出模板

```bash
levee template list --tag db
```

命令示例：查看模板详情

```bash
levee template show db-migrate
```

输出含：模板参数 schema、默认值、目标集声明、批次策略、审批级别、回滚声明。

命令示例：创建模板

```bash
levee template create --content ./templates/db-migrate.yaml --name db-migrate
```

命令示例：校验模板

```bash
levee template validate db-migrate
```

校验模板参数 schema 完整性、LEVEELang 编译期类型检查、回滚声明完备性。校验失败退出码 5。

表：template 子命令对照表

| 子命令 | 语义 | 权限 |
| --- | --- | --- |
| `list` | 列出已注册模板 | 任一用户 |
| `show <name>` | 查看模板详情 | 任一用户 |
| `create --file <path>` | 注册新模板 | 模板管理员 |
| `validate <name>` | 校验模板合法性 | 任一用户 |
| `update --file <path>` | 更新模板（生成新版本） | 模板管理员 |
| `delete <name>` | 删除模板（软删，保留历史 run 引用） | 模板管理员 |
| `version <name>` | 查看模板版本历史 | 任一用户 |

---

## 第4章 目标管理命令

目标管理对应 D1 执行通道与目标机抽象层（4.1.4）。

命令示例：列出目标机

```bash
levee target list --group web --status active
```

表：target list 选项参数说明表

| 选项 | 类型 | 必填 | 说明 |
| --- | --- | --- | --- |
| `--group <name>` | string | 否 | 按分组名过滤 |
| `--status <s>` | enum | 否 | active / frozen / retired |
| `--format <fmt>` | string | 否 | 输出格式（text） |

命令示例：目标机连通性检查

```bash
levee target check web-03.example.com --timeout 10s
```

执行建连 + noop 预检，对应 D1 目标可达性预检（4.1.7）。输出通道类型、握手耗时、认证方式、可达性结论。

命令示例：导入主机清单

```bash
levee target import --file ./hosts.yaml --default-group web
```

表：target import 选项参数说明表

| 选项 | 类型 | 必填 | 说明 |
| --- | --- | --- | --- |
| `--file <path>` | path | 是 | 主机清单 YAML 文件 |
| `--default-group <name>` | string | 否 | 未声明 `group` 的主机归入此分组（不存在时创建） |
| `--allow-env-conflict` | bool | 否 | 允许写入与该主机在 `target-ownership.yaml` 中环境不一致的 `labels.env`；覆盖写审计并打印警告 |

导入按地址（hostname + port）幂等：已存在的主机更新，新主机创建，清单中缺失的主机不会被删除。

**环境归属检查**：`<dataDir>/target-ownership.yaml` 声明过的主机，若清单会把它的 `env` 写成另一个值，导入默认失败并点名两侧环境。豁免只作用于本次调用（`--allow-env-conflict`），对应 REST `POST /targets/import` 的 `allow_env_conflict` 与 gRPC `ImportTargetsRequest.allow_env_conflict`；`AddTarget` 没有豁免。注册表未声明的主机不受影响。

### 4.4 target remove

移除目标机并清理相关状态。对应设计文档 4.3.2 显式动作 remove（移除并清理），需走审批闭环。

命令示例：移除目标机并清理相关状态

```bash
levee target remove <host>
```

表：target remove 选项参数说明表

| 选项 | 类型 | 必填 | 说明 |
| --- | --- | --- | --- |
| `<host>` | string | 是 | 目标机主机名或地址 |
| `--force` | bool | 否 | 跳过确认提示（不推荐），需管理员权限，留痕 |

说明：
- 需审批权限（高危操作）
- 移除后该目标机不再被管理，相关状态记录清理
- `--force` 跳过确认提示（不推荐）

### 4.5 target unmanage

停止管理目标机但保留状态记录。对应设计文档 4.3.2 显式动作 unmanage（仅停止管理），需走审批闭环。

命令示例：停止管理目标机但保留状态记录

```bash
levee target unmanage <host>
```

表：target unmanage 选项参数说明表

| 选项 | 类型 | 必填 | 说明 |
| --- | --- | --- | --- |
| `<host>` | string | 是 | 目标机主机名或地址 |

说明：
- 需审批权限
- 停止管理后不再执行变更和漂移检测，但历史审计记录保留
- 可通过 `target import` 重新纳入管理

---

## 第5章 审计与合规命令

对应 D7 可观测与审计（4.7）：每次 apply 产出 trace + 哈希链，写入 WORM 存储。

命令示例：列出审计记录

```bash
levee audit list
```

表：audit list 选项参数说明表

| 选项 | 类型 | 必填 | 说明 |
| --- | --- | --- | --- |
| `--from <date>` | date | 否 | 起始日期 |
| `--to <date>` | date | 否 | 截止日期 |
| `--who <user>` | string | 否 | 操作人 |
| `--action <type>` | enum | 否 | plan / approve / apply / rollback / pause / resume / cancel |
| `--change <id>` | string | 否 | 按变更 run-id 过滤 |
| `--limit <n>` | int | 否 | 返回条数 |

命令示例：查看单条变更审计详情

```bash
levee audit show run-20260815-001
```

输出完整审计链：plan、审批、apply 各批次、门禁结果、回滚（如有）、归档，含哈希链。

命令示例：导出审计记录

```bash
levee audit export --format json > ./audit-202608.json
```

支持 json / csv 两种格式，用于合规报送与外部审计平台对接。

命令示例：哈希链校验

```bash
levee audit verify run-20260815-001
```

校验 trace 哈希链完整性，任何中间篡改都会断链并报错。对应 D7 哈希链（4.7.1）与哈希链分片（4.7.2）。

---

## 第6章 漂移检测命令

对应 D3 状态与漂移（简化）。

> **本节命令形式已于 2026-11-01 按实际注册的 CLI 订正**：此前写作 `levee drift scan` / `levee drift show`，而仓里注册的是 `drift detect`（`cmd/levee/cmd_drift.go:101`）与 `drift report`（`cmd/levee/cmd_drift.go:754`）；目标用 `--host/--hosts` 指定，不存在 `--target` 标签表达式与 `--depth`。旧写法照着敲会直接报 unknown command / unknown flag。

本章只展开 `detect` 与 `report` 两条读取路径；`drift baseline`（基线管理）与 `drift schedule`（定时巡检）的完整语法、旗标与示例见 `docs/cli-reference.md` 第 22 章（22.2–22.10），此处不重复抄一份。

命令示例：触发漂移检测

```bash
levee drift detect --hosts web-01,web-02 --baseline ./baselines/web-20260801.yaml
```

对指定主机做一次性比对，产出报告，不自动纠正。报告含：每台目标机的期望状态、实际状态、差异项、严重级别。

命令示例：查看漂移报告与趋势

```bash
levee drift report --host web-01 --days 30
```

表：drift report 选项参数说明表

| 选项 | 类型 | 必填 | 说明 |
| --- | --- | --- | --- |
| `--host <host>` | string | 是 | 目标主机 |
| `--days <n>` | int | 否 | 趋势窗口天数，默认 30 |

表：drift detect 选项参数说明表

| 选项 | 类型 | 必填 | 说明 |
| --- | --- | --- | --- |
| `--host <host>` | string | 否 | 单台目标主机（与 `--hosts` 可叠加） |
| `--hosts <a,b>` | string | 否 | 逗号分隔的目标主机列表 |
| `--baseline <auto\|file>` | string | 否 | 基线来源，默认 `auto`（用已存基线）；给路径则用该文件 |
| `--baseline-name <name>` | string | 否 | `--baseline auto` 时选哪个已存版本，默认 `default`；与文件路径形式的 `--baseline` 互斥 |

---

## 第7章 凭据管理命令

对应 D8 安全与集成（4.8.1 凭据代理）。LEVEE 不直接持有目标机凭据，通过凭据代理（Vault / CyberArk / 自研 4A）按需获取，用完即弃。凭据管理命令操作的是凭据代理中的引用，不触碰凭据明文。

> 阶段说明：MVP 阶段采用本地 AES-GCM 加密存储凭据（见 mvp-tasks T047），凭据代理（Vault / CyberArk / 自研 4A）在 V1 引入。本章命令同时覆盖两种模式。

命令示例：列出凭据引用

```bash
levee secret list
```

命令示例：注册凭据引用

```bash
levee secret add --name web-ssh-key --type ssh-key --value "$(cat ~/.ssh/web_id_ed25519.pub)"
```

`--file` 内容上传至凭据代理，本地不留存。LEVEE 仅记录引用句柄，不存明文。

命令示例：轮换凭据

```bash
levee secret rotate --name web-ssh-key
```

触发凭据代理侧轮换，LEVEE 不感知轮换周期，仅在凭据获取失败时按 R7 产出结构化失败，不缓存旧凭据（对应 4.8.5）。

表：secret 子命令对照表

| 子命令 | 语义 | 权限 |
| --- | --- | --- |
| `list` | 列出凭据引用 | 凭据管理员 |
| `add` | 注册凭据引用 | 凭据管理员 |
| `rotate` | 触发轮换 | 凭据管理员 |
| `revoke` | 吊销凭据 | 凭据管理员 |
| `show` | 查看凭据元信息（不含明文） | 凭据管理员 |

---

## 第8章 权限管理命令

命令示例：列出用户

```bash
levee user list
```

命令示例：添加用户

```bash
levee user add --name user-a --team infra --role operator
```

命令示例：列出团队

```bash
levee team list
```

命令示例：添加团队

```bash
levee team add --name infra --env prod
```

表：角色权限对照表

| 角色 | 可执行操作 | 不可执行操作 |
| --- | --- | --- |
| `viewer` | list / show / logs / trace / audit | new / approve / apply / rollback / pause / cancel |
| `operator` | viewer 全部 + new / clone / apply / pause / resume / retry | approve / rollback-all / pause-all / secret / user |
| `approver` | viewer 全部 + approve / reject / delegate | new / apply / rollback / pause-all |
| `admin` | 全部操作 | 无 |

---

## 第9章 系统管理命令

命令示例：查看版本

```bash
levee version
```

输出 LEVEE 版本、构建时间、Git commit、Go 版本、部署形态（单机 / 集群 / 气隙）。

命令示例：读写配置

```bash
levee system config get server.data_dir
levee system config set log.level debug
```

`system config get` 接受 `server.*` / `database.*` / `log.*` / `permission.*` 下的只读键（`database.dsn` 以脱敏形式返回）；`system config set` 只接受 5 个可写键：`server.log_level` / `server.log_format` / `log.level` / `log.format` / `log.output`。不在白名单内的键会明确报错，而不是静默写进一个没人读的字段。

这五个键**真的生效**：进程启动时 logger 按 `log.level` / `log.format` / `log.output` 配置（级别 / 格式 / 输出位置，文件按追加模式打开、不做轮转）。`server.log_level` / `server.log_format` 是旧别名，仅在对应的 `log.*` 未显式设置时生效；两者都设置且不一致时以 `log.*` 为准。

命令示例：系统状态

```bash
levee system status
levee system status --remote --server levee.internal:9090
```

本地模式输出：`version`、`config_path`、`db_status`（`ok` / `unreachable`）、`db_driver`（`sqlite` / `postgres`）、`db_location`（脱敏端点），SQLite 形态另附 `db_path`；`db_error` 仅在探活失败时出现。

远程模式只输出服务端 `GetStatus` 携带的运行事实：`mode`（`remote`）、`server`、`version`（服务端构建）、`status`、`active_runs`、`paused_runs`、`uptime_seconds`、`store_type`、`warnings`，并用 `local_only` 列出不报的字段（`config_path` / `db_status` / `db_driver` / `db_location` / `db_path`）。配置路径与数据库端点不在远程输出里，因为 `GetStatus` 只做认证、不做策略判定，而 `GetConfig` 把这类部署拓扑放在 admin 门禁之后；需要服务端配置时用 `levee system config get <key>`（带 admin 凭据）。

`--quiet`：本地打印 `db_status`（`ok` / `unreachable`），远程打印服务端 `status`（`healthy` / `degraded` / `unhealthy`）。

命令示例：环境检查

```bash
levee system doctor
```

检查运行环境：配置文件合法性、store 连通性、凭据代理可达性、通道插件加载、网络隔离区跳板机配置、WORM 存储可写性。用于安装后自检与故障排查。

命令示例：本地直跑一条命令（调试逃生口）

```bash
levee run --shell "systemctl status nginx" --command-timeout 10s
```

在**本机**通过平台 shell（Windows `cmd /c`、其他 `sh -c`）执行一条命令行并输出结构化结果（命令、退出码、耗时、stdout/stderr；`--json` 输出 JSON）。**这是调试逃生口，不是变更执行路径**：不经 plan / 审批 / 批次，也不写审计或 trace 链；需要治理的操作请走变更流水线（`levee new` → `approve` → `apply`）。子进程退出码经 `[exit=N]` 约定透传为本命令退出码（超时为 8）；`--command-timeout` 是子命令预算，区别于全局 `--timeout`。

---

## 第10章 全局选项

全局选项可在任意命令前 / 后使用，优先级：命令行显式参数 > 环境变量 > 配置文件 profile > 配置文件默认。

表：全局选项对照表

| 选项 | 类型 | 默认 | 说明 |
| --- | --- | --- | --- |
| `--config <path>` | path | `~/.levee/config.yaml` | 配置文件路径 |
| `--profile <name>` | string | `default` | 配置 profile，用于多环境切换 |
| `--json` | bool | false | 输出 JSON 格式，机器可读 |
| `--quiet` | bool | false | 静默模式，仅输出对象 ID |
| `--verbose` | bool | false | 输出调试日志 |
| `--no-color` | bool | false | 禁用彩色输出，用于管道 / 日志归档 |
| `--timeout <duration>` | duration | `30m` | 单命令超时，超时退出码 8 |
| `--api <url>` | string | 配置文件 | 后端 API 地址，用于 CLI 直连集群形态 server |
| `--token <token>` | string | 配置文件 | API token，CLI 认证用 |

---

## 第11章 退出码规范

退出码语义稳定，脚本可按退出码分支处理。0 表示成功，非 0 表示失败，不同失败原因对应不同退出码。

表：退出码对照表

| 退出码 | 含义 | 典型场景 |
| --- | --- | --- |
| 0 | 成功 | 命令正常完成 |
| 1 | 一般错误 | 未分类错误，详见 stderr |
| 2 | 配置错误 | 配置文件解析失败、profile 不存在、必填项缺失 |
| 3 | 认证错误 | token 无效 / 过期、权限不足 |
| 4 | 审批被拒 | `approve` 被驳回、审批超时、审批人不合规 |
| 5 | 验证失败 | plan 预检失败、模板校验失败、参数类型不匹配 |
| 6 | 回滚失败 | 回滚本身失败、快照损坏、回滚后验证失败 |
| 7 | 连接失败 | 目标机不可达、通道握手失败、凭据代理不可达 |
| 8 | 超时 | 命令超时、门禁超时、审批超时 |

脚本示例：

```bash
levee apply run-20260815-001
case $? in
  0)   echo "变更成功" ;;
  6)   echo "回滚失败，需人工介入" ; notify_oncall ;;
  7)   echo "连接失败，检查目标机可达性" ;;
  8)   echo "超时，检查网络或调大 --timeout" ;;
  *)   echo "失败，退出码 $?" ;;
esac
```

---

## 第12章 输出格式

### 12.1 人类可读格式（默认）

输出为制表符对齐的表格（`PrintHuman` → `printHumanTable`，`text/tabwriter`）。**不含 ANSI 颜色**——状态以原文呈现，着色只存在于 `levee audit` 导出的 HTML 报告（`.status-*`）。

命令示例：人类可读输出示例

```bash
$ levee list
```

输出示例（取自真实运行）：

```
ID                    WORKFLOW_NAME  TEMPLATE_NAME  STATUS  APPROVAL_STATUS  CREATOR   CREATED_AT
run-9880784947509147  db-migrate     db-migrate     draft   pending          cli-user  2026-09-24 23:51:54
```

列集合固定为 `ID / WORKFLOW_NAME / TEMPLATE_NAME / STATUS / APPROVAL_STATUS / CREATOR / CREATED_AT`（`CREATED_AT` 格式 `2006-01-02 15:04:05`）。注意：**没有** `PROGRESS` 列——批次进度要用 `levee show <run-id>` 或 `levee logs`；`--quiet` 只逐行输出 run id。

### 12.2 JSON 格式（--json）

`--json` 输出结构化 JSON，便于脚本与 CI / CD 消费。所有命令统一外层结构：`data` 为业务数据，`meta` 为分页 / 耗时等元信息，`error` 为错误信息（成功时为 null）。

命令示例：JSON 输出结构

```bash
$ levee list --json
```

输出示例（取自真实运行）：

```json
{
  "data": [
    {
      "approval_status": "pending",
      "created_at": "2026-09-24 23:51:54",
      "creator": "cli-user",
      "id": "run-9880784947509147",
      "status": "draft",
      "template_name": "db-migrate",
      "workflow_name": "db-migrate"
    }
  ],
  "meta": {
    "count": 1,
    "limit": 20,
    "offset": 0
  },
  "error": null
}
```

行字段与 12.1 表格列一一对应（`id` / `workflow_name` / `template_name` / `status` / `approval_status` / `creator` / `created_at`）；`meta` 为 `count` / `limit` / `offset`（**没有** `total` / `elapsed_ms`）；`created_at` 为 `2006-01-02 15:04:05` 字符串，不是 RFC3339。

错误时结构（`levee show <不存在的 id> --json` 实测）：

```json
{
  "data": null,
  "meta": null,
  "error": {
    "code": 1,
    "message": "run \"run-does-not-exist\" not found"
  }
}
```

---

## 第13章 REST API（V1 门户用）

### 13.1 API 风格

RESTful 风格，支持两套路径：

- **RESTful 路径**（前端/Web UI 默认使用）：无前缀，如 `/changes`、`/templates/:name`、`/targets/:id`、`/audit/log`、`/system/version`。
- **gRPC 兼容路径**（向后兼容）：带版本前缀 `/api/v1/`，如 `/api/v1/ChangeService/ListChanges`。

资源命名用复数名词，子资源用路径嵌套（`/changes/:id/approve`）。HTTP 方法语义：GET 查询、POST 创建 / 动作、DELETE 删除。

成功响应体为 proto 消息直接序列化的 JSON（不带 12.2 的 `data`/`meta`/`error` 外层包装，字段约定见 13.6）；错误响应体为 `{"error": "<message>"}`。HTTP 状态码与 gRPC 状态码对齐：200 成功、202 异步执行已接受（不是终态）、400 验证失败（InvalidArgument）、401 认证失败（Unauthenticated）、403 权限不足（PermissionDenied）、404 不存在（NotFound）、409 冲突（AlreadyExists，如目标机互斥锁占用）、412 前置条件不满足（FailedPrecondition）、429 限流（ResourceExhausted）、501 未实现（Unimplemented）、503 连接失败 / 服务不可用（Unavailable）、504 超时（DeadlineExceeded）、500 一般错误（其余）。

### 13.2 端点清单

表：REST API 端点对照表（RESTful 路径 / gRPC 兼容路径）

> `POST /changes` 的 `workflowFile` 是显式 workflow source（路径或内联 YAML），优先于 `templateName`。当 `workflowFile` 为空且服务端配置了模板服务时，`templateName + params` 会经与 `/templates/instantiate` 相同的解析路径渲染并写入 run，后续 `/changes/:id/plan` 可直接使用该 source；模板不存在或必填参数缺失在创建时即报错，不再留下无法 plan 的草稿。未配置模板服务的精简嵌入式服务保留 metadata-only draft 行为。

| 方法 | RESTful 路径 | gRPC 兼容路径 | 语义 | 对应 CLI |
| --- | --- | --- | --- | --- |
| POST | `/changes` | `/api/v1/ChangeService/CreateChange` | 创建变更 | `levee new` |
| GET | `/changes` | `/api/v1/ChangeService/ListChanges` | 列出变更 | `levee list` |
| GET | `/changes/:id` | `/api/v1/ChangeService/GetChange` | 查看变更详情 | `levee show` |
| POST | `/changes/:id/plan` | `/api/v1/ChangeService/PlanChange` | 生成执行计划 | —（apply 内部调用） |
| POST | `/changes/:id/apply` | `/api/v1/ChangeService/ApplyChange` | 同步执行变更并等待终态 | `levee apply` |
| POST | `/changes/:id/start` | `/api/v1/ChangeService/StartChange` | 持久化幂等异步执行；202 接受、200 重放 | `levee --remote start` |
| POST | `/changes/:id/approve` | `/api/v1/ChangeService/ApproveChange` | 通过审批 | `levee approve` |
| POST | `/changes/:id/reject` | `/api/v1/ChangeService/RejectChange` | 驳回审批 | `levee reject` |
| POST | `/changes/:id/pause` | `/api/v1/ChangeService/PauseChange` | 暂停 | `levee pause` |
| POST | `/changes/:id/resume` | `/api/v1/ChangeService/ResumeChange` | 恢复 | `levee resume` |
| POST | `/changes/:id/cancel` | `/api/v1/ChangeService/CancelChange` | 取消 | `levee cancel` |
| POST | `/changes/:id/retry` | `/api/v1/ChangeService/RetryChange` | 重试 | `levee retry` |
| POST | `/changes/:id/rollback` | `/api/v1/ChangeService/RollbackChange` | 回滚 | `levee rollback` |
| POST | `/changes/:id/archive` | `/api/v1/ChangeService/ArchiveChange` | 归档 | `levee archive` |
| GET | `/changes/:id/logs` | `/api/v1/ChangeService/GetLogs` | 查看日志 | `levee logs` |
| GET | `/changes/:id/trace` | `/api/v1/ChangeService/GetTrace` | 查看 trace | `levee trace` |
| GET | `/changes/:id/approvals` | `/api/v1/ChangeService/GetApprovals` | 查看审批链 | — |
| GET | `/changes/:id/ticket` | `/api/v1/ChangeService/GetDBChangeTicket` | 数据库变更发布单（SQL／审核／回滚／窗口／审批／执行／审计七段，只读）；加 `?format=markdown` 返回可归档文档、`?format=html`（可加 `&print=1`）返回同源的可打印单页 | `levee dbchange show` |
| GET | `/changes/:id/events` | —（SSE；与 `WatchChange` 同源同序） | 实时事件流（`text/event-stream`，终态即收流，见 13.2b） | — |
| POST | `/ai-change/proposals` | —（REST-only，ai-change/v1） | 接收 OpsMesh 高危 `ChangeProposal`：仅 `service:opsmesh` 凭据；持久幂等快照后创建真实 draft Change/计划，不批准不执行 | — |
| GET | `/ai-change/proposals/:proposal_id` | —（REST-only，ai-change/v1） | 读取已接收提案的当前 `ProposalAcceptance`（`?revision=` 选择修订，同一服务身份与租户，不提供跨租户枚举） | — |
| GET | `/knowledge/candidates` | —（REST-only） | 列出学习候选（`?status=pending/published/rejected/rolled_back&limit=`）；读需 `view`，未发布候选不参与推荐 | `levee knowledge list` |
| GET | `/knowledge/candidates/:id` | —（REST-only） | 候选详情：适用条件、证据、当前版本与完整人工决策历史 | `levee knowledge show` |
| POST | `/knowledge/candidates/:id/publish` | —（REST-only） | 人工发布候选进入正式知识库；需 `knowledge:curate` 与人类身份，body `{"reason":"...","expected_version":N}`，版本不匹配 409，落盘成功才返回成功 | `levee knowledge publish --expected-version N` |
| POST | `/knowledge/candidates/:id/reject` | —（REST-only） | 人工拒绝候选；保留证据但不进入正式知识库；同样要求 `expected_version` 防止过期决策 | `levee knowledge reject --expected-version N` |
| POST | `/knowledge/candidates/:id/rollback` | —（REST-only） | 回退已发布候选，立即从推荐目录移除；要求 `expected_version`，写盘失败时补偿内存/KB，不允许重启后复活 | `levee knowledge rollback --expected-version N` |
| GET | `/knowledge/negative-samples` | —（REST-only） | 失败/回滚负样本（`?limit=`），不因未形成正样本而丢弃 | `levee knowledge negative` |
| GET | `/alerts/stream` | —（SSE；与 `SubscribeAlerts` 同源） | 告警实时流（环快照先回放再转实时，见 13.2b） | — |
| POST | `/changes/deeplink/approve` | — | 一键审批（移动端，一次性 token 认证，见 13.3） | — |
| POST | `/changes/deeplink/reject` | — | 一键驳回（移动端，一次性 token 认证，见 13.3） | — |
| POST | `/gates/verify` | — | 按需单步验证（cmd/probe/slo，见 13.4） | — |
| POST | `/chatops/callback/<bot>` | — | ChatOps 入向回调（平台 MAC 验签，见 13.8） | — |
| POST | `/templates` | `/api/v1/TemplateService/CreateTemplate` | 创建模板 | `levee template create` |
| GET | `/templates` | `/api/v1/TemplateService/ListTemplates` | 列出模板 | `levee template list` |
| GET | `/templates/:name` | `/api/v1/TemplateService/GetTemplate` | 查看模板 | `levee template show` |
| DELETE | `/templates/:name` | `/api/v1/TemplateService/DeleteTemplate` | 删除模板 | — |
| POST | `/templates/instantiate` | `/api/v1/TemplateService/InstantiateTemplate` | 实例化模板 | — |
| POST | `/targets` | `/api/v1/TargetService/AddTarget` | 添加目标机 | `levee target add` |
| GET | `/targets` | `/api/v1/TargetService/ListTargets` | 列出目标机 | `levee target list` |
| GET | `/targets/:id` | `/api/v1/TargetService/GetTarget` | 查看目标机 | — |
| DELETE | `/targets/:id` | `/api/v1/TargetService/RemoveTarget` | 移除目标机 | `levee target remove` |
| POST | `/targets/:id/check` | `/api/v1/TargetService/CheckTarget` | 连通性检查 | `levee target check` |
| GET | `/targets/:id/history` | —（`TargetHistory`，按主机名键） | 目标机变更历史 | — |
| POST | `/targets/:id/status` | —（`SetTargetStatus`） | 冻结 / 解冻目标机 | — |
| POST | `/targets/import` | —（`ImportTargets`） | 从 YAML 批量导入目标机 | — |
| GET | `/groups` | —（`ListGroups`） | 列主机分组 | — |
| POST | `/groups` | —（`CreateGroup`） | 创建分组 | — |
| DELETE | `/groups/:id` | —（`DeleteGroup`） | 删除分组 | — |
| GET | `/agents` | —（`ListAgents`；`?capability=` / `?status=` 服务端筛） | 列已注册 agent | `levee agent list` |
| GET | `/agents/:id` | —（`GetAgent`） | 单个 agent | `levee agent show` |
| DELETE | `/agents/:id` | —（`RemoveAgent`） | 移除 agent（拒绝是**回复字段**而非状态码：200 + `removed:false` + 理由，`--force` 只在 CLI） | `levee agent remove` |
| GET | `/audit/log` | `/api/v1/AuditService/GetAuditLog` | 列出审计记录 | `levee audit list` |
| GET | `/audit/traces` | `/api/v1/AuditService/ListAuditTraces` | 审计 trace | — |
| GET | `/audit/verify` | `/api/v1/AuditService/VerifyHashChain` | 哈希链校验（按 run 的 trace 链 + 全局 audit 链） | `levee audit verify` |
| GET | `/audit/chain-mode` | —（REST-only，不进 proto） | 审计链的摘要口径：`mode`（`keyed`/`unkeyed`）、`algorithm`（`HMAC-SHA256`/`SHA-256`）、`keyed`（是否配了口令） | — |
| GET | `/system/version` | `/api/v1/SystemService/GetVersion` | 系统版本 | — |
| GET | `/system/status` | `/api/v1/SystemService/GetStatus` | 系统状态 | `levee system status` |
| GET | `/system/config` | `/api/v1/SystemService/GetConfig` | 系统配置 | `levee system config get` |
| GET | `/system/batch-status` | —（直读 store，不经 service） | 按 run 的批次进度（按该 run 自己的环境判 `view`，见 13.5 门禁口径） | — |
| GET | `/system/change-trend` | —（REST-only，不进 proto） | 变更趋势（按日分桶，需 `tz_offset`；可选 `env`，受 `view` 准入；响应 `environment` 回传实际生效环境） | — |
| GET | `/system/takeover-events` | —（REST-only） | 集群接管事件时间线 | — |
| POST | `/system/doctor` | `/api/v1/SystemService/RunDoctor` | 系统诊断 | `levee system doctor` |
| GET | `/system/cluster-status` | —（直读 store，不经 service） | 集群注册表：`nodes` / `summary` / `backend`；`?capability=<name>` 按节点声明的能力筛 `nodes`（见下方说明） | `levee cluster status` |
| GET | `/system/auth-info` | — | 公开认证描述符（SSO 探测，见 13.3，免 Bearer） | — |
| POST | `/auth/github` | — | GitHub OAuth code 交换（服务端，见 13.3，免 Bearer） | — |

> 说明：本节**仅列核心变更生命周期与服务端点**；凭据（secret）、用户/团队/权限、通知渠道等管理面资源未全部投影为 REST 端点，管理操作走对应 CLI 章节（第 7–9 章）。
>
> **`dry_run` 的口径（请求体字段 `dryRun`）。** proto 里有 5 个 `dry_run` 字段，**兑现情况不一样**，调用方必须知道哪个是哪个，否则会以为自己在预览：
> - **`POST /changes/:id/plan`**（`PlanChange`）：兑现。`dryRun:true` 只产出计划、不持久化，apply 在此之前会拒绝执行（CLI 对应 `levee plan --dry-run`）。
> - **`POST /templates/instantiate`**（`InstantiateTemplate`）：兑现。`dryRun:true` 只创建 `planned` 状态的变更，不进入审批流。
> - **`POST /changes/:id/rollback`**（`RollbackChange`）：兑现（2026-11-06 起）。`dryRun:true` 是**只读预览**：不改 run 状态、不写审计链、不发事件、不铸 rollback run id，也不派发任何补偿、不恢复任何快照；响应回报 `rolledBackHosts`（**会**补偿的主机）、`skippedHosts`（前向没跑或已被补偿、**不需要**的主机）与一条 message（message 另会点名**缺口**主机：前向跑了却无可用补偿动作，需要人工）。预览与真正的提交走**同一段实现**，所以两者可以逐字段对照。
> - **`POST /changes/:id/apply`**（`ApplyChange`）：**不兑现，故明确拒绝**（`FailedPrecondition`，message 点名「要预览请用 `PlanChange`」）。proto 说这一档是「只打印计划并退出」，而打印计划是 `PlanChange` 的职责；这里若照旧执行，操作员说「预览」就会真的 apply 一条生产变更。
> - **`POST /changes`**（`CreateChange`）：`dryRun` **空转但契约成立**——create 只建 draft 等审批，本来就不应用，所以「只计划并返回、不应用」这条语义无论如何都成立。
>
> **执行调用的等待与断链口径**：Web 客户端的 `apply` / `retry` / `rollback` 不继承普通查询的 30 秒 axios 超时，因为服务端会同步等待引擎终态；普通读取仍为 30 秒。真正的执行提交若连接中断，客户端只能判断「执行结果未知」，会先提示刷新变更状态，不能把断链当作执行失败并引导操作员直接重复提交。`rollback(dryRun:true)` 是只读预览，只共享长等待，断链仍按普通网络异常处理。服务端状态 CAS 与重试预算仍各自生效。
>
> **`plan` / `apply` 的拒绝分类（2026-11-17 起）**：这两条动作的失败分两类，HTTP 状态码不同，调用方按状态码分支即可，不必解析文案：
> - **400（`InvalidArgument`）＝请求本身不成立**：`target_hosts` 为空（没给目标机）、目标机名不在 inventory 里。
> - **412（`FailedPrecondition`）＝请求成立、当前状态不允许**：目标机已 retired、冻结窗口、SQL 审核拒绝、声明的门禁不可执行、已持久化的计划产物缺失或与 `plan_hash` 漂移（需重新 plan）。
> - 此前这些拒绝一律落 **500（`Internal`）**，操作员看到的是「服务端故障」，而实际只要改一行请求或换一个目标机即可；CLI 侧 `levee apply` 对 `FailedPrecondition` 记退出码 **4**（拒绝）而非 1（故障），这条口径此前只对审批类拒绝生效，现在对计划产物类拒绝同样生效。
>
> **`GET /changes/:id?includePlan=true` 返回该 run 最新的执行计划。** `GetChangeRequest.include_plan`
> 于 2026-10-14 落地兑现（台账 #18）：网关把 `?includePlan=true` 转成该字段（`internal/grpc/rest.go`），
> 服务层 `ChangeService.GetChange` 从 `run.plan_json`（Planning 时持久化的 `plan.Plan` 规范 JSON）
> 反序列化并经 `PlanToPB` 填进 `Change.plan`（`message Change` 第 13 号字段）。
>
> 语义口径：
> - **默认不回显**（`includePlan` 未传或 `false` ⇒ `plan` 字段缺席，protojson 省未设置的 message
>   字段 ⇒ 既有调用方 payload 与 wire 契约快照逐字节不变，无需 `UPDATE_WIRE_CONTRACT`）。
> - **无 plan 或 artifact 不可解析 ⇒ `plan` 缺席而非报错**：变更本体仍可读，"还没有计划"是 draft
>   的正常状态；伪造一个空计划等于替 store 编它没说过的形状。
> - **ListChanges 永远不带 `plan`**：这是单条查询的选项，加宽列表响应的成本应由调用方显式承担。
>
> 现状由 `internal/grpc/rest_getchange_include_plan_test.go` 与服务层 `change_service_getchange_plan_test.go`
> 共同钉住（后者含四条子测试与三条变异；REST 级断言 `?includePlan=true` 与不带时的响应**必须不同**，
> 且带参响应含 `plan`、不带参响应不含 `plan`）。计划的另一条等价入口：CLI `levee show <run-id>`
> 直连 store（`cmd/levee/cmd_show.go` 读 `GetRun` / `ListBatches` / `ListSteps`），批次进度另有
> `GET /system/batch-status?run_id=`。控制台详情页已接上这一参数（`?includePlan=true` + 「执行计划」
> 面板），且刻意只用这条只读入口——`POST /changes/:id/plan` 是**生成**计划，读页面不该造产物。
>
> `message Plan` 声明六个字段，网关目前只填四个：`changeId` / `targetHosts` / `batches` /
> `impactSummary`；`message Batch` 声明四个，只填三个（`index` / `hosts` / `maxConcurrency`）。
> `estimated_duration`、`potential_conflicts` 与 `wait_after` **没有任何写入方**
> （全仓 grep 连测试都为零），protojson 因此把它们从每个响应里省掉——响应中不会出现、客户端也读不到。
> 这一事实由 `internal/grpc/wire_snapshot_test.go` 的 `change-with-plan` 快照记录（含 `plan` 与
> `plan.batches` 两层键集），并由 `web/src/api/wireContract.spec.ts` 反向核对 TS 类型：类型的三个同名
> 字段已因此删除，若网关将来开始填它们，快照会先长出键、守卫会要求前端重新声明，不会再出现"类型承诺
> 一个永远 undefined 的值"。

> **`GET /system/cluster-status?capability=<name>` 只筛 `nodes`，不筛 `summary`。** 节点声明自己会执行哪些模块（`levee serve --cluster --node-capabilities shell,pkg` 写入 `cluster_nodes.capabilities`），这个参数回答"哪些节点声明了它"。匹配规则的唯一 owner 是 `internal/capability`（注册表写入侧与网关筛选侧共用），所以前端/客户端不要再各自解析那一列。分配统计（`summary`）**故意保持全部署口径**：`internal/dispatch` 按负载挑最闲的活跃 worker，从不按能力挑——把两者一起筛窄会让响应读起来像调度器认这些声明，而它没有。空列表在此有两种含义，控制台分别说明：未启用协调（单机形态）、与启用协调但没有节点声明该能力（声明缺口，不是注册表为空）。参数缺省时筛选分支原样返回输入（连 `nil` 性都保留），默认响应的形状由 `internal/grpc/wire_snapshot_test.go` 的 cluster-status 快照钉住——加这个参数没有动它。

> **`Change.priority` 是优先级，不是审批档位。** 取值限于 `low` / `normal` / `high` / `urgent`
> （词表由 `internal/state` 的 `Priority*` 常量声明，前端 `Priority` 联合由
> `internal/state/priority_web_vocabulary_test.go` 钉住与之逐字相等）。`POST /changes` 与
> `InstantiateTemplate` 现在会在入口拒绝集合外的值（`InvalidArgument`，错误文本里列出允许值，
> 与谓词同源），空值按 `normal` 落库。
>
> 这一列在 schema v9 之前与 `approval_level` 共用一个字段，因此**历史行有一个已知的读法边界**：
> 升级时只把不可能是档位的拼写（`low` / `normal` / `urgent`）迁到 `priority`，
> 而 `high` 同时是优先级和档位的合法值，无法判定来源，故留在 `approval_level` 里、`priority`
> 读作空。宁可显示"未知优先级"，也不替引擎宣布它没有宣布过的东西。档位（`standard` /
> `high` / `emergency`）仍只出现在 `approval_level` 与审批链相关响应里。

### 13.2a StartChange：异步接受与幂等重连

`POST /changes/:id/start` 与 `ApplyChange` 共用审批、计划哈希、风险、权限与 running CAS 治理，但接受后不等待引擎终态：

```json
{
  "autoApprove": true,
  "maxConcurrency": 2,
  "idempotencyKey": "deploy-2026-11-27-request-1"
}
```

- `idempotencyKey` 必填、去首尾空白后最长 128 字节，作用域为单个 change。新请求返回 **202**，`status=running`；`executionId` 就是 change id，不是另一个执行对象。
- 相同 change、相同键、相同 `autoApprove/maxConcurrency/dryRun` 参数的重试返回 **200 + `duplicate=true`**，不会再次调用引擎；响应中的 `status` 是重连时读到的当前状态，可能已是终态。相同键配不同执行参数返回 **409 AlreadyExists**。`dryRun=true` 与 Apply 一样被拒绝，应使用 PlanChange 预览。
- 接受响应不是成功 verdict。客户端使用 `GetChange` 或 `WatchChange` 重连；客户端断线不会取消 server 已接受的执行。
- SQLite/PostgreSQL 在**同一事务**内写幂等键并完成 running CAS：同键并发只有一个接受者，不同键竞争失败会回滚新键。schema v11 升级到 v12 自动建表；不支持该持久化能力的精简 store 会 fail-closed，不伪装成可重启幂等。
- **边界**：重启后识别重放不等于崩溃引擎自动续跑。进程崩溃后的接管仍服从既有 cluster/takeover 机制；生产多机 HA 证明不在本 API 切片内。同步 `ApplyChange` 的外部行为不变。

远程 CLI 对应 `levee --remote start <run-id> --idempotency-key <key>`。本地 CLI 进程会在返回时关闭 store 并退出，因此只提供同步 `apply --engine-enabled`，不把进程内 goroutine 冒充可独立存活的异步任务。

Web 变更详情页对 **approved 且已有存量计划** 的 run 提供同一入口，固定 `autoApprove=false`。浏览器把操作键保存在 `levee.start.v1.<change-id>`：同一 approved `updatedAt` 的断线/重载复用，running 保留，终态或离开可启动状态清理；approved 时间或计划内容变化（包括同一 Unix 秒内的重计划）必须换键。存储或 Web Crypto 不可用时在发送前拒绝，不退化成刷新后无法去重的请求。代理把上游断连转成 502/504 时同样属于「结果未知」，客户端先重连读取状态，不把它当成确定的执行失败。

### 13.2b SSE 实时事件流（`/changes/:id/events` 与 `/alerts/stream`）

控制台的实时面板不轮询，走两条 `text/event-stream` 路由（浏览器唯一的原生推流传输）：

- `GET /changes/:id/events`——一个变更的事件流，与 gRPC 的 `WatchChange` **同源同序**（同一个
  `publishEvent` 扇出），并且在同一个位置收流：收到终态状态即结束（`runstatus.IsTerminal`）。
  两条传输因此不可能对「变更结束了没有」给出不同答案。控制台用 `fetch` + `ReadableStream` 订阅它
  （此前用 `EventSource`，见下方「鉴权与帧形」），此前的 2 秒轮询已删除。
- `GET /alerts/stream`——告警流，对应 `SubscribeAlerts`（该 gRPC 流在网关的 protojson 表里答
  501）。与变更流的差别：先**回放环（ring）快照**再转实时尾随——环是「已经响过什么」的唯一
  记录，不回放会让订阅者错过操作员正看着的一切；重复（回放与实时之间到达的告警）可接受，
  客户端按 `alert.id` 去重。

两条路由的公共契约：

- **鉴权只判一次**（流是长生命期，逐事件重判既费又可能中途翻转）：变更流按该变更的读门禁；
  告警流按每条告警**自己登记的环境**（与 `GetAlertStatus` / `SubscribeAlerts` 同一谓词）。
  未知变更先答 404（不是权限问题），未授权主体答 401（HTTP `Unauthenticated` → 401；文档此前写成 403 是错位）。
- **凭据走 `Authorization` 头**（不是 query、不是 cookie）：两条路由都在网关的 `authMiddleware`
  之后，缺失或无效的 Bearer 一律 401。**这一点决定了浏览器端的传输**：`EventSource` 不能带请求头，
  所以控制台改用 `fetch` + `ReadableStream`（`web/src/composables/useSSEStream.ts`），复用控制台
  本来就持有的那枚令牌；401 由统一的 401 策略接手（清令牌 + 跳 `/login`），流就此终止而不是拿
  已被拒绝的凭据反复重连。**不要**把令牌放进 query string（会进浏览器历史与代理访问日志），
  也**不要**改成 cookie（服务端没有 cookie 会话层，凭空引入会附带一整套 CSRF 义务）。
- **帧形（`text/event-stream`）**：
  - 变更流写**具名帧**：`event: status_changed\ndata: {…}\n\n`。**具名事件不会触发默认的
    `message` 类型**，只挂 `onmessage` / 只认默认类型的客户端会**一条都收不到**（这正是此前
    监控页在真实服务端下不刷新的原因，而 mock 网关当时发的是无名帧，所以 CI 一路绿灯）。
  - 告警流写**无名帧**：`data: {…}\n\n`（默认 `message` 类型）。
  - 保活是**注释帧**（`: ping`），不携带数据，不是事件。
  - 若干 `data:` 行以 `\n` 连接；CRLF 与任意分块边界都按 WHATWG `event-stream` 处理。
- **保活**：空闲流按 `SSEKeepAliveInterval`（15s）发一条注释帧（`: ping` / `: keep-alive`），
  否则中间设备会把静默当死连接。
- **不缓冲**：响应带 `X-Accel-Buffering: no`，否则一帧可能停在反向代理里，端点就失去了意义。

守卫：`internal/grpc/sse_test.go`（帧形状、终态收流、客户端断开即停、读门禁）、
`sse_alerts_test.go`（环回放、实时尾随、`dispatchAlerts` 路由分发）。前端由
`web/src/composables/sseParser.spec.ts`（纯帧解析器：具名帧/注释/CRLF/跨块）、
`web/src/composables/useSSEStream.spec.ts`（Bearer 头、具名帧分派、401 终止、指数退避）与
`web/src/views/MonitorStream.spec.ts`（结构钉：禁 `EventSource`、禁轮询、卸载即关、换变更即重开）守住；
mock 网关现在也发具名帧（`web/scripts/mock-gateway.mjs`），免得 mock 继续替客户端的假设作证。

### 13.2c 审计链校验口径（单一事实源 + keyed 位）

链校验此前有**两个口径**，且控制台用的是弱的那个：

- `GET /audit/verify` 走 `audit.ChainVerifier.Verify`——**全量重算**每条记录的摘要再比对；
- `GET /changes/:id/trace?verify=true`（控制台的「生命周期与证据链」）此前只比 `PrevHash`/`CurrHash`
  的**连续性**——**不重算摘要**。

后果：一条**内容被改写、但哈希没跟着重算**的链，在控制台上读作「哈希链完整」，在 `/audit/verify`
上读作「已篡改」。同一条链，两个答案，而乐观的那个正好在操作员眼前。

现在**只有一个校验器**：`audit.VerifyTraces(runID, traces)`（`internal/audit/verify.go`）是
`ChainVerifier.Verify` 的共同实现，trace 端点改走它。校验器是**只读**的（它不能修链——断了就是
证据），因此两个端点对同一条链必然给出同一个答案。

> 顺带钉住一个容易混淆的词：全仓一律说 **tamper-evident**（可证明篡改），**不说 tamper-proof**
> （防篡改）。链是 tamper-evident 的：它能**证明**内容被改过，但持钥匙的人**能重算**整条链。

#### 1. keyed / unkeyed：链的口令位

`GET /audit/chain-mode` 报当前部署的摘要口径（REST-only，不进 proto——`levee.proto` 在本仓库
由 CI 钉住 protoc 版本重生成，改 proto 得不偿失）：

```jsonc
// 默认 sha256 模式（保持原字段不变，前端旧消费方不受影响）：
{ "mode": "keyed", "algorithm": "HMAC-SHA256", "keyed": true, "digest_mode": "sha256", "digest_algorithm": "HMAC-SHA256", "key_epoch": "a1b2c3d4" }
// 未配口令时：{ "mode": "unkeyed", "algorithm": "SHA-256", "keyed": false, "digest_mode": "sha256", "digest_algorithm": "SHA-256", "key_epoch": "" }
// audit.digest_mode: sm3（SM3 摘要模式，GM/T 0004-2012）：
{ "mode": "unkeyed", "algorithm": "SHA-256", "keyed": false, "digest_mode": "sm3", "digest_algorithm": "SM3", "key_epoch": "" }
// sm3 + 口令：{ "mode": "keyed", "algorithm": "HMAC-SHA256", "keyed": true, "digest_mode": "sm3", "digest_algorithm": "HMAC-SM3", "key_epoch": "a1b2c3d4" }
```

`digest_mode` / `digest_algorithm` 是 2026-11-23 新增字段：`digest_mode` 是**部署级当前配置**
（`audit.digest_mode: sha256|sm3`，默认 sha256），`digest_algorithm` 是对应的实际摘要算法。
`key_epoch` 是当前 HMAC key 的 8-hex 指纹（新写入的 keyed 摘要会带它；unkeyed 为空）——链的某行若带不同 epoch，说明它建于不同的 key（换 key），验链器报 `key_epoch_mismatch` 而非篡改（D-8）。
`mode`/`algorithm`/`keyed` 三个老字段语义不变（仍指 HMAC 口令口径），故旧前端只读这三字段也不受影响。

| 模式 | 触发条件 | 保证了什么 | 没保证什么 |
| --- | --- | --- | --- |
| `keyed` | 配了 `LEVEE_AUDIT_HMAC_KEY`（≥16 字节） | 摘要用 **HMAC-SHA256** 算：能写库但**读不到口令**的人改写内容后**无法重算**链 | 持口令的人能重算整条链 |
| `unkeyed` | 未配口令 | 裸 **SHA-256**：能发现意外损坏、连续性断裂、以及「改了内容却没重算哈希」的改动 | **任何能写库的人都能重算整条链** |

这条区分是**保证强度的区别**，不是措辞：控制台那个「哈希链完整」标签，在没有口令的部署上不能
读成 keyed 的那种保证。所以控制台会按 `/audit/chain-mode` 的回答，把标签与算法一起显示出来。

> **切换口径的代价**：`mode` 报的是**部署级的当前状态**，不是每条记录的属性——链记录里没有摘要
> 模式标记。所以给**存量**部署第一次加口令（与更换密钥同机理）会让**历史链算不出原摘要**，
> 验链器还会把它读成「被篡改」；仓内也**没有**受支持的就地换 key 命令。操作口径见
> [`deployment.md`](deployment.md) §5.6 与 §15。

口径是**部署级**的（不按环境分），所以它按其他部署级读（cluster status）那样判权限：在
`permission.default_env` 下以 `view` 准入。

#### 2. 校验消息的前缀契约

`GET /changes/:id/trace?verify=true` 的 `verificationMessage` 前四个字符串是**契约**，控制台按前缀
映射状态（`web/src/views/ChangeDetailView.vue`），不要当散文改写：

| 前缀 | 含义 | `hashChainValid` |
| --- | --- | --- |
| `hash chain valid: …` | 每条记录都验过了 | `true` |
| `hash chain not sealed yet: …` | run **还没落定**，尾巴几行还没有哈希（**不是篡改**） | `false`（见下） |
| `hash chain broken: …` | 有记录没通过校验 | `false` |
| `no traces to verify` | 没有可校验的记录 | `true` |

**未封口仍判 `valid=false`（fail closed）**：一条被清空的哈希绝不能读作「没事」。但它用
`not sealed yet` 这个前缀与篡改分开——生产链在 run 终态时才封口，运行中的变更本来就有未封口的
尾巴，让操作员去追一个不存在的攻击者是误报。

#### 3. 两层链

别把两种链混成一条：**trace 链**（每个 run 的 `trace` 记录，按 run 分链）与**全局 audit 链**
（所有 `audit` 记录，单链）。`/audit/verify` 同时报两层：proto 字段 `runs`/`valid` 是 trace 链，
响应里额外拼进去的 `auditChain` 成员是全局 audit 链。`/changes/:id/trace?verify=true` 只管
**这个 run 的 trace 链**。

守卫：`internal/grpc/rest_auditchain_test.go`（audit 链成员）、`internal/grpc/change_service_test.go`
（trace 链：真链 → valid；改内容 → broken；未封口 → not sealed yet）、`internal/grpc/rest_chain_mode_test.go`
（`/audit/chain-mode` 的两种模式）、`internal/audit/verify_test.go`（校验器本身）。

### 13.3 认证

Token-based 认证，三种模式：

- CLI / API 客户端：Bearer token，通过 `--token` 或配置文件 `auth.token` 传入，请求头 `Authorization: Bearer <token>`。多令牌部署可用可重复的 `--auth-token name=secret`，命名令牌认证后其主体覆盖客户端自报的 `X-Acting-As`。
- 门户（Web UI）：同源嵌入在二进制中，无需额外认证；外部调用需携带 Bearer token。
- 移动端一键审批（deeplink）：`/changes/deeplink/approve` 与 `/changes/deeplink/reject` 不要求 Bearer 头，改以请求体中的一次性 token 作为认证凭据（`{"token": "<one-time-token>"}`）。token 由审批通知下发时生成：32 字节随机数、默认 30 分钟 TTL、单次消费、绑定 (run-id, 用户, 动作)；消费或过期后即失效。无效 / 过期 token 返回 401。该豁免仅覆盖这两个端点，其余端点仍强制 Bearer。
  - **已决定的重复点击返回 409 并带证据**：token 单次消费意味着第二次点击同一个链接必然失败，而操作员真正想问的是「我第一次点成了吗」。当这个被消费的 token 仍绑定到一个审批记录已终结（approved / rejected）的变更时，端点返回 `409` 与结构化证据（`{"error", "decided": true, "decision", "run_id", "decided_by", "decided_at"}`，`decided_at` 为 Unix 秒），移动端据此渲染「该变更已由 X 批准，无需重复操作」而不是重试提示。**从未签发过的 token 仍只得到扁平 401、不带任何字段**：证据链要求持握服务端真实签发过的 token，否则该路径会变成枚举 run 状态的探针。已消费绑定默认保留 24 小时（按失效时刻起算），过期后同样回落为扁平 401。

### 13.4 单步验证门（POST /gates/verify）

按需执行一条验证检查——操作员预检、流水线 pre-check、ChatOps 即席健康检查，无需为一次检查规划整个变更。检查语义与引擎计划内门禁**同源**（同一 `verify` 构造器，零漂移）：

```jsonc
// 请求体
{
  "type": "cmd",              // cmd | probe | slo（human 归审批链，显式拒绝）
  "name": "nginx-alive",     // 可选标签，默认 "ad-hoc"
  "target": "web-1",         // cmd 必填（经引擎通道拨号远程执行）；probe/slo 忽略
  "run_id": "run-abc",       // 可选：审计关联
  "params": {
    // cmd:   {"cmd": "systemctl is-active nginx", "expect_exit": 0,
    //         "expect_stdout": "active", "timeout_seconds": 5}
    // probe: {"kind": "http", "url": "http://web-1:8080/health", ...}（自描述）
    // slo:   {"query": "rate(errors[5m])", "threshold": 0.01,
    //         "comparison": "lte", "timeout_seconds": 5}
    "cmd": "systemctl is-active nginx", "expect_exit": 0
  }
}
// 200 响应：{ "gate": "...", "passed": true/false, "message": "...",
//            "details": {...}, "latency_ms": 42, "ran_at": "..." }
// 400：描述了系统无法诚实执行的检查（未知 type / 缺参 / cmd 无 target /
//      slo 无 Prometheus URL）；服务未配置（无引擎）时 404。
```

要点：cmd 检查对 inventory 中未知 / retired 目标前置拒绝；每次执行落审计（`gate_verify`）；`--engine-enabled` 才挂载本端点。

静态令牌之外还支持第四种凭据 —— **SSO（可选，`auth.oidc` 或 `auth.github` 开启）**：

- 解析顺序：请求携带的 Bearer 令牌先与静态令牌集（constant-time 比较）比对，未命中再依次尝试 LEVEE 会话令牌（SSO 登录产物，本地 HMAC 校验）与三段式 JWT 形态的 OIDC 验证。开启任一 SSO 不影响既有静态令牌。

**OIDC 模式**：

- 配置 `auth.oidc`（`issuer_url`、`client_id`、`audience`、`username_claim`、`role_claim`、`role_map`，见 config.example.yaml）。`serve` 启动时即拉取 `<issuer_url>/.well-known/openid-configuration`，失败直接拒绝启动（fail-fast）；实现与 IdP 无关（Keycloak / Zitadel / Entra ID / Okta 等标准 OIDC 提供方均可）。
- 身份注入：验证通过后，`username_claim`（默认 `preferred_username`，回退 `email`、`sub`）作为审计主体注入上下文，行为与命名令牌一致 —— 覆盖客户端自报的 `X-Acting-As`；`role_claim` 声明中的角色经 `role_map` 映射后注入 `RolesFromContext`（v1 仅用于审计与未来权限接线，尚无授权决策消费角色）。
- 前端流程：authorization code + PKCE（公共客户端，无 client secret），`/login/callback` 在浏览器直接与 IdP token 端点交换令牌（要求 IdP 允许本站点的 CORS），存入 access_token（JWT 形态）或 id_token。

**GitHub 模式**（`auth.github`）：

- GitHub 不是 OIDC 提供方（access token 不透明、token 端点无浏览器 CORS），因此 code 交换在**服务端**完成：浏览器携带 `{"code","state"}` POST 到 `/auth/github`（免 Bearer——调用者此时尚无凭据；state 由网关校验防 CSRF），网关以 client_secret 与 GitHub 换取 token、调 `/user` 与 `/user/teams` 完成身份与成员校验后**丢弃 GitHub token**，签发 LEVEE 本地会话令牌（HS256 HMAC，12h TTL）返回 `{token, subject, roles}`。此后浏览器请求走本地会话令牌，**不访问 api.github.com**（无逐请求限流/可用性耦合）。client_secret 全程不出进程。
- 访问控制：`org` 限制仅该组织成员可登录（内部部署必须设置；留空 = 任何 GitHub 用户完成授权即可登录）；`team_role_map` 以 `"org/team-slug"` 键把 GitHub 团队映射为 LEVEE 角色（未列出的团队不产生角色）。审计主体 = GitHub 用户名（login），与命名令牌同权注入。
- 会话密钥：`session_secret` 为空时使用进程内随机密钥——重启后所有 SSO 会话失效、多节点不共享；多节点 / 负载均衡部署必须配置 ≥32 字符的共享密钥。
- 前端流程：与 OIDC 共用 `/login/callback`；回调视图按 `/system/auth-info` 宣告的提供方选择补全方式（GitHub → POST 网关，OIDC → 浏览器直连 IdP）。

两种模式的公开描述符统一为 `GET /system/auth-info`（免 Bearer）：返回 `oidcEnabled`、（开启时）`issuerUrl`/`clientId`/`authorizeUrl`/`tokenUrl`，以及 `githubEnabled`、（开启时）`githubClientId`/`githubOrg`；全部为公开值（client_id 本就是公开标识、端点为提供方自有公开地址），无任何秘密。

> **安全提示**：默认情况下（不传 `--token` 且未启用 OIDC）鉴权处于关闭状态，所有 API 请求无需认证即可访问。生产环境必须通过 `--token <secret>` 设置 Bearer token 或启用 `auth.oidc`。gRPC 和 REST 网关共享同一凭据校验逻辑；`--insecure` 可显式接受无鉴权风险（本地开发）。

### 13.5 分页与过滤

网关解析哪些 query 参数**因端点而异**，且**不校验未知参数**：传了不存在的参数会被静默忽略。`rest.go` 对此有明确注释——历史上曾「假装支持」若干参数，导致客户端以为它们生效，故一律不解析。下面的表与 `internal/grpc/rest.go` 逐 handler 对应：

| 端点（handler） | 实际解析的 query 参数 |
| --- | --- |
| `GET /changes`（`handleChangeList`） | `status`（逗号分隔，**精确匹配** `run.status`）、`labelContains`、`pageSize`、`pageToken` |
| 变更日志（`handleChangeLogs`） | `runId`、`levels`、`limit`、`since`、`until` |
| 变更 trace（`handleChangeTrace`） | `runId`、`verify` |
| `GET /audit/log`（`handleAuditLog`） | `changeId`、`runId`、`action`、`actor`、`since`、`until`、`pageSize`、`pageToken` |
| `GET /audit/traces`（`handleAuditTraces`） | `changeId`、`runIds`、`since`、`until`、`pageSize`、`pageToken` |
| `GET /audit/verify`（`handleAuditVerify`） | `changeId`、`runId`（二者只影响返回的 `runs` 段；`auditChain` 段始终校验全局 audit 链） |
| `GET /targets`（`handleTargetList`） | `labelSelector`、`channelType`、`reachableOnly`、`pageSize`、`pageToken` |
| 目标探测（`handleTargetCheck`） | `fresh`、`timeoutSeconds` |
| `GET /templates`（`handleTemplateList`） | `nameContains`、`pageSize`、`pageToken` |
| `GET /system/config`（`handleSystemConfig`） | `section`、`redactSecrets` |

**审计 ID 格式校验（2026-11-28 起）**：AuditService 的 `changeId` / `runId` 以及 `ListAuditTraces` 的每个 `runIds` 元素在查询前统一校验。可选参数留空表示不按该维度过滤；非空值最长 **128 bytes**，首字符必须是 ASCII 字母或数字，后续仅允许 ASCII 字母、数字、`-`、`_`、`.`。SQL 片段、路径穿越、NUL、空白和超长值属于畸形输入：gRPC 返回 `InvalidArgument`，REST 的 `/audit/log`、`/audit/traces`、`/audit/verify` 及 gRPC 兼容端点返回 **HTTP 400**。格式合法但库中不存在的 ID 仍按各端点既有未找到语义处理：列表查询返回空结果，单 run 报告返回 `NotFound`，不用 400 冒充资源不存在。该校验不收紧为某一种生成器形状，以兼容既有 ID 前缀。

**`GET /audit/verify` 的响应**：顶层字段来自 `VerifyHashChainResponse`（`valid`、`entriesVerified`、`brokenEntryId`、`brokenReason`、`runs`），描述的是**按 run 的 trace 链**。响应额外携带一个 `auditChain` 成员，描述**全局 audit 链**：

```json
{
  "valid": true,
  "entriesVerified": 12,
  "runs": [ { "runId": "run-1", "valid": true, "entriesVerified": 5 } ],
  "auditChain": {
    "valid": true,
    "entriesVerified": 40,
    "unsealed": 0,
    "failures": []
  }
}
```

- `auditChain.failures[].type` 取值：`hash_mismatch`（内容被改）、`prev_hash_mismatch`（行被插入/删除/重连）、`empty_hash`（该行从未封链）、`key_epoch_mismatch`（该 keyed 行由不同的 HMAC key 算出——运维换了 key，**不是篡改**；需按 `deployment.md` §5.6 归档重开链）。
- 顶层 `valid` 是 `runs` 全部有效 **且** `auditChain.valid` 的合取；`brokenReason` 在来源是 audit 链时带 `audit_chain:` 前缀，便于区分是哪一条链报的。
- `unsealed` 单独计数：从未封链的行与被篡改的行需要不同的处置，不应混为一谈。
- gRPC 的 `/api/v1/AuditService/VerifyHashChain` **不含** `auditChain`——proto 未改动（其字段均为 run 维度，且本机无 `protoc` 无法重新生成）。需要 audit 链结果请用 REST 路径。

**刻意不支持**（旧版文档曾错误宣称支持）：`/changes` 的 `template`、`initiator`、`from`、`to`；`/audit/log` 的 `who`（实际参数名是 `actor`）与 `change`（实际是 `changeId`）；以及全局的 `offset`、`sort` / `sortBy` / `sortOrder`、`fields`、`team`、`environment`。

分页参数是 `pageSize` + `pageToken`，**没有 `offset` 参数**——`pageToken` 是"下一页起始偏移"的十进制字符串（`helpers.go` 的 `parsePageToken` / `buildPageToken`），空串表示从头开始，畸形或负值返回 `InvalidArgument`（刻意不静默回到第 0 页）。默认 `pageSize` 是 **50**；`maxPageSize = 1000` 的上限只在审计类服务里生效（`audit_service.go`），`ListChanges` 侧**没有**上限钳制。**没有字段投影**（`fields` 不被解析）。`limit` 仅在变更日志端点存在，含义是返回条数而非分页游标。

### 13.6 JSON 字段约定（protojson）

REST 网关的成功响应由 protojson（proto3 JSON 规范，默认选项）序列化，客户端集成时必须遵循以下约定：

1. **字段命名**：响应键名为 lowerCamelCase（如 `changeId`、`createdAt`、`planHash`）。请求体同时接受 lowerCamelCase 与原始 snake_case 两种拼写（如 `change_id` 与 `changeId` 均可）。
2. **零值省略**：proto3 零值字段**不会出现在响应中**——数值 `0`、空字符串 `""`、`false`、空列表、空映射、未设置的 message 字段均被省略。客户端必须把"字段缺失"等价于"该字段为零值"处理，不得区分二者；也不要依赖字段在响应中必然出现。
3. **int64 字段**：int64 字段（如 `createdAt` / `updatedAt` Unix 秒时间戳、`durationMs`）按 proto3 JSON 规范输出为 **JSON 字符串**（避免 64 位精度丢失），客户端应按字符串接收后再解析为数值。
4. **错误响应**：非 2xx 响应体统一为 `{"error": "<message>"}`（见 13.1 状态码映射）。

所有走 protojson 的端点（含 AlertService / DiagnosisService / ConversationService 的 gRPC 兼容端点）统一遵循上述约定。REST-only 的对话会话端点例外见 13.7。

> **2026-10-17 起这三个服务的准入状态各不相同，并且是被穷举而不是被点名的。** `DiagnosisService` 按**目标主机自己声明的环境**判：`Diagnose` 要 `apply`（判定先于任何远程采集，被拒即不执行、不花凭据、不留缓存报告），`GetDiagnosis` 要 `view`（判定在 id 解析之后，理由与代价见 `docs/identity-deployment.md` §6 第 8 条）。`ConversationService` 按 `permission.default_env` 判：`SendMessage` 要 `plan`、`SubscribeConversation` 按读要 `view`。`AlertService` **刻意不判**，见同一节第 6 条。受控面由 `cmd/levee/serve_policy_wiring_test.go` 从 proto 描述符枚举全集（现 10 个服务），每个服务必须落在受控集或例外表之一——新增一个未判定的服务会让守卫变红，而不是让清单变长。

### 13.7 对话会话端点（REST-only）

`/conversation/sessions*` 一组端点不经过 gRPC（会话管理不在 ConversationService 的 proto 面内），由 REST 网关直接驱动会话引擎，因此**不遵循** 13.6 的 protojson 约定：字段为 snake_case，成功响应统一带信封——`POST /conversation/sessions` 与 `GET /conversation/sessions/{id}` 返回 `{"session": {...}}`，`GET /conversation/sessions` 返回 `{"sessions": [...]}`，`POST /conversation/sessions/{id}/messages` 返回 `{"reply": {"text": ..., "action"?: {"type", "payload"}}}`，`DELETE /conversation/sessions/{id}` 返回 204。前端在 `web/src/api/index.ts` 的 `conversationApi` 内统一拆封并摊平 reply，视图层只见扁平 DTO。

所有权（P2-2）：命名令牌 / OIDC / SSO 会话的**认证主体**是会话归属的唯一依据，请求体或 query 里的 `user_id` 仅在无认证（开发模式）或旧式静态令牌（无已验证主体）时作为回退；详情 / 发消息 / 关闭对他人会话一律 403。

> **2026-10-17 起这组端点先过授权、再过归属。** 它们绕过 gRPC 服务，`SendMessage` 的门禁按构造覆盖不到，于是判定收在 `dispatchConversation` 里做一次（`internal/grpc/rest.go`）：GET 按读要 `view`，POST / DELETE 要 `plan`——与对话唯一能触发的变更动作（`CreateChangeDraft` → `CreateChange`）同一个 token。会话请求不带环境，故按 `permission.default_env` 判（口径见 `docs/identity-deployment.md` §6 第 7 条）。两类 403 可分辨：策略拒绝的文案带 `action "plan"` / `action "view"` 和 `levee authz explain` 那一行，归属拒绝的文案是 `session belongs to another user`；无 `plan` 的主体在问出"这个会话属于谁"之前就被挡下。**无可归因主体沿用既有姿态**（共享令牌 / 开发模式：读放行、写 401），所以 401 与 403 在这里是两种不同的原因，不是一个的两种写法。

执行语义（P2-3）：审核阶段回复「执行 / approve / yes」仅表示**确认建议**——会话保持 `reviewing`，回复文案为「建议已确认，尚未启动执行」，不会进入 `executing`（执行链接通前该状态不可达）；「拒绝 / reject / no」终止建议（`failed`），「修改 / modify」继续留在 `reviewing`。

---

## 第14章 配置文件

### 14.1 ~/.levee/config.yaml

配置文件支持多 profile，默认 profile 为 `default`，通过 `--profile` 切换。

配置示例：config.yaml

```yaml
# 默认 profile
default:
  server:
    url: https://levee.internal.example.com
    timeout: 30m
  auth:
    token: ${LEVEE_TOKEN}        # 环境变量引用，避免硬编码
    token_file: ~/.levee/token   # 或从文件读取，二选一
  output:
    color: true
    format: table                # table | json
    quiet: false
  defaults:
    priority: normal
    batch_gate: true
    rollback_on_failure: true
    approval_timeout: 24h
  integrations:
    vault:
      addr: https://vault.internal:8200
      role: levee
    prometheus:
      url: https://prom.internal:9090
    itsm:
      type: servicenow
      url: https://snow.internal
    notification:
      channels: [slack, email]
      slack_webhook: ${LEVEE_SLACK_WEBHOOK}

# 生产环境 profile
prod:
  server:
    url: https://levee-prod.internal.example.com
  auth:
    token: ${LEVEE_PROD_TOKEN}
  defaults:
    priority: normal
    approval_timeout: 4h         # 生产环境审批更紧凑

# 气隙环境 profile
airgap:
  server:
    url: https://levee-airgap.local
  integrations:
    vault:
      addr: https://vault-airgap.local:8200
    prometheus:
      url: https://prom-airgap.local:9090
```

表：配置项说明对照表

| 一级 | 二级 | 类型 | 说明 |
| --- | --- | --- | --- |
| `server` | `url` | string | 后端 API 地址 |
| `server` | `timeout` | duration | 单命令超时 |
| `auth` | `token` | string | API token，建议用环境变量引用 |
| `auth` | `token_file` | path | token 文件路径，与 token 二选一 |
| `output` | `color` | bool | 彩色输出 |
| `output` | `format` | enum | table / json |
| `output` | `quiet` | bool | 静默模式 |
| `defaults` | `priority` | enum | 默认优先级，取值同 `Change.priority`（见 13.2 的说明块） |
| `defaults` | `batch_gate` | bool | 批次间默认插入门禁 |
| `defaults` | `rollback_on_failure` | bool | 失败默认自动回滚 |
| `defaults` | `approval_timeout` | duration | 默认审批超时 |
| `integrations` | `vault` | map | Vault 凭据代理配置 |
| `integrations` | `prometheus` | map | Prometheus SLO 查询配置 |
| `integrations` | `itsm` | map | ITSM 集成配置 |
| `integrations` | `notification` | map | 通知渠道配置 |

### 14.2 环境变量

环境变量以 `LEVEE_` 前缀，覆盖配置文件同名项（大小写不敏感，下划线对应配置层级）。优先级高于配置文件、低于命令行显式参数。

表：环境变量对照表

| 环境变量 | 对应配置项 | 说明 |
| --- | --- | --- |
| `LEVEE_CONFIG` | `--config` | 配置文件路径 |
| `LEVEE_PROFILE` | `--profile` | 配置 profile |
| `LEVEE_SERVER_URL` | `server.url` | 后端 API 地址 |
| `LEVEE_TOKEN` | `auth.token` | API token |
| `LEVEE_TOKEN_FILE` | `auth.token_file` | token 文件路径 |
| `LEVEE_OUTPUT_FORMAT` | `output.format` | 输出格式 |
| `LEVEE_NO_COLOR` | `output.color` | 禁用彩色（设为 1 / true） |
| `LEVEE_TIMEOUT` | `server.timeout` | 单命令超时 |
| `LEVEE_API` | `--api` | 后端 API 地址，同 `LEVEE_SERVER_URL` |
| `LEVEE_SLACK_WEBHOOK` | `integrations.notification.slack_webhook` | Slack webhook 地址 |
| `LEVEE_LOG_LEVEL` | - | 日志级别：debug / info / warn / error |

---

## 附录A 命令速查表

按资源域分组，便于快速检索。

表：变更生命周期命令速查对照表

| 命令 | 语义 | 章节 |
| --- | --- | --- |
| `levee new` | 创建变更 | 2.1 |
| `levee clone` | 克隆变更 | 2.2 |
| `levee show` | 查看变更 | 2.3 |
| `levee list` | 列出变更 | 2.3 |
| `levee approve` | 通过审批 | 2.4 |
| `levee reject` | 驳回审批 | 2.4 |
| ~~`levee delegate`~~ | **转授权（未实现，无 CLI 入口；替代做法见 2.4）** | 2.4 |
| `levee apply` | 执行变更 | 2.5 |
| `levee pause` | 暂停单条 | 2.6 |
| `levee resume` | 恢复单条 | 2.6 |
| `levee pause-all` | 全局暂停 | 2.6 |
| `levee resume-all` | 全局恢复 | 2.6 |
| `levee cancel` | 取消变更 | 2.7 |
| `levee retry` | 重试失败批次 | 2.7 |
| `levee retry-host` | 单台重跑 | 2.7 |
| `levee rollback` | 按批回滚 | 2.8 |
| `levee rollback <run-id>` | 按批回滚（覆盖该 run 的全部批次） | 2.8 |
| `levee logs` | 查看日志 | 2.9 |
| `levee diff` | 变更 diff | 2.9 |
| `levee trace` | 执行 trace | 2.9 |
| `levee archive` | 归档 | 2.10 |
| `levee link` | 关联工单 | 2.10 |

表：其他域命令速查对照表

| 命令 | 语义 | 章节 |
| --- | --- | --- |
| `levee template list/show/create/validate/update/delete/version` | 模板管理 | 3 |
| `levee target list/check/import/remove/unmanage` | 目标管理 | 4 |
| `levee audit list/show/export/verify` | 审计合规 | 5 |
| `levee drift detect/report` | 漂移检测与趋势 | 6 |
| `levee drift baseline/schedule` | 基线管理 / 定时巡检 | `cli-reference.md` 第22章 |
| `levee secret list/add/rotate/revoke/show` | 凭据管理 | 7 |
| `levee user list/add` | 用户管理 | 8 |
| `levee team list/add` | 团队管理 | 8 |
| `levee version` | 查看版本 | 9 |
| `levee system config get/set` | 读写配置 | 9 |
| `levee system status` | 系统状态 | 9 |
| `levee system doctor` | 环境检查 | 9 |
| `levee run --shell <cmd>` | 本地直跑一条命令（调试逃生口，不经治理链） | 9 |
| `levee sqlreview` | 按治理规则集审一批 SQL（pass/warn/fail；fail 退出码 1） | 2.11 |

> `levee schedule`（cron 定时触发变更）已于 2026-10-28 **定档为不做**，故不在上表：LEVEE 定位为变更治理控制平面而非调度器（`docs/product-positioning.md` §2），触发归平台/CI（OpsMesh schedules / K8s CronJob / CI schedule），治理侧由 `window`（变更窗口阻断）与 `calendar`（冻结期）承担。当前定时能力仅为 `levee drift schedule` 的漂移巡检。详见 `docs/levee-design.md` §4.6.1 与 `docs/blocked-items.md` E-4。

---

## 附录B 与设计文档的映射关系

本设计中命令与设计文档（levee-design.md）章节的对应关系，便于追溯设计意图。

表：命令与设计文档映射对照表

| 命令 / 章节 | 设计文档章节 |
| --- | --- |
| 第2章 变更生命周期命令 | 4.4 D4 变更闭环（4.4.1-4.4.9） |
| `levee new <template>` | 4.2.3 模板实例化 |
| `levee clone` | 4.2.3 变更克隆 |
| `ChangeService/PlanChange`（无独立 CLI 子命令，apply 内部调用） | 4.4.2 plan 阶段、4.2.4 dry-run |
| `levee approve` / `reject` | 4.4.3 审批阶段（分级 / 超时 / 驳回）；转授权未实现，见 2.4 |
| `levee apply` | 4.4.4 apply 阶段（哈希校验 / 快照 / 分批 / 重启处理） |
| `levee pause` / `resume` | 4.4.4.4 主动暂停与恢复 |
| `levee pause-all` / `resume-all` | 4.4.7 全局暂停 |
| `levee retry-host` | 4.4.4.5 单台重跑 |
| `levee logs -f` | 4.4.4.6 实时日志 |
| `levee rollback` / `rollback-all` | 4.4.6 回滚协议 |
| `levee trace` | 4.7.1 变更审计 trace |
| `levee audit verify` | 4.7.1 哈希链、4.7.2 哈希链分片 |
| `levee drift detect` | 4.3 D3 状态与漂移（简化） |
| `levee sqlreview` | `product-positioning.md` §1/§2（数据库变更发布楔子；无 `levee-design.md` 对应章节） |
| `levee secret` | 4.8.1 凭据代理、4.8.5 凭据轮换 |
| 第13章 REST API | 7 组件架构 L1 接入层 |
| 第14章 配置文件 | 4.10 D12 部署形态（单机 / 集群 / 气隙 profile） 
### 13.8 ChatOps 入向决策（POST /chatops/callback/&lt;bot&gt;）

审批事件的**出向**镜像（请求卡、决定广播）之外，ChatOps 层同时是**决策的入向入口**：聊天客户端里点「通过 / 驳回」或输入 `/levee approve <run-id>`，与在控制台、移动端深链、CLI 上操作**同一个审批状态机**。此前卡片背后的动词是命令路由器的内置空桩（回复 "no handler registered"）——点击落在无人接听的处理器上，本端点与配套接线补上这一环。

**挂载与认证**：每个配置了签名 secret 的 bot 挂一条路由 `/chatops/callback/<bot 名>`（`gw.SetPublicRoute`，**免 Bearer**——平台签名是它唯一能出示的凭据）。路由内的 `chatops.CallbackHandler` 先验签再分发：Slack `X-Slack-Signature`（v0:timestamp:body 的 HMAC，5 分钟新鲜度）、钉钉 `timestamp`+`sign`、飞书 `X-Lark-Signature`+`X-Lark-Request-Timestamp`（后两者为 `timestamp
secret` 构造，1 小时容差），body 上限 1MB，验签失败 **401 且不进入路由**。没有 secret 的 bot **不挂入向路由**（出向镜像照旧，启动日志点名说明）——一个不验签的决策端点比没有端点更糟。飞书/Events API 的 url_verification challenge 在验签通过后原样回显。

**身份映射（`notify.chatops.bots[].identity_map`）**：平台签的是它自己的用户 id（飞书 open_id / Slack member id / 钉钉 staffId），而审计要记的是 LEVEE 主体。映射表按平台配置（每个 bot 一张，id 只在平台内唯一）；**未配置时按原值透传**——部署环境里两者本就同形的无需建表。**映射不到或为空一律拒绝决策**（不猜、不落到某个共享主体），真正兜底的是审批服务本身：非审批人名单内的主体投票会被 `ErrUnauthorizedApprover` 拒绝并回名单，发起人自审被 `exclude_initiator` 拒绝。也就是说聊天是**新的输入通道，不是新的权限来源**。

**动词**：`approve <run-id>`（记账 + 结算 run；法定人数未到时如实回答 n/m）、`reject <run-id> --reason <原因>`（一票否决，原因必填）、`status <run-id>`（等级/所需票数/已收集票数/审批人名单/有效期）。决定先落账、run 后结算；结算失败会明说"批准已落账但变更不会自动放行"，不假装成功。

|