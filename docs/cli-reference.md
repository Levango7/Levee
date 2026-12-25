# LEVEE CLI 参考文档

## 全局选项

以下选项适用于所有子命令，通过 persistent flags 注册在根命令上。

| 选项 | 短选项 | 默认值 | 说明 |
|------|--------|--------|------|
| `--config` | `-c` | `~/.levee/config.yaml` | 配置文件路径 |
| `--json` | `-j` | `false` | JSON 输出格式，机器可读 |
| `--quiet` | `-q` | `false` | 静默模式，仅输出对象 ID |
| `--verbose` | `-v` | `false` | 详细输出，包含调试日志 |
| `--no-color` | | `false` | 禁用彩色输出，用于管道/日志归档 |
| `--profile` | | `default` | 配置 profile，用于多环境切换 |
| `--timeout` | | `30m` | 单命令超时，超时退出码 8 |
| `--api` | | | 后端 API 地址，用于 CLI 直连集群形态 server |
| `--token` | | | API token，CLI 认证用 |
| `--local` | | `false` | 本地模式，直连本地 store。与 `--remote` 二选一；**两者都不给时即为本地**（默认形态） |
| `--remote` | | `false` | 远程模式：通过 gRPC 连到 `--server`。**当前由 `agent list / show / remove`（读 daemon 注册表）、`version` / `system version`（报服务端构建）、`system status`（报服务端运行健康；config/db 字段仍是本地事实）、`start`（服务端异步接受执行；本地 CLI 不提供）、`template list` / `template show`（读服务端模板库）、`target list`（读服务端库存）、`target history`（读服务端近期变更；`--json` 少 10 个键并由 `meta.local_only` 点名）、`group list`（读服务端分组）、`audit verify`（在服务端 store 上验链）、`audit list / export / show`（读服务端 trace 行；show 按 id 取单条）消费**；其余命令带 `--remote` 会以 `[exit=2]` 直接拒绝，而不是悄悄按本地语义执行——后者会让操作者以为在跟 server 说话，实际把数据写进 server 永远不读的本地库 |
| `--server` | | `localhost:9090` | gRPC server 地址，仅 `--remote` 时生效 |

## 退出码

| 退出码 | 含义 |
|--------|------|
| 0 | 成功 |
| 1 | 通用错误 |
| 2 | 参数错误（缺少必填参数、格式错误） |
| 3 | 权限不足 / 审批授权被拒 |
| 4 | 状态冲突（run 当前状态不允许该操作） |
| 5 | 重试次数超限（最多 3 次） |
| 6 | 哈希链验证失败 |
| 7 | 归档部分失败 |
| 8 | 命令超时 |

## 第1章 变更管理

### 1.1 new

从模板实例化一个 workflow。

```text
levee new <template> [--params key=val,key2=val2]
```

**参数**

| 参数 | 必填 | 说明 |
|------|------|------|
| `<template>` | 是 | 模板名称 |

**选项**

| 选项 | 默认值 | 说明 |
|------|--------|------|
| `--params` | | 参数键值对，格式 `key=val,key2=val2` |

**示例**

```命令示例：从模板创建 workflow
levee new nginx-reload --params target=web01.prod,env=production
```

**输出**

创建的 run 状态为 `draft`，返回 `run_id`、模板名称、实例化内容和参数。

渲染后的工作流写在该 run 的 workflow 源字段上（`run.WorkflowName`，与 gRPC 实例化
路径同一个字段），`levee plan` 解析的就是它；模板名称另存于 `template_name`。落库前
渲染结果要过 `levee compile --strict` 的两道门（解析、结构校验），且不允许残留
`{{.参数}}` 占位符——任一条不过命令以 **exit 2** 拒绝，且**不创建 run**（实测：旧方言
模板报 `template "x" renders a workflow that does not parse: LE002 ...`，漏传可选参数报
`template "x" leaves parameter(s) unsubstituted: y`）。

渲染结果同时走一遍编译期提示（见第 12 章）：模板没有声明 `window` / `approval` /
`batches` 时逐条打 stderr 并冠以 `advisory: template <名>: …`，**run 照常创建、退出码
不变**——提示说的是"这条 run 跑在哪些缺省上"，单条命令拒绝它并不会让那份草案变得合法。
`--json` 的 stdout 信封不含提示文字。

### 1.2 clone

克隆历史 run 为可编辑草稿。

```text
levee clone <run-id>
```

**参数**

| 参数 | 必填 | 说明 |
|------|------|------|
| `<run-id>` | 是 | 要克隆的历史 run ID |

**说明**

- 克隆保留原始 run 的参数、batch 结构和 step 定义
- 克隆后的 run 获得新 ID，状态为 `draft`
- 不保留原始 run 的 trace、审计和审批记录

**示例**

```命令示例：克隆历史 run
levee clone run-abc123
```

### 1.3 show

查看 run 详细信息。

```text
levee show <run-id>
```

**参数**

| 参数 | 必填 | 说明 |
|------|------|------|
| `<run-id>` | 是 | run ID |

**输出**

包含 run 元数据、batch 执行摘要、step 状态、审计 trace 列表，以及一行 **Evidence**：执行证据与实际发生的事有多吻合。

**Evidence 判定**

证据（batch/step 行）是在批次闭包返回后**一次性写入**的，所以有三种情况会让 run 的状态说有动作、证据表却什么也没有；这一行负责把「不知道」说出来，而不是渲染成一个空的 step 列表（那会被读成「什么都没跑」）：

| 判定 | 含义 | 依据 |
|------|------|------|
| `not_started` | 从未派发，没有可对照的证据 | `draft` / `planned` / `pending`；或 `approved` 且没有任何派发分配行 |
| `in_flight` | 执行者仍持有该 run，证据尚未写入是设计如此 | `running` / `paused`；或 `approved` 且已被 claim |
| `complete` | 执行过的每一步都有证据行，且没有记录到缺口 | 存在 batch/step 行，且无缺口事件 |
| `partial` | 一部分有据、一部分已知缺失（该次尝试的行从未写入） | `evidence_incomplete` 事件；或 `interrupted` 但存在早期尝试的证据行 |
| `missing` | **派发过，且一行证据都没有——可能已经改过主机** | `evidence_discarded` 事件；或 `interrupted` 无证据行；或被派发过的 `cancelled` |
| `unrecorded` | 终态 run 既无证据行、也无派发记录：可能早于逐批持久化，也可能从未执行 | 其余情况 |

`--json` 在 `data.evidence` 给出同样的判定：`kind` / `reason` / `unsafe_to_retry`。判定由 `internal/evidence` 一处实现，`levee show` 与重试路径共用——「能不能安全重试」不是某个输出面的意见。

`interrupted` 的 run 在证据表为空时**不是**「没跑过」：节点崩溃、或执行者在写证据前丢掉了租约（那种情况下已执行的证据是**故意丢弃**的，见 `internal/wiring` 的围栏注释），都可能是「跑过但没记下来」。`levee retry` 遇到 `partial` / `missing` / `unrecorded` 会先告警，并把这次决定写成 run trace 链上的 `retry_over_unknown_outcome`。

**示例**

```命令示例：查看 run 详情
levee show run-abc123
```

### 1.4 list

列出变更 run，支持过滤和分页。

```text
levee list [--status STATUS] [--template NAME] [--limit N] [--offset N]
```

**选项**

| 选项 | 默认值 | 说明 |
|------|--------|------|
| `--status` | | 按状态过滤（如 running, completed, draft） |
| `--template` | | 按模板名称过滤 |
| `--limit` | `20` | 最大返回数量 |
| `--offset` | `0` | 跳过数量（分页用） |

**示例**

```命令示例：列出所有运行中的 run
levee list --status running

命令示例：分页查询
levee list --limit 10 --offset 20
```

### 1.5 diff

比较两个 run 的差异。

```text
levee diff <run-a> <run-b>
```

**参数**

| 参数 | 必填 | 说明 |
|------|------|------|
| `<run-a>` | 是 | 第一个 run ID |
| `<run-b>` | 是 | 第二个 run ID |

**输出**

比较参数、状态、审批状态、plan hash 和 batch 执行情况，输出差异列表。无论是否存在差异，退出码均为 0；退出码 1 表示操作错误。

**示例**

```命令示例：比较两个 run
levee diff run-abc123 run-def456
```

## 第2章 审批控制

### 2.1 approve

审批通过一个 run。

```text
levee approve <run-id> [--comment TEXT] [--level LEVEL]
```

**参数**

| 参数 | 必填 | 说明 |
|------|------|------|
| `<run-id>` | 是 | run ID |

**选项**

| 选项 | 默认值 | 说明 |
|------|--------|------|
| `--comment` | | 审批备注 |
| `--level` | | 审批级别：standard / high / emergency |

**说明**

- 当足够多的审批人通过后（由审批级别决定），run 状态转为 `approved`
- 一票否决：任何一次 reject 即可否决整个审批

**示例**

```命令示例：标准审批
levee approve run-abc123

命令示例：高级别审批带备注
levee approve run-abc123 --level high --comment "已确认变更窗口"
```

### 2.2 reject

驳回一个 run。

```text
levee reject <run-id> --reason TEXT
```

**参数**

| 参数 | 必填 | 说明 |
|------|------|------|
| `<run-id>` | 是 | run ID |

**选项**

| 选项 | 默认值 | 说明 |
|------|--------|------|
| `--reason` | | 驳回原因（必填） |

**说明**

- 单次 reject 立即否决整个审批（一票否决语义）
- `--reason` 为必填参数，省略时返回退出码 2

**示例**

```命令示例：驳回 run
levee reject run-abc123 --reason "变更窗口已关闭"
```

## 第3章 执行控制

### 3.1 plan

为变更 run 生成并持久化执行计划。计划工件绑定 `plan_hash` 存到 run 行上，apply 执行的必是这份已持久化的计划。

```text
levee plan <run-id> --targets h1,h2 [--dry-run]
```

**参数**

| 参数 | 必填 | 说明 |
|------|------|------|
| `<run-id>` | 是 | run ID |

**选项**

| 选项 | 默认值 | 说明 |
|------|--------|------|
| `--targets` | | 目标主机列表（必填，逗号分隔或重复传参；须存在于资源清单） |
| `--dry-run` | `false` | 只生成并展示计划，不持久化 |

**说明**

- 计划生成只读取存储与资源清单，不连接任何目标主机，因此无需引擎开关
- 正式生成后计划持久化并与 `plan_hash` 绑定；`--dry-run` 不持久化，apply 在此之前会拒绝执行（exit=4）
- 未列入 `--targets` 的主机不会出现在计划批次中；未知/已退役主机被拒绝（exit=1）
- 批次并行度取工作流定义；apply 时可用 `--max-concurrency` 统一覆盖

**示例**

```命令示例：生成并持久化计划
levee plan run-abc123 --targets web-01,web-02

命令示例：预览不持久化
levee plan run-abc123 --targets web-01 --dry-run
```

### 3.2 apply

触发 run 执行。

```text
levee apply <run-id> [--force] [--engine-enabled] [--max-concurrency N]
```

**参数**

| 参数 | 必填 | 说明 |
|------|------|------|
| `<run-id>` | 是 | run ID |

**选项**

| 选项 | 默认值 | 说明 |
|------|--------|------|
| `--force` | `false` | 跳过审批检查，强制执行（引擎路径下映射为自动批准） |
| `--engine-enabled` | `false` | 通过进程内执行引擎真实执行（默认关闭：仅状态流转，不触达目标主机） |
| `--max-concurrency` | `0` | 统一覆盖计划中各批次的并行度上限（`0` 表示按计划原值执行） |

**说明**

- 不加 `--force` 时，仅 `approved` 状态的 run 可执行；加 `--force` 时 `pending`/`draft` 也可执行
- 默认路径（不加 `--engine-enabled`）为 status-only：只做状态流转，不真实执行
- `--engine-enabled` 与 serve 走同一 ChangeService 路径（审批、冻结、计划门完全一致）：run 必须先经 `levee plan`（或 gRPC PlanChange）持久化计划，否则拒绝执行且状态不变（exit=4）
- 引擎路径同步执行到终态并回写状态（`completed` / `rolled_back` / `rolled_back_partial` / `rollback_incomplete` / `failed`——后两个是 D-2 v2 的回滚判定：**回滚未完全收敛**时不得报告为干净的 `rolled_back`），批次与步骤证据落库；执行失败时 JSON 输出先行打印、随后以 exit=1 退出

**示例**

```命令示例：正常执行
levee apply run-abc123

命令示例：强制执行
levee apply run-abc123 --force

命令示例：引擎真实执行
levee plan run-abc123 --targets web-01,web-02
levee approve run-abc123
levee apply run-abc123 --engine-enabled
```

### 3.2a start（远程异步执行）

通过运行中的 server 接受执行，不等待引擎终态。

```text
levee --remote --server <host:9090> start <run-id> --idempotency-key <key> [--force] [--max-concurrency N]
```

**说明**

- `--idempotency-key` 必填、最长 128 字节；断线或重试时必须复用原键。相同键与相同执行参数返回 `duplicate=true`，不会再次执行；相同键配不同参数会被拒绝。
- 返回的 `execution_id` 就是 change id；`status=running` 只是已接受，不是成功终态。使用 `GetChange` 或 `WatchChange` 重连读取实际终态。
- 本命令只支持 `--remote`。本地 CLI 返回后会关闭 store 并退出，无法承载仍在运行的后台引擎；本地同步真实执行使用 `levee apply <run-id> --engine-enabled`。
- `--force` 与 `--max-concurrency` 的治理语义与引擎模式 `apply` 相同；高危/紧急变更不能借 `--force` 绕过审批。

### 3.3 pause

暂停单个 run。

```text
levee pause <run-id>
```

**参数**

| 参数 | 必填 | 说明 |
|------|------|------|
| `<run-id>` | 是 | run ID |

**说明**

- 仅 `running` 或 `pending` 状态的 run 可暂停
- 暂停后保留所有状态，可通过 `resume` 恢复

**示例**

```命令示例：暂停 run
levee pause run-abc123
```

### 3.4 resume

恢复暂停的 run。

```text
levee resume <run-id>
```

**参数**

| 参数 | 必填 | 说明 |
|------|------|------|
| `<run-id>` | 是 | run ID |

**说明**

- 仅 `paused` 状态的 run 可恢复
- 恢复后状态转为 `running`，从暂停点继续执行

**示例**

```命令示例：恢复 run
levee resume run-abc123
```

### 3.5 pause-all

全局暂停所有 run。

```text
levee pause-all [--reason TEXT]
```

**选项**

| 选项 | 默认值 | 说明 |
|------|--------|------|
| `--reason` | | 全局暂停原因（记录在审计中） |

**说明**

- 高权限操作，需要 `pause:all` 权限
- CLI 模式下默认拥有该权限（通过 `LEVEE_PERMISSIONS` 环境变量控制）
- 为每个受影响的 run 记录审计条目

**示例**

```命令示例：全局暂停
levee pause-all --reason "紧急维护窗口"
```

### 3.6 resume-all

全局恢复所有暂停的 run。

```text
levee resume-all [--reason TEXT]
```

**选项**

| 选项 | 默认值 | 说明 |
|------|--------|------|
| `--reason` | | 全局恢复原因（记录在审计中） |

**说明**

- 高权限操作，需要 `resume:all` 权限
- CLI 模式下默认拥有该权限

**示例**

```命令示例：全局恢复
levee resume-all --reason "维护窗口结束"
```

### 3.7 cancel

取消未执行的 run。

```text
levee cancel <run-id> [--reason TEXT]
```

**参数**

| 参数 | 必填 | 说明 |
|------|------|------|
| `<run-id>` | 是 | run ID |

**选项**

| 选项 | 默认值 | 说明 |
|------|--------|------|
| `--reason` | | 取消原因（记录在审计中） |

**说明**

- 仅 `pending` 或 `draft` 状态的 run 可取消
- 已运行或已完成的 run 不可取消，请使用 `pause` 或 `rollback`
- 取消操作记录审计条目

**示例**

```命令示例：取消 run
levee cancel run-abc123 --reason "需求变更"
```

### 3.8 retry

重试失败的 run。

```text
levee retry <run-id>
```

**参数**

| 参数 | 必填 | 说明 |
|------|------|------|
| `<run-id>` | 是 | run ID |

**说明**

- 仅 `failed` 或 `paused` 状态的 run 可重试
- 每个 run 最多重试 3 次，超出返回退出码 5
- 重试从失败点重新执行

**示例**

```命令示例：重试 run
levee retry run-abc123
```

### 3.9 retry-host

重试 run 中失败的主机。

```text
levee retry-host <run-id> <host>
```

**参数**

| 参数 | 必填 | 说明 |
|------|------|------|
| `<run-id>` | 是 | run ID |
| `<host>` | 是 | 目标主机名 |

**说明**

- 仅 `failed` 或 `paused` 状态的 run 可执行
- 每个主机最多重试 3 次，超出返回退出码 5

**示例**

```命令示例：重试指定主机
levee retry-host run-abc123 web01.prod
```

### 3.10 rollback

回滚一条变更 run。命令走的是服务端同一套 `RollbackChange` 服务（控制台调用的也是它），
因此准入检查、风险门禁、补偿派发、终态与审计行都与服务端一致。

```text
levee rollback <run-id> [--dry-run]
```

**参数**

| 参数 | 必填 | 说明 |
|------|------|------|
| `<run-id>` | 是 | run ID |

**选项**

| 选项 | 默认值 | 说明 |
|------|--------|------|
| `--dry-run` | `false` | 预览：只报告「会补偿哪些主机、会跳过哪些主机」，不补偿任何主机、不改写任何记录、不写审计行 |

**说明**

- 仅 `completed`、`failed`、`rolled_back_partial` 或 `rollback_incomplete` 状态可回滚；
  其余状态服务端拒绝（退出码 4），命令不改写 run
- 回滚按执行 batch 的逆序、batch 内步骤的逆序执行各步骤声明的 rollback 步骤
- 回滚完成后 run 状态转为三种回滚结论之一：`rolled_back`（补偿齐备）、
  `rolled_back_partial`（部分补偿完成）、`rollback_incomplete`（没有补偿完成）
- 手动回滚**不**运行 post-rollback 验证：`verify_after` 是前向执行路径上的门禁，
  手动回滚路径不经过闭包执行器
- `--dry-run` 是只读的：它不改写 run 状态、不写审计行、不恢复快照、不派发补偿
- 旧的 `--force` 选项已移除：它只能绕过 CLI 自己那份状态检查，而放行后的唯一结果是
  把 run 写进一个没有任何组件消费的状态（详见 CHANGELOG 同名条目）

**示例**

```命令示例：回滚 run
levee rollback run-abc123

命令示例：先预览再回滚
levee rollback run-abc123 --dry-run
```

## 第4章 观察性

### 4.1 logs

查看 run 日志。

```text
levee logs <run-id> [--target HOST] [-f]
```

**参数**

| 参数 | 必填 | 说明 |
|------|------|------|
| `<run-id>` | 是 | run ID |

**选项**

| 选项 | 短选项 | 默认值 | 说明 |
|------|--------|--------|------|
| `--target` | | | 按主机过滤日志 |
| `--follow` | `-f` | `false` | 实时跟踪日志流（每 2 秒轮询） |

**示例**

```命令示例：查看日志
levee logs run-abc123

命令示例：按主机过滤
levee logs run-abc123 --target web01.prod

命令示例：实时跟踪
levee logs run-abc123 -f
```

### 4.2 trace

查看审计 trace 并验证哈希链完整性。

```text
levee trace <run-id> [--verify]
```

**参数**

| 参数 | 必填 | 说明 |
|------|------|------|
| `<run-id>` | 是 | run ID |

**选项**

| 选项 | 默认值 | 说明 |
|------|--------|------|
| `--verify` | `false` | 验证哈希链完整性 |

**说明**

- 输出完整的审计 trace 记录，包含 prev_hash 和 curr_hash
- 加 `--verify` 时验证哈希链，验证失败返回退出码 6

**示例**

```命令示例：查看审计 trace
levee trace run-abc123

命令示例：验证哈希链
levee trace run-abc123 --verify
```

### 4.3 archive

将 run 的审计 trace 归档到 WORM 存储。

```text
levee archive <run-id>
```

**参数**

| 参数 | 必填 | 说明 |
|------|------|------|
| `<run-id>` | 是 | run ID |

**说明**

- 将 trace 记录追加到 Write-Once-Read-Many 存储
- 每条记录附带内容校验和
- 已归档的记录自动跳过
- 部分记录归档失败时打印警告但继续处理（非阻塞）
- 部分失败时返回退出码 7

**示例**

```命令示例：归档审计 trace
levee archive run-abc123
```

### 4.4 link

关联 run 与事件单。

```text
levee link <run-id> --incident <incident-id>
```

**参数**

| 参数 | 必填 | 说明 |
|------|------|------|
| `<run-id>` | 是 | run ID |

**选项**

| 选项 | 默认值 | 说明 |
|------|--------|------|
| `--incident` | | 事件单 ID（必填） |

**说明**

- 更新 run 的 `incident_id` 字段，建立变更与事件的追溯关联

**示例**

```命令示例：关联事件单
levee link run-abc123 --incident INC-20260816-001
```

## 第5章 模板管理

### 5.1 template list

列出所有模板。加 `--remote` 时列出**服务端**模板库里的模板（同一组列：NAME / ID / DESCRIPTION），`--tag` 同样生效。

```text
levee template list [--tag key=value]
```

**选项**

| 选项 | 默认值 | 说明 |
|------|--------|------|
| `--tag` | | 按 tag 过滤（格式 key=value） |

**示例**

```命令示例：列出所有模板
levee template list

命令示例：按 tag 过滤
levee template list --tag category=web

命令示例：列出 server 的模板库
levee --remote --server localhost:9090 template list
```

> **远程模式的精度差异**：`--json` 里的 `created_at` 在本地是完整时间戳（含亚秒），远程只到**秒**——线上字段是 int64 秒。逐字段比较的脚本要按秒对齐，逐字节比较两个模式的输出则会在这一列上不同。

### 5.2 template show

查看模板详情。

```text
levee template show <name>
```

**参数**

| 参数 | 必填 | 说明 |
|------|------|------|
| `<name>` | 是 | 模板名称 |

**说明**

- 输出模板的完整定义：ID / 名称 / 描述 / 创建与更新时间 / 标签 / **全部参数声明**（名称、类型、必填与否、默认值、描述）/ 工作流内容
- 加全局 `--remote` 时读**服务端**模板库（`TemplateService.GetTemplate`），三种输出形状与本地逐字节一致；模板不存在时两种模式都报 `get template: template: template not found`
- **精度差异（如实标注）**：`--json` 的 `created_at` / `updated_at` 本地含亚秒，远程只到秒；人类输出用 RFC3339（不带亚秒），两种模式相同

**示例**

```命令示例：查看模板详情
levee template show nginx-reload
levee --remote --server localhost:9090 template show nginx-reload
```

### 5.3 template create

创建新模板。

```text
levee template create --name NAME --content YAML [--description TEXT] [--params JSON]
```

**选项**

| 选项 | 默认值 | 说明 |
|------|--------|------|
| `--name` | | 模板名称（必填） |
| `--content` | | 模板 YAML 内容（必填） |
| `--description` | | 模板描述 |
| `--params` | | 模板参数，JSON 数组格式 |

**示例**

```命令示例：创建模板
levee template create --name nginx-reload --content "name: nginx-reload
steps:
  - name: reload
    action: shell
    command: systemctl reload nginx" --params '[{"name":"target","description":"Target host"}]'
```

### 5.4 template delete

删除模板。

```text
levee template delete <name>
```

**参数**

| 参数 | 必填 | 说明 |
|------|------|------|
| `<name>` | 是 | 模板名称 |

**示例**

```命令示例：删除模板
levee template delete nginx-reload
```

## 第6章 目标管理

### 6.1 target list

列出持久库存里的目标主机（含分组、标签与生命周期状态）。

```text
levee target list [--group NAME] [--status STATUS]
```

**选项**

| 选项 | 默认值 | 说明 |
|------|--------|------|
| `--group` | | 按**分组名**过滤（如 `prod/db`）；名字不存在时报 `group "x" not found`，而不是返回空列表 |
| `--status` | | 按状态过滤：`active` / `frozen` / `retired` |
| `--format` | | 输出格式（当前仅 `text`） |

**说明**

- 数据来自 inventory 存储（`targets` 表），按 `hostname, port` 排序；不是从历史 run 的 step 记录里反推的
- 加全局 `--remote` 时读**服务端**库存（`TargetService.ListTargets`），列与本地一致：ADDRESS / PORT / CHANNEL / STATUS / LABELS
- `--group` 在远程模式下按名字发给服务端解析（`ListTargetsRequest.group_name`），未知分组同样报 `group "x" not found`；`--status` 在客户端过滤（RPC 无该字段）
- 人类输出的 LABELS 列按标签名排序（本地与远程都如此），重复执行输出稳定
- **精度差异（如实标注）**：`--json` 的 `created_at` / `last_checked_at` 在本地保留亚秒精度，远程只到秒（线上是 int64 秒）

**示例**

```命令示例：列出目标主机
levee target list
levee --remote --server localhost:9090 target list --group prod/db
```

### 6.2 target import

从 YAML 清单导入分组与目标主机。导入是幂等的：按地址（hostname + port）匹配已有行，重复导入更新而不重复创建。

```text
levee target import --file PATH [--default-group NAME] [--allow-env-conflict]
```

**选项**

| 选项 | 默认值 | 说明 |
|------|--------|------|
| `--file` | | 输入文件路径（必填，YAML 清单） |
| `--default-group` | | 未显式声明 `group` 的目标归入此分组（不存在时创建） |
| `--allow-env-conflict` | `false` | 允许导入与该主机在 `target-ownership.yaml` 中的环境不一致的 `labels.env`；覆盖会写审计并打印警告 |

**文件格式**

```yaml
groups:
  - name: web
targets:
  - address: web-01.example.com
    port: 22
    channel_type: ssh
    group: web
    labels:
      env: prod
    credential_ref: cred-a1b2c3
```

- `targets` 必填；`address` 必填，可写 `host` 或 `host:port`
- `port` 省略时按 `channel_type` 取默认值（ssh 22 / winrm 5985）
- `labels` 省略时保留已存在行的标签（仅当 `status` 也未变化）；否则清空
- `labels.region` 是保留键（跨机房放置）：值必须是单个机房名——首尾空白会被去掉，中间不得有空白或逗号。存下来的值会与节点申报的 `region=<名>` **逐字节比较**，所以值不合法时该行导入直接失败并点名 `label "region"`，而不是存进去等派发时以「没有节点覆盖该机房」为由拒绝（那样会把操作员送去查节点，而错误其实在清单里）
- 未知键会被拒绝（`KnownFields`），拼错的字段不会静默变成标签

**环境归属检查**

若 `<dataDir>/target-ownership.yaml` 声明了某台主机的环境，而文件会把它的 `env` 写成另一个值，导入默认失败（点名主机、两侧环境与注册表文件）。确认要按文件入库时必须显式加 `--allow-env-conflict`；豁免只作用于本次调用，并写一条 `import_env_conflict` 审计。

注册表未声明的主机不受此检查影响。

**示例**

```bash
levee target import --file hosts.yaml --default-group web
levee target import --file hosts.yaml --allow-env-conflict
```

### 6.3 target check

对目标主机运行预检。

```text
levee target check <host>
```

**参数**

| 参数 | 必填 | 说明 |
|------|------|------|
| `<host>` | 是 | 目标主机名 |

**说明**

- 验证目标主机的可达性
- 输出可达性状态、延迟和错误信息

**示例**

```命令示例：预检主机
levee target check web01.prod
```

### 6.3.1 capabilities

对目标执行只读能力探测，输出当前环境实际支持哪些执行动作及原因。

```text
levee capabilities [host] [--target <host>] [--json] [--quiet]
```

**参数与选项**

| 参数/选项 | 必填 | 说明 |
|------|------|------|
| `<host>` 或 `--target` | 是 | inventory 中的目标主机名，二选一 |
| `--json` | 否 | 输出 `levee.capabilities/v1` 结构化报告 |
| `--quiet` | 否 | 只输出 supported/unknown 计数 |

**说明**

- 复用执行链的 inventory、credential resolver 与 `Engine.Dial`，不是另建一条旁路。
- 探测 OS、apt/dnf/yum/apk、systemd/sysvinit、psql/pg_dump/mysql/pt-online-schema-change，以及 36 个动作的支持状态。
- 只执行 `which`、`--version`、`--help`、`uname`、`cat /etc/os-release`、`test` 等只读命令，不安装包、不启动服务、不修改数据库。
- 输出分 `supported` / `unsupported` / `unknown`；unknown 不计为支持。`mysql.replica_switch` 缺真实拓扑时即属此列。
- 这是 **live-probe（当前观测）**，不是生产验收结论；完整证据等级见 `docs/compatibility-matrix.md`。
- 当前只支持本地 inventory 模式，`--remote` 会明确拒绝。

**示例**

```bash
levee capabilities --target db01.prod
levee capabilities db01.prod --json
```

### 6.4 target history

列出某台主机近期发生过的变更：按该主机的 step 记录找到所属 run，再按 run 去重。

```text
levee target history <host> [--limit N]
```

**参数**

| 参数 | 必填 | 说明 |
|------|------|------|
| `<host>` | 是 | 目标主机名，匹配 `steps.host` |

**选项**

| 选项 | 默认值 | 说明 |
|------|--------|------|
| `--limit` | `20` | 最多显示多少条（传 ≤0 按 20 处理） |

**说明**

- 列为 RUN / WORKFLOW / STATUS / CREATED，CREATED 精确到日期
- WORKFLOW 显示的是解析出的工作流名：`runs.workflow_name` 存的是工作流**原文**，经 `dsl.DisplayName` 取声明名；原文解析不出名字时原样显示
- 本地模式读本地库的 `steps` + `runs`；`--json` 输出完整的 run 对象，`meta` 为 `null`

**远程模式**

- 加全局 `--remote` 时走 `InventoryService.TargetHistory`，由服务端查它自己的库
- 人类表格两种模式**逐字节相同**：两个模式填同一个 `targetHistoryRow`、共用同一个渲染函数
- **`--json` 是本地键集合的子集**，这是本系列里唯一一处远程比本地少字段。原因是线上的 `TargetHistoryEntry` 只带 run_id / workflow_name / status / creator / created_at 五个字段，而 `params`、`plan_json` 这类大字段按本仓既定边界不进列表 RPC——同一判据写在 `proto/levee.proto` 的 `Change.plan` 注释里（"never for ListChanges"）
- 缺的键由输出自己点名，不静默省略：`--json` 的 `meta.local_only` 列出 `template_name`、`params`、`plan_hash`、`plan_json`、`approval_status`、`approval_level`、`priority`、`updated_at`、`incident_id`、`tenant_id`，并带 `meta.mode` / `meta.server`。这个形状与 `system status` 远程模式的做法一致
- 保留的键**名字和形态与本地一致**：主键仍叫 `id`（不是线上字段名 `run_id`），`created_at` 仍是 RFC3339 字符串（不是裸的秒计数）。消费方只需容忍少键，不需要按模式分支
- `--limit` 会发到服务端；超过 `int32` 上限时按上限请求，避免把操作员输入的数字悄悄换成另一个
- 服务端按调用方的部署命名空间读权限过滤可见 run（本地模式没有这一步）
- **两处未消除的差异（在册待决，见 docs/blocked-items.md）**：线上 `created_at` 只有整秒；且本地 PostgreSQL 路径把库里的时刻解成会话时区、SQLite 解成 UTC，而远程固定按 UTC 渲染——在 PostgreSQL 部署上同一 run 的 CREATED 列可能与本地差一天

**示例**

```命令示例：查某主机近期变更
levee target history db-01.prod --limit 5
levee --remote --server localhost:9090 target history db-01.prod --json
```

### 6.5 target label

修改**单台**已存在主机的标签，不需要重述它的其余标签。

```text
levee target label set <address> key=value [key=value ...] [--port N]
levee target label unset <address> key [key ...] [--port N]
```

**参数**

| 参数 | 必填 | 说明 |
|------|------|------|
| `<address>` | 是 | `host` 或 `host:port`；端口优先级与 `target import` 相同（`--port` 覆盖地址里的端口，缺省 22） |
| `key=value` / `key` | 是 | `set` 收赋值（至少一个），`unset` 收键名（至少一个） |

**选项**

| 选项 | 默认值 | 说明 |
|------|--------|------|
| `--port` | `0` | 覆盖地址里的端口；`0` 表示按地址与默认值解析 |

**说明**

- **语义是编辑，不是替换**：未点名的键保持原样。这与 `target import` 相反（导入会用文件里的标签集替换该行），因此给一台已上线的机器补一个 `region` 不再需要把它的整套标签再抄一遍
- 幂等：把键设成它已有的值、或 `unset` 一个不存在的键，都是 no-op；人类输出会写 `unchanged`，`--json` 的 `changed` 为 `false`，不谎称写过
- **`env` 不可经此编辑**：目标机的环境决定策略把读与远程执行授权到哪，`target-ownership.yaml` 在导入路径上管着它。直接改它等于绕开该检查，所以拒绝并指回 `levee target import`（在那边两者矛盾会被拒，除非 `--allow-env-conflict`，且覆盖写审计）
- **`region` 的值按机房名校验**，规则与节点申报、导入一致（首尾空白去掉，中间空白/逗号拒绝）。两处拼写不同会让同一台主机永远匹配不上节点
- **仅本地**：目前没有可改标签的 RPC，加 `--remote` 会在打开数据库之前被 `[exit=2]` 拒绝，而不是悄悄写进本地库
- 输出打印改后整行的标签集（按标签名排序，与 `target list` 的 LABELS 列同序）；`--json` 给出 `{target, port, labels, changed}`
- **边界（如实标注）**：标签编辑不写审计链（与 `target freeze/unfreeze/retire` 一致）；读-改-写之间不加锁，两个并发编辑同一行时以最后写入者为准

**示例**

```命令示例：改一台主机的标签
levee target label set db-01.prod region=dc-b role=primary
levee target label unset db-01.prod role
```

## 第7章 审计管理

### 7.1 audit verify

验证 run 的哈希链完整性。

```text
levee audit verify <run-id>
```

**参数**

| 参数 | 必填 | 说明 |
|------|------|------|
| `<run-id>` | 是 | run ID |

**说明**

- 验证通过返回退出码 0
- 验证失败返回退出码 6，逐条输出被篡改的记录：`trace` / `index` / `type`（`--json` 另含 recomputed 与 stored 两对哈希）
- 加全局 `--remote` 时由**服务端**的 store 验证（`AuditService.VerifyHashChain`），逐条 failure、`count`、`valid` 与本地完全一致；run 不存在或没有 trace 时两种模式报同一句 `verify chain: audit: no traces found for run`
- 远端结果受服务端策略约束（例如按环境可见性）：没有 `--token` 时与本地同权

**示例**

```命令示例：验证哈希链
levee audit verify run-abc123
levee --remote --server localhost:9090 audit verify run-abc123
```

### 7.2 audit export

导出 run 的审计 trace。

```text
levee audit export <run-id> [--format FORMAT]
```

**参数**

| 参数 | 必填 | 说明 |
|------|------|------|
| `<run-id>` | 是 | run ID |

**选项**

| 选项 | 默认值 | 说明 |
|------|--------|------|
| `--format` | `json` | 导出格式：json 或 csv。显式指定时覆盖配置 `audit.export_format`（D-11）；未指定时取配置值（默认 json）|

**示例**

```命令示例：导出为 JSON
levee audit export run-abc123

命令示例：导出为 CSV
levee audit export run-abc123 --format csv
```

**远程模式**

- 加全局 `--remote` 时导出**服务端**的 trace 行（与 `audit list` 同一条取数路径 `AuditService.ListAuditTraces`，按页拉全量），表头与列序与本地逐字节一致。
- `--format json` 打的是**入库原文** `detail`——也就是封链覆盖的那份 JSON——而不是控制台用的投影；线上为此单列了一个字段，两边才不会各说各话。
- 精度同 `audit list`（见 7.3）：`--format json` 的 `timestamp` 两种模式**都含亚秒**；`--format csv` 的格式本来就精确到秒，两边逐字节相同。

### 7.3 audit list

列出 run 的所有 trace 记录。

```text
levee audit list <run-id>
```

**参数**

| 参数 | 必填 | 说明 |
|------|------|------|
| `<run-id>` | 是 | run ID |

**示例**

```命令示例：列出 trace 记录
levee audit list run-abc123
```

**远程模式**

- 加全局 `--remote` 时读**服务端** trace 行（`AuditService.ListAuditTraces`）。CLI 按页拉到没有游标为止，再与本地共用同一渲染：人类表格、`--quiet` 的 ID 清单、`--json` 的行序（`timestamp, id` 升序）逐字节一致。
- 服务端按调用方的可见环境**收窄**结果，本地模式不判权。所以带策略的部署里 `--remote` 可能比本地少行——那不是丢数据，是本来看不到这个环境。
- 亚秒精度：`--json` 的 `timestamp` 两种模式**都含亚秒**。线上除了 int64 秒还单列了纳秒余数（`TraceEntry.timestamp_nanos`，即 `google.protobuf.Timestamp` 那种秒/纳秒拆分），CLI 重建行时把两者合起来，所以逐字节比较成立，脚本不必按秒对齐。

### 7.4 audit show

查看单条 trace 记录详情。

```text
levee audit show <trace-id>
```

**参数**

| 参数 | 必填 | 说明 |
|------|------|------|
| `<trace-id>` | 是 | trace 记录 ID |

**输出**

包含 ID、run_id、event、actor、detail、prev_hash、curr_hash 和 timestamp。

**示例**

```命令示例：查看 trace 详情
levee audit show trace-xyz789
```

**远程模式**

- 加全局 `--remote` 时按 ID 向服务端取这一行（`AuditService.GetAuditTrace`），再与本地共用同一渲染：人类视图、`--quiet` 的 ID、`--json` 逐字节一致。之所以要单开一个 RPC：`ListAuditTraces` 只能按 run 过滤，操作者已经把 ID 打出来了却还得遍历每个 run 才够得着这一行。
- 查无此行时两种模式给同一条错误 `trace "x" not found`，远程不会退化成 `rpc error: code = NotFound desc = …`。
- 行**存在**但落在调用方可见环境之外时，远程给的是**拒绝**（`PermissionDenied`）而不是"查无此行"——否则这条错误本身就变成了探测哪些 trace ID 存在的探针。本地模式不判权。
- `--json` 的 `timestamp` 两种模式都含亚秒（见 7.3 的说明），所以逐字节比较成立。

### 7.5 audit report

生成合规审计报告（自包含 HTML）：时间窗口内每个变更 run 的审批链、哈希链验证结论、回滚记录、trace 数，以及计划哈希与计划时的 SQL 审核结论，外加汇总块。

```text
levee audit report [--since START] [--until END] [--output FILE] [--limit N]
```

**参数**

| 参数 | 必填 | 说明 |
|------|------|------|
| `--since` | 否 | 窗口起点（含），`2026-09-01`（UTC 零点）或 RFC3339；缺省为不限 |
| `--until` | 否 | 窗口终点（不含），格式同 `--since`；缺省为现在 |
| `--output` | 否 | 报告写入此文件而非 stdout |
| `--limit` | 否 | 最多纳入的 run 数（安全上限，默认 1000） |

**校验**

- `--since` / `--until` 须为日期或 RFC3339，否则报 `invalid time`。
- `--until` 必须晚于 `--since`，否则 `--until must be after --since [exit=2]`。

**输出**

自包含 HTML（样式内联、无外部资源），可归档或直接邮件发送。每个 run 一段，其中哈希链结论由与 `audit verify` 同一个 ChainVerifier 产出。审核结论有三种如实状态：

- 计划产物里有结论 → 显示 verdict、fail/warn 条数与逐条 findings；
- 无结论 → 注明该产物早于审核门禁或不含可审核 SQL 面（无结论≠通过）；
- 有计划哈希但产物缺失或不可读 → 标红提示（漂移嫌疑）。

**示例**

```命令示例：导出 2026 年 10 月的窗口报告
levee audit report --since 2026-10-01 --until 2026-11-01 --output report.html
```

**远程模式**

- 本命令不消费 `--remote`：带上它会被 `[exit=2]` 直接拒绝（与其余不消费它的命令一致），报告始终读本地 store。

## 第8章 凭据管理

### 8.1 secret list

列出所有凭据（仅元数据）。

```text
levee secret list
```

**说明**

- 仅显示凭据元数据（ID、名称、类型、创建时间）
- 永不显示明文值

**环境变量**

| 变量 | 必填 | 说明 |
|------|------|------|
| `LEVEE_MASTER_PASSWORD` | 是 | 凭据加密主密码 |

**示例**

```命令示例：列出凭据
levee secret list
```

### 8.2 secret add

添加新凭据。

```text
levee secret add --name NAME --value VALUE [--type TYPE]
levee secret add --name NAME --value-stdin [--type TYPE]
```

**选项**

| 选项 | 默认值 | 说明 |
|------|--------|------|
| `--name` | | 凭据名称（必填） |
| `--value` | | 明文值（与 `--value-stdin` 二选一，加密存储）：传输类凭据（`ssh_key` / `ssh_password` / `winrm_password`）写 JSON 对象 `{"username":…,"password":…}`；不以 `{` 或 `[` 开头的值按裸口令接受（`api_token` 的既有约定） |
| `--value-stdin` | `false` | 从标准输入读取明文值；与 `--value` 二选一，去掉一个尾部换行，空输入会被拒绝 |
| `--type` | `ssh_password` | 凭据类型：ssh_key / ssh_password / winrm_password / api_token |

**示例**

```命令示例：从标准输入添加 SSH 密码凭据，秘密不进入进程参数
printf '%s' "$LEVEE_SECRET_JSON" | levee secret add --name prod-ssh --type ssh_password --value-stdin
```

> 真实秘密优先使用 `--value-stdin`；`--value` 为兼容旧自动化保留，但其值可能被本机进程列表或命令审计记录。`LEVEE_SECRET_JSON` 应由本地安全流程生成，不要粘贴到对话或提交到仓库。

> **形状校验**：值一旦以 `{` / `[` 开头且带 JSON 标点却解析失败，`add` / `rotate` 当场拒绝并说明原因——这是 shell 或 PowerShell 吃掉双引号的典型后果（在 PowerShell 里写 `\"username\"` 才能让双引号活到原生命令）。若放过去，它会以「空用户名」的形式在 dial 阶段才失败，那时引号证据已经没了，人会被引去找一个并不存在的口令问题。
> JSON 对象里的键名必须是 `username` / `password` / `key_path` / `key_passphrase` 之一，否则同样当场拒绝（键名拼错会静默变成裸口令，然后在 dial 阶段以空用户名失败）。

### 8.3 secret rotate

轮换凭据值。

```text
levee secret rotate --name NAME
```

**选项**

| 选项 | 默认值 | 说明 |
|------|--------|------|
| `--name` | | 凭据名称（必填） |

**说明**

- 执行后从 stdin 交互式读取新值
- 替换现有加密值为新值

**示例**

```命令示例：轮换凭据
levee secret rotate --name prod-ssh
```

### 8.4 secret revoke

吊销（删除）凭据。

```text
levee secret revoke --name NAME
```

**选项**

| 选项 | 默认值 | 说明 |
|------|--------|------|
| `--name` | | 凭据名称（必填） |

**示例**

```命令示例：吊销凭据
levee secret revoke --name prod-ssh
```

### 8.5 secret show

查看凭据元数据。

```text
levee secret show --name NAME
```

**选项**

| 选项 | 默认值 | 说明 |
|------|--------|------|
| `--name` | | 凭据名称（必填） |

**说明**

- 显示 ID、名称、类型、创建时间和轮换时间
- 永不显示明文值

**示例**

```命令示例：查看凭据元数据
levee secret show --name prod-ssh
```

## 第9章 用户与团队管理

### 9.1 user list

列出权限矩阵中的用户。

```text
levee user list
```

**示例**

```命令示例：列出用户
levee user list
```

### 9.2 user add

添加用户到权限矩阵。

```text
levee user add --name NAME --team TEAM --role ROLE
```

**选项**

| 选项 | 默认值 | 说明 |
|------|--------|------|
| `--name` | | 用户名（必填） |
| `--team` | | 团队名（必填，需在权限矩阵中存在） |
| `--role` | | 角色（必填）：admin / operator / viewer |

**示例**

```命令示例：添加用户
levee user add --name zhangsan --team infra --role operator
```

### 9.3 team list

列出权限矩阵中的团队。

```text
levee team list
```

**输出**

包含团队名称和每个团队在各环境下的权限操作列表。

**示例**

```命令示例：列出团队
levee team list
```

### 9.4 team add

添加团队并分配环境权限。

```text
levee team add --name NAME --env ENV
```

**选项**

| 选项 | 默认值 | 说明 |
|------|--------|------|
| `--name` | | 团队名（必填） |
| `--env` | | 环境名（必填） |

**说明**

- 新团队默认获得 plan、apply、view 三项操作权限
- 如团队已存在，则为其追加新环境的权限

**示例**

```命令示例：添加团队
levee team add --name infra --env production
```

## 第10章 系统管理

### 10.1 system version

打印版本信息。加 `--remote` 时报**服务端**的构建信息（`GetVersion`），不加时报本二进制的。

```text
levee system version
```

**输出**

包含版本号、构建时间、commit hash 和 Go 工具链版本。

**示例**

```命令示例：查看版本
levee system version

命令示例：查看 server 跑的是哪个构建
levee --remote --server localhost:9090 system version
```

### 10.2 system status

查看系统状态。**本地模式与远程模式回答的不是同一个问题**：本地报“这台机器的配置指向哪个库、库是否可达”，远程报“server 进程本身是否健康”。

```text
levee system status [--remote --server <addr>]
```

**本地输出**

包含版本号、配置文件路径，以及**本机这一份配置所指向的那个数据库**的连接状态：`db_driver`（`sqlite` / `postgres`）、`db_location`（SQLite 是文件路径，PostgreSQL 是 `postgres@host:port/db` 的脱敏端点）、`db_status`（`ok` / `unreachable`），SQLite 形态下另附历史字段 `db_path`。

`db_path` 在 PostgreSQL 部署下**不输出**：一个名叫 path 的键偶尔装着连接串，比少一个键更糟——探活打的是哪个库，运维必须能从字段名读出来，而不是靠猜当前驱动。同理 `db_location` 永不含凭据。

**远程输出（`--remote`）**

只报服务端 `GetStatus` 真正携带的运行事实：`mode`（`remote`）、`server`、`version`（服务端构建）、`status`（`healthy` / `degraded` / `unhealthy`）、`active_runs`、`paused_runs`、`uptime_seconds`、`store_type`、`warnings`，外加 `local_only` 数组列出远程不报的本地字段。

`config_path`、`db_status`、`db_driver`、`db_location`、`db_path` **在远程模式下不出现**，这是刻意的：`GetStatus` 只做认证、**不做策略判定**（REST `/system/status` 同样如此；配置了 token 时仍要求 Bearer，但任何通过认证的调用方都能读到完整响应），而配置路径与数据库端点是部署拓扑；同一类数据在 `GetConfig` 里是 `ActionAdmin` 门禁的。把它们加进 `GetStatus`，等于让每次监控抓取都顺带做一次拓扑发现。需要看服务端配置时走 `levee system config get <key>`（带 admin 凭据）。

`--quiet` 在本地打印 `db_status`（`ok` / `unreachable`），在远程打印服务端 `status`（`healthy` / `degraded` / `unhealthy`）；两者语义不同，脚本不要混用。

**示例**

```bash
levee system status
levee system status --remote --server levee.internal:9090
```

### 10.3 system config get

获取配置值。

```text
levee system config get <key>
```

**参数**

| 参数 | 必填 | 说明 |
|------|------|------|
| `<key>` | 是 | 配置键路径（点分格式） |

**可查询的配置键**

| 键 | 说明 |
|----|------|
| `server.data_dir` | 数据目录 |
| `server.log_level` | 日志级别（旧别名；`log.level` 未设置时生效） |
| `server.log_format` | 日志格式（旧别名；`log.format` 未设置时生效） |
| `database.driver` | 数据库驱动（`sqlite` / `postgres`） |
| `database.path` | 数据库文件路径（sqlite） |
| `database.dsn` | PostgreSQL 端点，**以 `postgres@host:port/db` 的脱敏形态返回** |
| `database.max_open_conns` | 最大打开连接数 |
| `database.max_idle_conns` | 最大空闲连接数 |
| `log.level` | 日志级别（生效） |
| `log.format` | 日志格式（生效） |
| `log.output` | 日志输出（生效） |
| `permission.default_team` | 默认团队 |
| `permission.default_env` | 默认环境 |

`database.dsn` 可以查询，但返回的是脱敏端点 `postgres@host:port/db` 而不是原始连接串：
DSN 含口令，而本命令的输出会落在终端与滚动缓冲里。要问的是"这份 profile 指向哪台库"，
脱敏形态已经回答；需要口令本身请直接看自己的配置文件。

**示例**

```命令示例：获取配置值
levee system config get database.path
```

### 10.4 system config set

设置配置值。

```text
levee system config set <key> <value>
```

**参数**

| 参数 | 必填 | 说明 |
|------|------|------|
| `<key>` | 是 | 配置键路径 |
| `<value>` | 是 | 配置值 |

**可设置的配置键**

| 键 | 说明 |
|----|------|
| `server.log_level` | 日志级别（旧别名） |
| `server.log_format` | 日志格式（旧别名） |
| `log.level` | 日志级别 |
| `log.format` | 日志格式 |
| `log.output` | 日志输出 |

**说明**

- 变更写入当前激活的配置文件
- 未指定配置文件时写入 `~/.levee/config.yaml`
- 这五个键**真的生效**：进程启动时 logger 按 `log.level` / `log.format` / `log.output` 配置。
  `server.log_*` 是旧别名，仅在对应的 `log.*` 未显式设置时生效；两者都设置且不一致时以 `log.*` 为准。
- `log.output` 可取 `stdout` / `stderr` / `<文件路径>`；文件按追加模式打开，**不做轮转**。

**示例**

```命令示例：设置日志级别
levee system config set log.level debug
```

### 10.5 system doctor

运行诊断检查。

```text
levee system doctor
```

**检查项**

| 检查项 | 说明 |
|--------|------|
| config | 配置文件是否可加载 |
| database | 数据库是否可达 |
| permission_matrix | 权限矩阵是否可加载 |

**输出**

- 整体状态：`healthy` 或 `unhealthy`
- 每项检查状态：`OK` / `FAIL` / `SKIP`

**示例**

```命令示例：运行诊断
levee system doctor
```

## 第11章 version

打印 LEVEE 版本信息（根命令级别）。

```text
levee version
```

**说明**

与 `levee system version` 功能相同，提供便捷的顶层访问。输出包含版本号、构建时间、commit hash 和 Go 工具链版本。加 `--json` 输出结构化 JSON；加 `--remote` 报服务端的构建。

**示例**

```命令示例：查看版本
levee version

命令示例：JSON 格式输出
levee version --json

命令示例：查看 server 跑的是哪个构建
levee --remote --server localhost:9090 version
```

## 第12章 compile — 编译 workflow

对 LEVEELang workflow 文件执行编译期类型检查与 IR 生成。

### 12.1 compile

```text
levee compile <file> [--strict|--lenient] [--ir] [--check-only]
```

**参数**

| 参数 | 必填 | 说明 |
|------|------|------|
| `<file>` | 是 | LEVEELang YAML workflow 文件路径 |

**选项**

| 选项 | 默认值 | 说明 |
|------|--------|------|
| `--strict` | `true` | 严格模式：类型错误致命（默认） |
| `--lenient` | `false` | 宽松模式：类型错误降级为警告，仍生成 IR |
| `--ir` | `false` | 将 IR 以 JSON 文档输出到 stdout |
| `--check-only` | `false` | 仅类型检查，不生成 IR |

**说明**

- 执行流程：解析 YAML → 结构校验 → 类型检查 →（可选）IR 生成
- `--lenient` 优先于 `--strict`：两者同时设置时按宽松模式处理
- 所有错误附带源文件 + 行 + 列信息，多错误合并为单次报告
- **编译期提示（advisory）不参与判定**：目录表里判为 `CompileWarning` 的条件（缺 `window` / 缺 `approval` / 缺 `batches`、percent 首批超过 5%）逐条打到 **stderr**，人类可读摘要与 `--json` 输出以 `advisories=N` 给出条数。它们是"这份文档跑在哪些缺省上"的告知，不是拒绝——严格模式下也不会因提示而失败，退出码只由校验与类型检查决定。stdout 上只有文档（IR / 摘要 / 信封），永远不会混进提示文字。

**示例**

```命令示例：编译并类型检查
levee compile deploy.yml

命令示例：宽松模式并输出 IR
levee compile deploy.yml --lenient --ir

命令示例：仅类型检查
levee compile deploy.yml --check-only
```

## 第13章 calendar — 变更日历管理

管理变更窗口与冻结期，支持 cron 重复规则与冲突检测。

### 13.1 calendar list

列出所有变更窗口与冻结期。

```text
levee calendar list [--limit N]
```

**选项**

| 选项 | 默认值 | 说明 |
|------|--------|------|
| `--limit` | `0` | 最大返回数量（0 表示全部） |

**示例**

```命令示例：列出所有变更窗口
levee calendar list
```

### 13.2 calendar show

查看单个变更窗口详情。

```text
levee calendar show <id>
```

**参数**

| 参数 | 必填 | 说明 |
|------|------|------|
| `<id>` | 是 | 变更窗口 ID |

**示例**

```命令示例：查看变更窗口详情
levee calendar show win-001
```

### 13.3 calendar create

创建变更窗口或冻结期。

```text
levee calendar create --name <n> --start <t> --end <t> --targets <labels> [--frozen] [--cron <expr>] [--repeat <hint>]
```

**选项**

| 选项 | 默认值 | 说明 |
|------|--------|------|
| `--name` | | 窗口名称（必填） |
| `--start` | | 起始时间，RFC3339 格式（必填，如 `2026-08-16T10:00:00Z`） |
| `--end` | | 结束时间，RFC3339 格式（必填） |
| `--targets` | | 逗号分隔的目标标签列表（必填） |
| `--frozen` | `false` | 标记为冻结期 |
| `--cron` | | 5 字段 cron 重复规则（如 `0 2 * * *`） |
| `--repeat` | | 人类可读的重复提示（如 `weekly`） |

**示例**

```命令示例：创建变更窗口
levee calendar create --name "发版窗口" --start 2026-08-16T10:00:00Z --end 2026-08-16T12:00:00Z --targets web,batch

命令示例：创建冻结期并设置 cron 重复
levee calendar create --name "月末冻结" --start 2026-08-31T00:00:00Z --end 2026-08-31T23:59:59Z --targets prod --frozen --cron "0 0 1 * *"
```

**说明**

- 冻结期是**执行期门禁**，不只是台账：`levee plan` 与 apply 执行前各判一次，命中即拒绝
  （gRPC 侧为 `FailedPrecondition`），且被拒的 plan 不留任何产物。规范口径见
  `leveelang-spec.md` §4.2b。
- `--targets` 的匹配词汇表：主机名 / 清单分组名 / 标签 `key=value` / 标签裸 `value`
  四种写法都能命中（示例里的 `web`、`prod` 属于裸 `value`）。裸标签名（如 `env`）
  **不会**命中——每台主机都有 `env`，接受它等于一条命令冻结整个机群。
- 绕过冻结的唯一途径是 workflow 自己声明 `approval.level: emergency`；risk 分数抬上来的
  派生 emergency 档位不构成授权。回滚永不被冻结期阻断（失败的前向变更必须可撤销）。
- `--frozen` 创建成功后，stderr 会打印一行 `notice: freeze <id> recorded in <driver> <库位置>`：
  服务端必须读同一个数据库才会生效。库位置由配置决定且只有一处（`database.driver` +
  `database.path`/`database.dsn`，见 `docs/deployment.md`），所有 CLI 命令、未加
  `--cluster` 的 `serve`、`system status`/`doctor` 与本命令都走同一个取库函数，因此
  "这条命令连本机、那条连服务端"不可能发生。`driver: sqlite` 时通知会额外警告
  "这是本地文件，跑在 PostgreSQL 上的服务端看不到"——要把冻结期落到集群共享库，就把
  运维侧的 `--config` 指到 `database.driver: postgres` 那份配置。PostgreSQL 端点一律以
  `postgres@host:port/db` 的脱敏形态打印，不打印凭据。

### 13.4 calendar update

更新变更窗口。仅设置的标志生效，未设置标志保留原值。

```text
levee calendar update <id> [--name <n>] [--start <t>] [--end <t>] [--targets <labels>] [--frozen] [--cron <expr>] [--repeat <hint>]
```

**参数**

| 参数 | 必填 | 说明 |
|------|------|------|
| `<id>` | 是 | 变更窗口 ID |

**示例**

```命令示例：更新窗口名称
levee calendar update win-001 --name "扩展发版窗口"
```

### 13.5 calendar delete

删除变更窗口或冻结期。

```text
levee calendar delete <id>
```

**参数**

| 参数 | 必填 | 说明 |
|------|------|------|
| `<id>` | 是 | 变更窗口 ID |

**示例**

```命令示例：删除变更窗口
levee calendar delete win-001
```

### 13.6 calendar check

检查目标集当前是否处于冻结期，并列出覆盖该目标集的活动变更窗口。

```text
levee calendar check --targets <labels>
```

**选项**

| 选项 | 默认值 | 说明 |
|------|--------|------|
| `--targets` | | 逗号分隔的目标标签列表（必填） |

**示例**

```命令示例：检查目标集冻结状态
levee calendar check --targets web,batch
```

## 第14章 kms — KMS 管理

查看与测试外部密钥管理系统（HashiCorp Vault、AWS KMS）集成状态。

### 14.1 kms status

显示所有已注册 KMS Provider 的健康与可达性。

```text
levee kms status
```

**说明**

- 未配置任何 Provider 时，报告本地 CredentialStore（AES-256-GCM）正在使用
- 输出包含每个 Provider 的健康状态、默认 Provider 与本地降级开关

**示例**

```命令示例：查看 KMS Provider 状态
levee kms status
```

### 14.2 kms config

显示 KMS 配置：启用的 Provider 列表、默认 Provider、路由表与本地降级开关。

```text
levee kms config
```

**示例**

```命令示例：查看 KMS 配置
levee kms config
```

### 14.3 kms test

对每个已注册 Provider 执行连通性测试（HealthCheck），可选执行完整 GetSecret 往返。

```text
levee kms test [--name <credential-name>]
```

**选项**

| 选项 | 默认值 | 说明 |
|------|--------|------|
| `--name` | | 凭据名称，提供时对每个健康 Provider 执行完整 GetSecret 往返测试 |

**说明**

- GetSecret 往返成功后立即清零明文，永不打印明文值

**示例**

```命令示例：测试 KMS 连通性
levee kms test

命令示例：测试指定凭据的完整往返
levee kms test --name prod-ssh
```

## 第15章 rbac — RBAC 管理

管理角色继承树、细粒度权限策略与权限检查。

### 15.1 rbac role list

列出所有角色及其父级继承关系。

```text
levee rbac role list
```

**示例**

```命令示例：列出角色
levee rbac role list
```

### 15.2 rbac role add

添加角色，可选指定父级以建立继承。

```text
levee rbac role add --name <role> [--parent <parent-role>]
```

**选项**

| 选项 | 默认值 | 说明 |
|------|--------|------|
| `--name` | | 角色名称（必填） |
| `--parent` | | 父级角色名（可选，用于继承） |

**示例**

```命令示例：添加角色并继承
levee rbac role add --name operator --parent viewer
```

### 15.3 rbac role remove

从继承树中移除角色。

```text
levee rbac role remove --name <role>
```

**选项**

| 选项 | 默认值 | 说明 |
|------|--------|------|
| `--name` | | 要移除的角色名称（必填） |

**示例**

```命令示例：移除角色
levee rbac role remove --name operator
```

### 15.4 rbac policy list

列出所有权限策略。

```text
levee rbac policy list
```

**示例**

```命令示例：列出策略
levee rbac policy list
```

### 15.5 rbac policy add

添加 `Resource × Action × Condition` 权限策略。

```text
levee rbac policy add --id <id> --resource <pattern> --action <action> [--effect allow|deny] [--condition <label-expr>] [--description <text>]
```

**选项**

| 选项 | 默认值 | 说明 |
|------|--------|------|
| `--id` | | 策略 ID（必填） |
| `--effect` | `allow` | 效果：`allow` 或 `deny` |
| `--resource` | | 资源模式（必填） |
| `--action` | | 动作（必填） |
| `--condition` | | 标签条件表达式（可选） |
| `--description` | | 人类可读描述 |

**示例**

```命令示例：添加允许策略
levee rbac policy add --id p001 --resource "change:*" --action apply --effect allow --description "允许应用变更"
```

### 15.6 rbac policy remove

按 ID 移除策略。

```text
levee rbac policy remove --id <id>
```

**选项**

| 选项 | 默认值 | 说明 |
|------|--------|------|
| `--id` | | 要移除的策略 ID（必填） |

**示例**

```命令示例：移除策略
levee rbac policy remove --id p001
```

### 15.7 rbac check

检查用户是否可对资源执行指定动作（支持 ABAC 标签）。

```text
levee rbac check --user <u> --action <a> --resource <r> [--label key=value]... [--verbose]
```

**选项**

| 选项 | 默认值 | 说明 |
|------|--------|------|
| `--user` | | 主体 / 用户（必填） |
| `--action` | | 动作（必填） |
| `--resource` | | 资源（必填） |
| `--label` | | 资源标签，`key=value` 格式，可重复 |
| `--verbose` | `false` | 显示详细判定解释 |

**示例**

```命令示例：权限检查
levee rbac check --user zhangsan --action apply --resource change:run-001

命令示例：带标签的 ABAC 检查
levee rbac check --user zhangsan --action apply --resource change:run-001 --label env=production --verbose
```

### 15.8 rbac tree

显示角色继承树。

```text
levee rbac tree
```

**示例**

```命令示例：显示角色继承树
levee rbac tree
```

## 第16章 plugin — 插件管理

管理 LEVEE 插件注册表（安装/启停/移除/查询，含签名验证与沙箱配置）。

> **执行面（如实声明，2026-10-27 第四次分型：四类全接）**：**notifier 类型已接入 serve**——
> 注册表里每个启用状态的通知插件，在 serve 启动时装配进通知管理器，成为与
> `notify.webhook` 并列的投递渠道（run 生命周期、漂移告警、回滚评级走同一路
> 由）；插件二进制缺失或记录不可用时**拒绝启动并点名**（与 webhook 的
> enabled-却不可用同规则），逃生门是 `levee plugin disable <名>`。
> **gate 类型已接入引擎门禁体系**——workflow 声明 `plugin: {name: xxx}`
> 门禁，计划期校验插件注册表（无 resolver 时拒绝计划）、执行期起插件子进程
> 判 verdict（init 交配置 → check 交参数 → close），plan hash 纳入插件名。
> **module 类型已接入执行器**——serve 启动时把注册表里每个启用状态的模块插件
> 注册进进程级 executor（meta 握手声明动作表与幂等性），workflow step 的
> `module:` 写插件名即分发（init 交配置 → validate 交动作与参数 → execute →
> close），模块结果为 `executor.ModuleOutput`（exit_code/stdout/stderr/
> changed/duration）。模块**自持传输**：插件模块声明 channel-free，宿主不为它
> 拨 SSH/WinRM 会话，target 只作为寻址数据传入。**两条边界**：①插件名不得
> 与内建模块同名（同名**拒绝启动**，不做静默覆盖）；②插件模块不在编译期
> 「固有不可逆」词表（`internal/dsl/inherent_irreversible.go` 是静态表），
> **破坏型插件动作须由 workflow 作者显式声明 `irreversible: true`**，否则不会
> 触发不可逆级别的审批要求。
> **channel 类型已接入通道注册表**——serve 启动时把注册表里每个启用状态的
> 通道插件注册进 `channel.DefaultRegistry()`，**插件名就是可拨的
> `channel_type`**：inventory 里写 `channel_type: <插件名>` 的 target 经它
> 拨号，不再需要重新编译 LEVEE。会话是**常驻子进程**（`internal/plugin/
> session.go`）：connect 一次（进程启动 → init 交配置 → connect 交
> host/port/type + 凭据**引用名**）、exec/collect/upload 多次、disconnect/
> close 收尾；请求串行化（一次一条管道），请求被取消 = 会话判死重拨，不再
> 复用失序的流。
> **明文凭据永不过管道**——插件只拿 `credential_ref` 名字，密钥走插件自己
> 的安装期 `config.yaml`（与 `channel-plugins.md` 的"凭据零泄露"同规）。
> **传输帧上限**：upload/collect 的载荷在 JSON 行帧里走 base64，**每笔
> ≤512 KiB**——宿主在发送/解码前拒绝越界（不会撕坏流）；**插件必须把自己的
> 行读取器配到 1 MiB**（协议行帧，示例都配了），否则真传输帧会掐断它自己的
> 连接。更大的文件要么分块、要么用内建传输。
> **三条边界**：①插件名撞已注册类型（ssh/winrm/local…）**拒绝启动**；
> ②单帧 512 KiB 之上的文件传输不可用（分块或内建传输）；③会话在 serve
> 进程内池化（同一插件 + host + port + type + 凭据指纹 跨 run 复用，边界见
> `channel-plugins.md` §8；一次性 CLI 进程无池）。
> `plugin test`（16.7）对任意插件提供最小真执行（活的协议握手）。
> **编译期通道插件**（写 Go 代码实现 `channel.ChannelFactory` 并注册，
> 见 [`channel-plugins.md`](channel-plugins.md)）仍是把传输编进二进制的方式，
> 与运行期通道插件并存，差别见该文档第 7 节。

### 16.1 plugin list

列出已注册的所有插件，按名称排序。

```text
levee plugin list
```

**示例**

```命令示例：列出插件
levee plugin list
```

### 16.2 plugin install

从目录或二进制路径安装插件。

```text
levee plugin install <path> [--verify-signature]
```

**参数**

| 参数 | 必填 | 说明 |
|------|------|------|
| `<path>` | 是 | 插件目录或二进制路径（读取同目录 `plugin.yaml` 清单） |

**选项**

| 选项 | 默认值 | 说明 |
|------|--------|------|
| `--verify-signature` | `false` | 安装与启用时校验二进制 SHA-256 签名 |

**示例**

```命令示例：安装插件
levee plugin install ./plugins/http-probe

命令示例：安装并校验签名
levee plugin install ./plugins/http-probe --verify-signature
```

### 16.3 plugin enable

启用插件：启动子进程并标记为 enabled。

```text
levee plugin enable <name>
```

**参数**

| 参数 | 必填 | 说明 |
|------|------|------|
| `<name>` | 是 | 插件名称 |

**示例**

```命令示例：启用插件
levee plugin enable http-probe
```

### 16.4 plugin disable

禁用插件：停止子进程并标记为 disabled。

```text
levee plugin disable <name>
```

**参数**

| 参数 | 必填 | 说明 |
|------|------|------|
| `<name>` | 是 | 插件名称 |

**示例**

```命令示例：禁用插件
levee plugin disable http-probe
```

### 16.5 plugin remove

从注册表移除插件。若插件处于启用状态则先禁用。

```text
levee plugin remove <name>
```

**参数**

| 参数 | 必填 | 说明 |
|------|------|------|
| `<name>` | 是 | 插件名称 |

**示例**

```命令示例：移除插件
levee plugin remove http-probe
```

### 16.6 plugin info

显示插件在注册表中的完整记录。

```text
levee plugin info <name>
```

**参数**

| 参数 | 必填 | 说明 |
|------|------|------|
| `<name>` | 是 | 插件名称 |

**模块插件的动作声明**

`type: module` 的记录额外携带 manifest 的两张动作表（`--json` 下为
`destructive_actions` / `reversible_actions`，人类可读输出为同名两行）；其余
三种类型（gate/channel/notifier）没有可被步骤引用的动作，因此**不输出**这两项，
以免"空白"被误读成"声明了没有破坏性动作"。这些字段只来自注册表：`info` **不执行**
插件二进制，所以在插件文件已被移除的机器上照样能读到治理声明。

两行都没点名的动作，计划期按**不可逆**处理（fail-closed）；`info` 会紧接着说明
这一点，并指向 `plugin test` 去看具体是哪几个动词——manifest 单独回答不了，
需要握手的动作清单。

**示例**

```命令示例：查看插件详情
levee plugin info http-probe
```

### 16.7 plugin test

对**已启用**的插件做一次活的协议握手：执行插件二进制、经 stdin/stdout 的
JSON 行协议发送 `meta`（身份）与 `close` 请求、报告插件应答与往返耗时。这
是最小的**真执行**——证明注册表路径可解析、二进制可运行、插件按协议应答；
超时 10 秒，未启用/未应答/应答非协议均显式报错。

`type: module` 的插件额外做一次**分类核对**：把握手声明的动词清单与 manifest
的两张动作表对齐，输出三行——`destructive` / `reversible` / `unclassified (judged
irreversible at plan time)`（`--json` 下在 `data.classification`）。未分类那一行
即使为空也打印 `(none)`：运维要的正是"有没有"这一句。核对不过会**直接报错**，
与 `serve` 装配该模块时的拒绝一致——幻影动作（manifest 点了握手不提供的动词）
与自相矛盾（同一动词进两张表）都不会被"测试通过"掩盖。

```text
levee plugin test <name>
```

**示例**

```命令示例：握手测试
levee plugin test http-probe
```

## 第17章 chatops — ChatOps 机器人

飞书 / 钉钉 / Slack 机器人管理，支持交互卡片消息与一键审批。

### 17.1 chatops start

启动指定平台的机器人，开始监听 LEVEE 事件并向 IM 群推送卡片消息。

```text
levee chatops start --platform <p> [--config <c>] [--timeout <d>]
```

**选项**

| 选项 | 短选项 | 默认值 | 说明 |
|------|--------|--------|------|
| `--platform` | | `feishu` | 平台：`feishu`（`lark`）/ `dingtalk`（`dingding`、`dd`）/ `slack` |
| `--config` | `-c` | | 机器人配置文件路径（JSON） |
| `--timeout` | | `0` | 运行时长；`0` 表示持续运行直到收到信号 |

**示例**

```命令示例：启动飞书机器人
levee chatops start --platform feishu --config bot.json

命令示例：运行 60 秒后退出
levee chatops start --platform slack --config bot.json --timeout 60s
```

### 17.2 chatops send

通过指定平台的机器人向目标 channel 发送一条文本消息。

```text
levee chatops send --platform <p> [--config <c>] --channel <c> --message <m>
```

**选项**

| 选项 | 短选项 | 默认值 | 说明 |
|------|--------|--------|------|
| `--platform` | | `feishu` | 平台：`feishu`（`lark`）/ `dingtalk`（`dingding`、`dd`）/ `slack` |
| `--config` | `-c` | | 机器人配置文件路径（JSON） |
| `--channel` | `-C` | | 目标 channel / 群 ID |
| `--message` | `-m` | | 消息内容 |

**示例**

```命令示例：发送消息
levee chatops send --platform feishu --config bot.json --channel oc_123 --message "变更 run-001 已完成"
```

### 17.3 chatops approve

通过 ChatOps 触发审批通过，复用 approval 服务。

```text
levee chatops approve [--platform <p>] [--config <c>] --id <change-id>
```

**选项**

| 选项 | 短选项 | 默认值 | 说明 |
|------|--------|--------|------|
| `--platform` | `-p` | `feishu` | 平台：`feishu`（`lark`）/ `dingtalk`（`dingding`、`dd`）/ `slack` |
| `--config` | `-c` | | 机器人配置文件路径（JSON，可选） |
| `--id` | | | 变更 ID（等价于位置参数） |

**示例**

```命令示例：通过 ChatOps 审批通过
levee chatops approve --id run-abc123
```

### 17.4 chatops reject

通过 ChatOps 触发审批驳回，需提供驳回原因。

```text
levee chatops reject [--platform <p>] [--config <c>] --id <change-id> --reason <r>
```

**选项**

| 选项 | 短选项 | 默认值 | 说明 |
|------|--------|--------|------|
| `--platform` | `-p` | `feishu` | 平台：`feishu`（`lark`）/ `dingtalk`（`dingding`、`dd`）/ `slack` |
| `--config` | `-c` | | 机器人配置文件路径（JSON，可选） |
| `--id` | | | 变更 ID（等价于位置参数） |
| `--reason` | `-r` | | 驳回原因（必填） |

**示例**

```命令示例：通过 ChatOps 驳回
levee chatops reject --id run-abc123 --reason "变更窗口已关闭"
```

## 第18章 web — Web UI 服务

提供 LEVEE Web UI（Vue 3 SPA）HTTP 服务。

### 18.1 web

```text
levee web [--port <p>] [--addr <a>] [--api <url>] [--dev] [--dev-server <url>]
```

**选项**

| 选项 | 默认值 | 说明 |
|------|--------|------|
| `--port` | `8080` | HTTP 监听端口 |
| `--addr` | | HTTP 监听地址（覆盖 `--port`，如 `0.0.0.0:8080`） |
| `--api` | | gRPC-gateway 后端 URL，用于 `/api/*` 代理（空 = 不代理） |
| `--dev` | `false` | 开发模式：代理到 Vite dev server |
| `--dev-server` | `http://localhost:5173` | Vite dev server URL（仅 dev 模式） |

**说明**

- 生产模式直接服务 go:embed 嵌入的静态资源
- 开发模式（`--dev`）将非 API 请求代理到 Vite dev server 以支持热更新
- 使用 `--api` 将 `/api/*` 代理到独立运行的 gRPC-gateway 后端

**示例**

```命令示例：启动 Web UI（默认 8080 端口）
levee web

命令示例：指定端口并代理到后端
levee web --addr :8081 --api http://localhost:8080

命令示例：开发模式
levee web --dev
```

## 第19章 serve — gRPC 服务

在当前进程运行 LEVEE gRPC 服务器，暴露全部五个服务（Change / Template / Target / Audit / System）。

### 19.1 serve

```text
levee serve [--addr <a>] [--http-addr <a>] [--tls-cert <c>] [--tls-key <k>] [--tls-reload-interval <d>] [--http-client-ca <pem>] [--http-client-trust-domain <d>] [--token <t>]
           [--auth-token name=secret]... [--metrics-public] [--cors-origin <o>]...
           [--cluster --pg-dsn <dsn> --node-id <id> --node-addr <addr> --node-role <r>] [--insecure]
```

**选项**

| 选项 | 默认值 | 说明 |
|------|--------|------|
| `--addr` | `:9090` | 监听地址 |
| `--http-addr` | `:8080` | REST 网关监听地址 |
| `--tls-cert` | | TLS 证书路径（可选，省略则明文） |
| `--tls-key` | | TLS 私钥路径（可选） |
| `--tls-reload-interval` | `0` | 轮询 `--tls-cert/--tls-key` 与 `--http-client-ca`，在不关闭监听器的情况下原子替换服务端证书与客户端 CA bundle 的间隔；`<=0` 关闭（仅重启加载）。加载失败保留旧证书/旧信任集；服务端证书 expiry 以 `levee_tls_cert_expiry_timestamp_seconds` 暴露 |
| `--http-client-ca` | | REST gateway 客户端证书 CA bundle（可选；设置后 `--http-addr` 以 `--tls-cert/--tls-key` 提供 HTTPS，并校验客户端证书。AI proposal intake 可用 URI SAN `spiffe://<trust-domain>/tenant/<id>/service/opsmesh` 认证，无证书请求仍走原有 Bearer/JWT 路径；非 intake API 仍需 Bearer token，证书模式只作补充） |
| `--http-client-trust-domain` | `levee` | 客户端证书 URI SAN 必须匹配的 SPIFFE trust domain（与 `--http-client-ca` 配合）；签发/轮换流程见 `docs/runbooks/mtls-certificate-issuance-rotation.md` |
| `--token` | | 要求客户端提供的 Bearer token（见下方安全门禁；可用 `LEVEE_TOKEN` 环境变量代替） |
| `--auth-token` | | 命名 Bearer token，格式 `name=secret`，可重复传入；`name` 成为认证后的操作主体（见下方多令牌身份） |
| `--metrics-public` | `false` | 允许未鉴权访问 `/metrics`（默认：启用任一 token 后 `/metrics` 也要求 Bearer 鉴权） |
| `--cors-origin` | 空（拒绝跨域） | REST 网关允许的 CORS 来源，可重复传入多个；传 `*` 表示允许所有来源 |
| `--rate-limit` | `200` | REST 网关与 gRPC 原生端口全局限流（req/s，令牌桶）；传负数关闭限流 |
| `--rate-burst` | `400` | 令牌桶突发容量 |
| `--cluster` | `false` | 启用集群模式（PostgreSQL 存储 + 集群协同，见下方说明） |
| `--pg-dsn` | | PostgreSQL DSN（`--cluster` 时必填；只给本旗标而不给 `--cluster` 会拒绝启动，见下方"单节点 PostgreSQL"） |
| `--node-id` | | 集群节点 ID（`--cluster` 时必填） |
| `--node-addr` | | 集群节点地址（`--cluster` 时必填） |
| `--node-role` | `worker` | 集群节点角色：`master` / `worker` |
| `--node-capabilities` | 空（不声明） | 本节点声明能执行哪些模块（逗号分隔或重复传入，如 `shell,pkg`），写入 `cluster_nodes.capabilities`；`--cluster` 未启用时给出会拒绝启动。**模块名派发不筛选**；跨机房放置走 `--node-regions`，见下方"节点能力申报" |
| `--node-regions` | 空（不声明） | 本节点能到达的机房（逗号分隔，如 `dc-north,dc-south`），以保留 token `region=<名>` 写进同一列 `cluster_nodes.capabilities`。仅当 run 的目标在 inventory 里带 `region` 标签时才约束派发；`--cluster` 未启用时给出会拒绝启动 |
| `--insecure` | false | 显式接受无鉴权风险，仅供本地开发 |

**说明**

- 安全门禁：未配置任何 token（`--token` / `LEVEE_TOKEN` / `--auth-token`）且未显式指定 `--insecure` 时，服务拒绝启动，避免生产环境意外暴露无鉴权 API
- 设置 `--token` 后 gRPC 与 REST 网关均要求匹配的 Bearer token
- **多令牌身份**：`--auth-token name=secret` 可重复传入，每个命名令牌映射到一个主体；命名令牌认证后，其主体注入请求上下文并**优先于**客户端自报的 `X-Acting-As`，使审计归属为“被证明的身份”。`--token` 单令牌行为完全向后兼容（不注入主体）
- **/metrics 鉴权**：启用任一 token 后，`/metrics` 默认同样要求 Bearer 鉴权；无法携带凭据的采集器可用 `--metrics-public` 显式放开
- **AI 引擎装配**：`serve` 启动时装配真实诊断引擎（日志采集/分析 + 健康探针，本地执行器）与对话引擎（内置推荐引擎），`Diagnose` / `SendMessage` RPC 可直接使用；完整告警网关仍用独立的 `levee alert serve`
- **集群模式**：集群协同覆盖共享 PostgreSQL 存储（数据一致性）、持久化成员注册（`cluster_nodes` 表心跳 + stale 检测，leader 按确定性策略收敛）、租约式分布式锁（`cluster_locks` 表，过期租约自动可被抢占，带单调 fence token）与跨节点任务调度（leader 的 dispatch 循环把 `approved` 的 run 派给负载最低的活跃 worker，需 `--engine-enabled`）；在途变更**不会由他端续跑**——执行者崩溃时 takeover 把该 run 结算为 `interrupted` 并留审计，恢复靠人重试（设计取舍）；`--cluster` 启动时会输出边界说明
- **节点能力申报**：`--node-capabilities shell,pkg` 把本节点声明能执行哪些模块，写进 `cluster_nodes.capabilities`（启动日志会打出规范化后的结果，因为那是操作员唯一能看到"申报到底落没落库"的地方）。语义三条：① **每次 join 都刷新**——声明属于这个节点、由这个节点此刻说出，重启时不再声明即清空（与 `agents` 表自 v8 起同一条契约）；② 可用 `GET /system/cluster-status?capability=<name>` 查"哪些节点声明了它"，匹配规则只有一个 owner（`internal/capability`），控制台的筛选框把问题转给服务端而不是自己在浏览器里解析一遍；③ **模块名派发不筛选**：`internal/dispatch` 按负载挑最闲的**合格** worker；模块名不参与"合格"的判定，声明什么都不改变工作落在谁身上。这一条是刻意的——在 run 还没有"我需要哪种能力"的声明之前按模块名过滤领取，会让一个拼错的声明把变更永久卡在 pending，比"节点尝试执行它没有的模块并如实报错"更糟。
- **跨机房放置（`region=` 是唯一例外）**：`--node-regions dc-north,dc-south` 把机房声明为保留 token 写进同一列；目标机在 inventory 里带 `region` 标签时，派发只把该 run 交给**声明覆盖了该 run 全部所需机房**的节点。三条判据：① run 的目标里**任何一个**带 `region` 标签即启用该约束（全部不带＝与引入本能力前逐字节相同，仍按负载放置）；② 部分带、部分不带（或目标行已从 inventory 删除）＝拒绝派发并报 `region_unresolved`，不做猜测；③ run 是整条交给一个节点的，所以跨两个机房的一次变更需要**某个节点同时声明这两个机房**，否则报 `no_single_node_spans_regions`，而不是拆分或就近近似。无合格节点时报 `no_eligible_node`；plan 不可解码时报 `plan_unreadable`。四种拒绝都**不静默降级**：run 留在 `approved`、`levee_dispatched_runs_total{result="unplaceable"}` 计数、leader 日志**只在结论变化时**打一行、`levee cluster status` 列出每条卡的 run 及原因。空名与纯空白名拒绝启动；`--node-capabilities` 在没有 `--cluster` 时也拒绝启动（没有注册表可写，静默丢弃会让人以为申报成功了）
- **单节点 PostgreSQL**：不加 `--cluster` 时，服务端连哪个库由配置决定（`database.driver: postgres` + `database.dsn`），与所有 CLI 命令同一处取库决策，因此 `levee calendar freeze` 可以写进服务端真正读的那张表；口径与三条启动期硬约束见 `docs/deployment.md` 的变更日历一节。只给 `--pg-dsn` 而不给 `--cluster` 会拒绝启动而不是退回本机文件——未启协调（无成员、无租约、无 fencing）的进程连集群共享库，比连错库更危险
- CORS 默认拒绝所有跨域请求；同源请求不受影响；需要跨域时用 `--cors-origin` 白名单
- 限流触发时返回 HTTP 429 并附带 `Retry-After`
- 每个 REST 响应携带 `X-Request-Id`（可由客户端传入复用）；gRPC 日志含 `request_id` 字段，支持链路关联
- Linux 上插件沙箱经 cgroup v2 强制内存/CPU 限额（需 /sys/fs/cgroup 可写）；Windows 上经 Job Object 强制作业内存、活动进程数与 CPU 速率（速率上限 100%，kill-on-close 清理进程树）；不可用或设置失败时降级为仅墙钟超时并输出 WARN

**示例**

```命令示例：启用 token 鉴权（生产推荐）
levee serve --addr :9090 --tls-cert server.crt --tls-key server.key --token s3cret

命令示例：多令牌身份（按团队/系统划分主体）
levee serve --token s3cret --auth-token alice=tok-a --auth-token ci-bot=tok-ci

命令示例：放开 /metrics 供 Prometheus 无凭据抓取
levee serve --token s3cret --metrics-public

命令示例：本地开发（无鉴权，需显式确认）
levee serve --token dev-token
levee serve --insecure
```

## 第20章 agent — 分布式执行 Agent 管理

管理分布式执行 Agent 常驻进程，支持注册到 master 节点、心跳保活、任务执行与结果回传。

> **实现边界（务必先读）**：注册表现在是**持久化**的——daemon（`levee serve`）把 Agent 注册记录存在自己的 store 里（SQLite 单机为 `agents` 表；集群模式为 PostgreSQL 同名表，schema v8 前向迁移），并通过 gRPC `AgentService` 对外服务。`agent list / show / remove` 加全局 `--remote`（配合 `--server` / `--token`，见上文全局选项表）后查询的是 **daemon 进程**的注册表，**跨进程可见**；不加 `--remote` 时行为不变——读的仍是**当前进程**的注册表，对一次性的 CLI 调用几乎总是空表 / not-found（本地/测试形态，不是回归）。仍不存在的部分是**任务下发通道**：proto 没有 master→agent 的任务流 RPC，所以 `levee agent start` 依旧在进程内注册；本能力覆盖"注册、心跳、运维可见性"这半边，任务通道是已登记事项，见 [product-roadmap.md](product-roadmap.md)。

> **权限矩阵（装了 `permissions.yaml` 的部署必读）**：注册表属于 fleet 面，按 `internal/grpc/resource_authz.go` 的既有姿态判定——**写要 `admin`**（RegisterAgent / AgentHeartbeat / DeregisterAgent / RemoveAgent），**读要 `view`**（ListAgents / GetAgent）。agent 记录不声明环境，所以判定发生在 `permission.default_env`；矩阵存在但没有 default 时是**拒绝**而不是猜。没写矩阵的部署行为不变（仍只受认证约束），`levee authz status` 会点名这一状态。注意由此推出的一条运维要求：**注册与心跳都需要 admin 身份**，用共享令牌（无可归因主体）的 agent 在装了矩阵的部署里会被拒写——这是与 `AddTarget` 同一条姿态，不是本功能的额外限制。

### 20.1 agent start

启动 Agent 常驻进程，注册到 master 节点并开始心跳。

```text
levee agent start [--addr <addr>] [--master <master-addr>] [--caps <caps>] [--id <agent-id>] [--heartbeat <duration>] [--max-concurrent <n>]
```

**选项**

| 选项 | 默认值 | 说明 |
|------|--------|------|
| `--addr` | `:9091` | Agent 监听地址（如 `:9091`） |
| `--master` | `localhost:9090` | master 节点地址（如 `localhost:9090`） |
| `--caps` | `shell,file,pkg,svc,user` | Agent 能力列表，逗号分隔 |
| `--max-concurrent` | `4` | 最大并发任务执行数 |
| `--id` | 自动生成 | Agent ID，省略时自动生成 UUID |
| `--heartbeat` | `10s` | 心跳间隔 |

**说明**

- Agent 启动后在**进程内**注册表登记自身地址与能力，并按 `--heartbeat` 间隔周期发送心跳；`--master` 地址当前被忽略（不拨号），见本章开头「实现边界」
- **任务调度通道尚未实现**：master 不会把任务调度到 Agent——proto 没有 master→agent 任务流 RPC，`--caps` 当前不驱动任何派发（跨节点派发走 `internal/dispatch`，且模块名不参与筛选，见第 19 章 `--node-capabilities` 说明）
- Agent 进程退出时从进程内注册表注销（跨进程可见性走 `agent list --remote` 读 daemon 注册表）

**示例**

```命令示例：启动 Agent 并注册到 master
levee agent start --addr :9091 --master localhost:9090 --caps shell,file

命令示例：指定 Agent ID 与心跳间隔
levee agent start --addr :9092 --master localhost:9090 --caps shell,file,pkg --id agent-web-01 --heartbeat 10s
```

### 20.2 agent status

查看当前 Agent 进程状态。

```text
levee agent status
```

**输出**

包含 Agent ID、注册状态、master 连接状态、能力列表、心跳计数与最近一次心跳时间。

**示例**

```命令示例：查看 Agent 状态
levee agent status
```

### 20.3 agent list

列出注册表中的 Agent。

```text
levee agent list [--status STATUS]
```

**选项**

| 选项 | 默认值 | 说明 |
|------|--------|------|
| `--status` | | 按状态过滤：`registered` / `idle` / `busy` / `offline`；取值非法时报错并列出全部接受值，空值表示不过滤 |

**说明**

- 加全局 `--remote` 时查询 **daemon 的注册表**（跨进程可见）；不加时读当前进程的注册表，对一次性 CLI 调用通常为空表。
- `--status` 过滤在 CLI 侧应用，本地/远程两种模式的非法取值报错文案一致；daemon 不可达时以 `cannot reach master at <addr>: ...` 并非零退出，**不会**静默回退成空表。

**示例**

```命令示例：列出所有已注册 Agent
levee agent list

命令示例：读取 daemon 的注册表（跨进程可见）
levee agent list --remote --server localhost:9090

命令示例：仅列出有空闲容量的 Agent
levee agent list --status idle
```

### 20.4 agent show

查看特定 Agent 详情。

```text
levee agent show <agent-id>
```

**参数**

| 参数 | 必填 | 说明 |
|------|------|------|
| `<agent-id>` | 是 | Agent ID |

**输出**

包含 Agent ID、地址、能力、注册时间、最近心跳、当前执行任务等。

**说明**

- 加全局 `--remote` 时向 daemon 查询该记录；ID 不存在时返回 not-found 并非零退出（gRPC `NotFound`）。

**示例**

```命令示例：查看 Agent 详情
levee agent show agent-web-01

命令示例：查询 daemon 的注册表
levee agent show agent-web-01 --remote --server localhost:9090
```

### 20.5 agent remove

从 master 移除 Agent 注册记录。

```text
levee agent remove <agent-id> [--force]
```

**参数**

| 参数 | 必填 | 说明 |
|------|------|------|
| `<agent-id>` | 是 | Agent ID |

**选项**

| 选项 | 默认值 | 说明 |
|------|--------|------|
| `--force` | `false` | 远程模式下，即使记录仍报在途任务也删除（默认拒绝） |

**说明**

- `--remote` 模式下 daemon **默认拒绝**删除仍报在途任务的记录（那是在跑什么、跑在哪里的唯一凭据），拒绝文案形如 `agent <id> reports <N> in-flight task(s); pass force to remove the record anyway`，`--force` 是显式覆盖。
- 本地模式（不加 `--remote`）的进程内 `Deregister` 不检查 `ActiveTasks`，`--force` 只影响远程模式。
- 目标不存在（含重复删除）时并非零退出，信息形如 `agent remove: agent <id> is not registered`（服务端把"没删到"表达为可读拒绝而非内部错误）。
- **服务端两条摘除门共用同一个判定**：`RemoveAgent`（运维侧，有 `force`）与 `DeregisterAgent`（Agent 自己的告别，proto 里没有 force 字段）都对"记录仍报在途任务"说不。此前只有前者有守卫——同一个破坏效果、两扇门一套规则，走没守卫那扇的调用方拿到的答案与文档承诺相反。`DeregisterAgent` 的拒绝是 `FailedPrecondition`，文案点名改用 `RemoveAgent + force`：覆盖权刻意只放在运维那侧，不让被摘除的对象自己给自己发豁免。
- 本地模式（不加 `--remote`）走进程内注册表，摘除不检查 `ActiveTasks`：该注册表只在同一进程内被填充，`levee agent remove` 作为独立进程调用时它对任何在册 Agent 都返回 not found，因此加一道"在途拒绝"是不可达分支（按本仓惯例：测不出的守卫等于假守卫）。

**示例**

```命令示例：移除 Agent
levee agent remove agent-web-01

命令示例：回收崩溃 Agent 的槽位（远程模式，忽略在途计数强行移除）
levee agent remove agent-web-01 --remote --force
```

## 第21章 tenant — 租户管理

管理多租户隔离与资源配额，支持租户创建、暂停/恢复、配额管理、使用量查询，以及删除后回收其可删数据（`tenant purge`）。

启用多租户后，`serve` 会在鉴权与租户身份解析之后检查租户状态：`suspended` / `deleted` 或未知租户拒绝业务请求；标准 gRPC health 检查保持公开。CLI 对 `tenants.yaml` 的更新会在后续请求中原子重载，注册表损坏时保留最后有效状态并返回服务不可用。暂停只阻止新请求，已启动的后台执行与接管仍可写入终态和审计证据。

### 21.1 tenant create

创建新租户。

```text
levee tenant create --name <name> [--display <display>] [--max-targets <n>] [--max-changes <n>] [--max-storage <mb>] [--max-api-rate <n>]
```

**选项**

| 选项 | 默认值 | 说明 |
|------|--------|------|
| `--name` | | 租户名称（必填，唯一标识，DNS-1123 label：小写字母数字与连字符） |
| `--display` | | 显示名称 |
| `--max-targets` | `0`（不限） | 最大目标机数 |
| `--max-changes` | `0`（不限） | 最大并发变更数 |
| `--max-storage` | `0`（不限） | 最大存储空间（MB） |
| `--max-api-rate` | `0`（不限） | 每分钟最大 API 请求数 |

**示例**

```命令示例：创建租户
levee tenant create --name acme --display "ACME Corp" --max-targets 100 --max-changes 10
```

### 21.2 tenant list

列出所有租户。

```text
levee tenant list [--status STATUS]
```

**选项**

| 选项 | 默认值 | 说明 |
|------|--------|------|
| `--status` | | 按状态过滤：`active` / `suspended` / `deleted`；空值表示不过滤（默认含软删除租户），取值非法时报错并列出全部接受值 |

**示例**

```命令示例：列出所有租户
levee tenant list
```

### 21.3 tenant show

查看租户详情。

```text
levee tenant show <tenant-id>
```

**参数**

| 参数 | 必填 | 说明 |
|------|------|------|
| `<tenant-id>` | 是 | 租户 ID |

**示例**

```命令示例：查看租户详情
levee tenant show t-001
```

### 21.4 tenant suspend

暂停租户，阻止该租户发起任何变更操作。

```text
levee tenant suspend <tenant-id> [--reason TEXT]
```

**参数**

| 参数 | 必填 | 说明 |
|------|------|------|
| `<tenant-id>` | 是 | 租户 ID |

**选项**

| 选项 | 默认值 | 说明 |
|------|--------|------|
| `--reason` | | 暂停原因，写入租户记录的 `suspend_reason`，`tenant show`/`--json` 可见；`resume` 时清空。重复 suspend 时给出新原因会更新记录，不给原因则保留原有原因 |

**示例**

```命令示例：暂停租户
levee tenant suspend t-001 --reason "合规审查"
```

### 21.5 tenant resume

恢复暂停的租户。

```text
levee tenant resume <tenant-id>
```

**参数**

| 参数 | 必填 | 说明 |
|------|------|------|
| `<tenant-id>` | 是 | 租户 ID |

**示例**

```命令示例：恢复租户
levee tenant resume t-001
```

### 21.6 tenant delete

删除租户（软删除）。`Delete` 只做两件事：状态置为 `deleted`、从配额管理器释放该租户占用的额度；租户记录本身保留，历史 run/审计仍关联到该身份。

```text
levee tenant delete <tenant-id>
```

**参数**

| 参数 | 必填 | 说明 |
|------|------|------|
| `<tenant-id>` | 是 | 租户 ID |

**说明**

- 没有前置状态要求：`active` 或 `suspended` 的租户都可删除，`Delete` 不检查在途变更，也不要求先 suspend（早期文档写过"仅当 suspended 且无活跃变更时可删除"，实现中并无此守卫）。
- 重复删除同一租户是幂等的（已 `deleted` 直接返回成功）。
- 没有 `--force`：级联清理租户名下所有数据不是一个开关能表达的——见下面 `tenant purge`，它只删证据链允许删的那部分。
- 删除只改注册表状态，不动数据库里的任何行。要真正回收数据，删完之后再用 `levee tenant purge <tenant-id>`。

**示例**

```命令示例：删除租户
levee tenant delete t-001
```

### 21.7 tenant purge

永久删除**已软删除租户**中"可删的那部分"数据。

```text
levee tenant purge <tenant-id> [--yes]
```

**参数**

| 参数 | 必填 | 说明 |
|------|------|------|
| `<tenant-id>` | 是 | 租户 ID（必须已是 `deleted` 状态） |
| `--yes` | 非交互模式必填 | 跳过交互确认；`--json` 下没有终端可问，不给出即失败 |

**删什么**

- 该租户名下**终态且从未产生 trace** 的变更 run（建了、plan 了、随后放弃的那些），连同级联的 `batches` / `steps`；
- 这些 run 的审批记录（随 `runs` 的 `ON DELETE CASCADE` 一起走）；
- 这些 run 的 `run_assignment` 行——该表的 `run_id` 是主键而非外键，没有级联边，所以必须显式删，且先删。

**不删什么（并且会照实报出来）**

- **有 trace 的 run 一律保留**：`trace` / `audit` 是 append-only，schema 里的 WORM 触发器会中止删除，并且把整条语句回滚——也就是说，如果 purge 不绕开这些 run，它的表现是"什么都没删"而不是"删干净了"。删证据是另一个决定，不是这个命令的实现细节。
- **非终态 run 一律保留**：已删除租户名下仍有 running/paused 的变更是一起待收的事故，不是可以吸走的数据。

**说明**

- 前置门是注册表状态：租户不是 `deleted` 时命令直接失败，一行都不动。
- 空租户 ID 被拒绝：`tenant.enabled: false` 时所有行的 `tenant_id` 都是空串，按空串清理等于把整个单租户库删掉。
- 一次事务：任何一条语句失败，前面的删除一起回滚——删了一半的租户比没删更糟。
- **被删的 run 的审计行不会跟着消失**：`audit.run_id` 没有外键，因此没有任何级联能带走它；purge 之后仍能查出"这台变更存在过、由谁创建"。
- **清理动作自己也留痕**：成功后写一条 `audit.action = tenant_purge`（`actor` = 本地 actor，`target` = 租户 ID）。计数不进审计行——`audit` 没有 detail 列，链哈希覆盖固定字段集；写审计失败只 WARN 不回滚（删除已经提交，没有回滚可给）。
- 输出会同时给"删了 N 行"和"保留了 M 行（原因）"；什么都不删时明确说"Nothing was removable"，不让 `purged` 被读成"清空了"。

**示例**

```命令示例：清理已删除租户的可删数据
levee tenant purge t-001 --yes
```

### 21.8 tenant quota

查看或设置租户资源配额。

```text
levee tenant quota <tenant-id> [--max-targets <n>] [--max-changes <n>] [--max-storage <bytes>] [--max-api-rate <n>]
```

**参数**

| 参数 | 必填 | 说明 |
|------|------|------|
| `<tenant-id>` | 是 | 租户 ID |

**选项**

| 选项 | 默认值 | 说明 |
|------|--------|------|
| `--max-targets` | | 最大目标机数（不设置则不修改） |
| `--max-changes` | | 最大并发变更数 |
| `--max-storage` | | 最大存储空间（字节） |
| `--max-api-rate` | | 每分钟最大 API 请求数（不设置则不修改） |

**说明**

- 不带任何选项时仅显示当前配额
- 带选项时更新对应配额项，未设置的项保留原值
- `--max-changes` 以数据库中该租户持久化的 `running` 行为准，进入 running 时原子准入；草稿、待审批、已批准与 paused 不占并发槽，终态转换立即释放槽，进程重启后仍按数据库计算。

**示例**

```命令示例：查看租户配额
levee tenant quota t-001

命令示例：调整租户配额
levee tenant quota t-001 --max-targets 200 --max-changes 20
```

### 21.9 tenant usage

查看租户资源使用量。

```text
levee tenant usage <tenant-id>
```

**参数**

| 参数 | 必填 | 说明 |
|------|------|------|
| `<tenant-id>` | 是 | 租户 ID |

**输出**

包含已用目标机数、当前并发变更数、已用存储空间与对应配额上限的对比。当前并发变更数直接读取配置数据库中的 `running` 行，与并发准入使用同一判据；其他资源计数仍为 CLI 进程内的即时统计。

**示例**

```命令示例：查看租户使用量
levee tenant usage t-001
```

## 第22章 drift — 配置漂移检测

检测目标机配置漂移、管理漂移基线、调度定期巡检与查看漂移报告。

> **基线是 (主机, 版本名) 的二维键**：一台主机可以同时存多份基线，每份一个版本名。
> 保留名 `default` 是**没有被点名时所有消费方读取的那一份**——`drift detect`（不给
> `--baseline-name`）、`baseline show` / `delete`、以及没有钉版本的巡检任务，都落在它上面。
> 命名版本（`cis`、`pre-migration` 这类标签）用来并存与对照，不会顶掉 `default`。
>
> **落盘形状**：`<dataDir>/drift/baselines/<host>.json` 存该主机的 `default` 版本，与命名
> 版本引入之前的布局一致，因此老部署无需迁移；每个命名版本另起一个文件
> `<host>.<name>.json`。版本名规则：以小写字母或数字开头，其后允许 `._-`，总长 ≤64。
> **刻意不接受大写**：名字要进文件名，而大小写不敏感的文件系统会把 `Prod` 与 `prod` 合成
> 同一份基线——那必须是拒绝，不能是巧合。
>
> **写盘是整目录对账**（不在期望集合里的 `*.json` 会被删除）。因此若两个 (主机, 版本名)
> 映射到同一个文件名——例如主机 `web-01` 的版本 `prod` 与主机 `web-01.prod` 的 `default`
> 都要占 `web-01.prod.json`——这次写入**整体拒绝**、一个字节都不落，而不是让"胜者"顺手把
> 另一份当陈旧文件删掉。

### 22.1 drift detect

检测目标机配置漂移。

```text
levee drift detect --host <host> [--baseline <file>|auto] [--baseline-name <name>]
levee drift detect --hosts <h1,h2,...> [--baseline <file>|auto] [--baseline-name <name>]
```

**选项**

| 选项 | 默认值 | 说明 |
|------|--------|------|
| `--host` | | 单台目标主机 |
| `--hosts` | | 逗号分隔的目标主机列表 |
| `--baseline` | `auto` | `auto` = 用磁盘上存好的基线；其他值 = 基线 YAML 文件路径 |
| `--baseline-name` | `default` | `auto` 时取该主机的哪个版本；省略即 `default` |

**说明**

- 对比目标机当前实际状态与基线状态，输出漂移项列表
- 漂移项包含文件路径、期望内容哈希、实际内容哈希、差异类型
- 无漂移时退出码 0，存在漂移时退出码 0 并打印漂移列表
- `--baseline-name` 只对 `auto` 有意义：文件路径本身就是一份完整基线，两者同时给出会被拒绝（`--baseline-name applies only to --baseline auto`），而不是悄悄丢掉其中一个
- 点名的版本不存在时直接失败，并把该主机**实际存在的版本名列出来**——"没有基线"是死胡同，"它有的是 cis、prod"才是能照着改的提示；也不会退回去用 `default` 凑一次检测

**示例**

```命令示例：用默认版本检测漂移
levee drift detect --host web-01 --baseline auto

命令示例：用命名版本检测漂移
levee drift detect --host web-01 --baseline-name cis

命令示例：临时拿一份 YAML 文件当基线
levee drift detect --host web-01 --baseline ./baselines/web-20261031.yaml
```

### 22.2 drift baseline set

从 YAML 文件设置漂移基线。

```text
levee drift baseline set --host <host> --file <path> [--baseline-name <name>]
```

**选项**

| 选项 | 默认值 | 说明 |
|------|--------|------|
| `--host` | | 目标主机名（必填） |
| `--file` | | 基线文件路径（必填，YAML：`check_name`/`type`/`path`/`expected_value` 的列表，或带 `items:` 键的对象） |
| `--baseline-name` | `default` | 存成该主机的哪个版本 |

**说明**

- **同名覆盖、异名并存**：不带 `--baseline-name` 的 `set` 覆盖该主机 `default` 版本（这就是"刷新当前期望状态"的路径）；带名字则只覆盖那个名字，同主机其他版本不受影响
- 版本名非法（大写、含路径分隔符、超 64 字符等）时整次写入拒绝，磁盘上不会留下半条记录

**示例**

```命令示例：设置默认版本
levee drift baseline set --host web-01 --file baseline.yaml

命令示例：并存一份合规基线而不顶掉默认版本
levee drift baseline set --host web-01 --baseline-name cis --file cis-baseline.yaml
```

### 22.3 drift baseline auto

从某次 apply 的快照自动生成基线。

```text
levee drift baseline auto --host <host> --run <run-id> [--baseline-name <name>]
```

**选项**

| 选项 | 默认值 | 说明 |
|------|--------|------|
| `--host` | | 目标主机名（必填） |
| `--run` | | 取该 run 的 apply 快照作为基线来源（必填） |
| `--baseline-name` | `default` | 存成该主机的哪个版本 |

**说明**

- 与 `set` 一样按 (主机, 版本名) 覆盖；来源 run 记录在 `source_run_id` 字段，`list`/`show` 可见
- 来源快照取自 `<dataDir>/drift/snapshots/<run-id>/<host>.json`，缺该文件时报"空基线"而不是造一份

**示例**

```命令示例：把这次变更的结果收作新的默认期望状态
levee drift baseline auto --host web-01 --run run-7f3c

命令示例：另存一份版本用于对照
levee drift baseline auto --host web-01 --run run-7f3c --baseline-name pre-migration
```

### 22.4 drift baseline list

列出已存储的基线（默认列出全部）。

```text
levee drift baseline list [--host <host>]
```

**选项**

| 选项 | 默认值 | 说明 |
|------|--------|------|
| `--host` | | 只列出该主机的基线；省略则列出全部。一台主机有 N 个版本就出 N 行 |

**输出**

人类可读表格列为 `HOST / NAME / ID / RUN / ITEMS`；`--json` 每行含 `host`、`name`、`id`、`source_run_id`、`created_at`、`items`。排序稳定：先按主机，再按版本名字典序（`default` 不特殊置顶）。

**示例**

```命令示例：列出基线
levee drift baseline list --host web-01
```

### 22.5 drift baseline show

查看某主机的一个基线版本（含每一项期望值）。

```text
levee drift baseline show --host <host> [--baseline-name <name>]
```

**选项**

| 选项 | 默认值 | 说明 |
|------|--------|------|
| `--host` | | 目标主机名（必填） |
| `--baseline-name` | `default` | 看哪个版本 |

**示例**

```命令示例：看默认版本
levee drift baseline show --host web-01

命令示例：看命名版本
levee drift baseline show --host web-01 --baseline-name cis
```

### 22.6 drift baseline delete

删除**一个**基线版本。

```text
levee drift baseline delete --host <host> [--baseline-name <name>]
```

**选项**

| 选项 | 默认值 | 说明 |
|------|--------|------|
| `--host` | | 目标主机名（必填） |
| `--baseline-name` | `default` | 删哪个版本 |

**说明**

- 一次调用只删一个版本，绝不连带删除同主机的其他版本——要清掉多个就按名字各删一次。这样 `--baseline-name` 打错字最多删错一份，不会把该主机当前的期望状态一起带走
- `--json` 输出除被删版本的 `host`/`name`/`baseline_id` 外还给 `remaining_for_host`：该主机还剩几个版本
- 人类可读输出在删除后列出该主机仍存着的版本名

**示例**

```命令示例：删掉对照用的命名版本
levee drift baseline delete --host web-01 --baseline-name pre-migration
```

### 22.7 drift schedule add

添加定期巡检调度任务。

> **谁在跑这些任务**：任务文件由 serve 进程在后台执行的前提是配置
> `drift.schedule.enabled: true`（默认关闭）。未开时任务只存在文件里，
> 需要 `levee drift schedule run` 手动触发。

```text
levee drift schedule add --name <name> --cron <expr> --hosts <hosts> [--baseline-name <name>] [--alert] [--enabled]
```

**选项**

| 选项 | 默认值 | 说明 |
|------|--------|------|
| `--name` | | 调度任务名称（必填） |
| `--cron` | | 5 字段 cron 表达式（必填，如 `0 2 * * *`） |
| `--hosts` | | 目标主机列表，逗号分隔（必填） |
| `--baseline-name` | `default` | 每次巡检把各主机比对该主机的哪个基线版本 |
| `--alert` | `true` | 检测到漂移时是否告警 |
| `--enabled` | `true` | 创建后是否立即启用该任务 |

**说明**

- **一个任务只有一个版本名，作用于该任务的所有主机**：要按主机分别比对不同版本，就拆成多个任务。任务里某主机没有这个版本时，该主机本轮检查记为失败并留 warn 日志，其余主机照常
- 版本名在**写入时**就校验：一个永远解析不出来的名字宁可拒绝建任务，也不要每天 02:00 静默失败
- `--json` 的 `baseline_name` 是任务文件里存的原值。经 CLI 新建的任务一定带规范化后的名字；早于该字段存在的任务文件里是空串，空串按 `default` 解析——把空串显示成 `default` 等于声称有一份从没被选择过的版本

**示例**

```命令示例：添加每日凌晨巡检
levee drift schedule add --name daily-check --cron "0 2 * * *" --hosts web-01,web-02

命令示例：每晚比对合规基线版本
levee drift schedule add --name cis-nightly --cron "0 2 * * *" --hosts web-01 --baseline-name cis
```

### 22.8 drift schedule list

列出所有定期巡检调度任务。

```text
levee drift schedule list
```

**示例**

```命令示例：列出巡检调度
levee drift schedule list
```

### 22.9 drift schedule remove

移除定期巡检调度任务。

```text
levee drift schedule remove <schedule-id>
```

**参数**

| 参数 | 必填 | 说明 |
|------|------|------|
| `<schedule-id>` | 是 | 调度任务 ID |

**示例**

```命令示例：移除巡检调度
levee drift schedule remove sched-001
```

### 22.10 drift schedule run

立即触发一次巡检（不等 cron 时刻）。

```text
levee drift schedule run <schedule-id>
```

**参数**

| 参数 | 必填 | 说明 |
|------|------|------|
| `<schedule-id>` | 是 | 调度任务 ID |

**示例**

```命令示例：立即触发巡检
levee drift schedule run sched-001
```

### 22.11 drift report

查看漂移报告与趋势分析。

```text
levee drift report --host <host> [--days <n>]
```

**选项**

| 选项 | 默认值 | 说明 |
|------|--------|------|
| `--host` | | 目标主机名（必填） |
| `--days` | `30` | 报告时间范围（天） |

**输出**

包含漂移次数趋势、漂移项分布、最近一次漂移详情与建议。

**示例**

```命令示例：查看 30 天漂移报告
levee drift report --host web-01 --days 30
```

## 第23章 push — 推送通知管理

管理移动设备推送通知（APNs / FCM），支持设备注册、推送发送与配置管理。

设备注册表落在数据目录下的 `push_devices.json`（与 `push.json` 同目录），
**跨命令、跨进程可见**：`levee push register` 登记的设备会被之后的
`levee push devices` / `levee push send` 读到。写文件采用原子替换（临时文件
改名），文件权限 `0600`（设备 token 是该设备推送通道上的凭据）。

`levee serve` 从**同一份** `push.json` 读凭据、从**同一份** `push_devices.json`
读设备，所以 CLI 登记的手机，守护进程发通知时看得到。**未配置凭据时守护进程不
发推送**，并如实记「push disabled」——不会用一个没有通道的 manager 假装送达。
推送配置损坏（解析不了、密钥读不了）也**不会**让守护进程拒绝启动：推送是尽力
而为的旁路，审批本身照常落库。

### 23.1 push register

注册移动设备用于接收推送通知。

```text
levee push register --user <user> --token <device-token> [--platform <platform>]
```

**选项**

| 选项 | 默认值 | 说明 |
|------|--------|------|
| `--user` | | 用户名（必填） |
| `--token` | | 设备推送 token（必填） |
| `--platform` | `ios` | 平台：`ios` 或 `android` |

**示例**

```命令示例：注册 iOS 设备
levee push register --user alice --token <device-token> --platform ios

命令示例：注册 Android 设备
levee push register --user bob --token <device-token> --platform android
```

### 23.2 push unregister

注销移动设备。

```text
levee push unregister --user <user> --token <device-token>
```

**选项**

| 选项 | 默认值 | 说明 |
|------|--------|------|
| `--user` | | 用户名（必填） |
| `--token` | | 设备推送 token（必填） |

**示例**

```命令示例：注销设备
levee push unregister --user alice --token <device-token>
```

### 23.3 push send

向用户的所有已注册设备发送推送通知。

```text
levee push send --user <user> --title <title> --body <body> [--deep-link <url>]
```

**选项**

| 选项 | 默认值 | 说明 |
|------|--------|------|
| `--user` | | 目标用户名（必填） |
| `--title` | | 通知标题（必填） |
| `--body` | | 通知正文 |
| `--deep-link` | | 深度链接 URL，点击通知后跳转（如 `levee://approval/run-123`） |

**说明**

- iOS 设备通过 APNs（HTTP/2 + ES256 JWT）推送
- Android 设备通过 FCM（HTTP v1 + OAuth2）推送
- 任一设备失败即整体返回聚合错误（`ErrPushFailed`，含失败数与原因），无部分成功结果

**示例**

```命令示例：发送审批推送
levee push send --user alice --title "审批请求" --body "变更 run-123 待审批" --deep-link "levee://approval/run-123"
```

### 23.4 push devices

列出用户已注册的设备。

```text
levee push devices --user <user>
```

**选项**

| 选项 | 默认值 | 说明 |
|------|--------|------|
| `--user` | | 用户名（必填） |

**示例**

```命令示例：列出用户设备
levee push devices --user alice
```

### 23.5 push test

向用户发送测试推送通知，验证推送配置是否正常。

```text
levee push test --user <user>
```

**选项**

| 选项 | 默认值 | 说明 |
|------|--------|------|
| `--user` | | 用户名（必填） |

**示例**

```命令示例：测试推送
levee push test --user alice
```

### 23.6 push config

查看或配置 APNs / FCM 推送凭证。

```text
levee push config [--apns-key-file <path>] [--apns-team-id <id>] [--apns-key-id <id>] [--apns-bundle-id <id>] [--apns-production] [--fcm-key-file <path>] [--fcm-project-id <id>] [--base-url <url>]
```

**选项**

| 选项 | 默认值 | 说明 |
|------|--------|------|
| `--apns-key-file` | | APNs 私钥文件路径（p8 格式） |
| `--apns-team-id` | | Apple Developer Team ID |
| `--apns-key-id` | | APNs Key ID |
| `--apns-bundle-id` | | iOS 应用 Bundle ID |
| `--apns-production` | `false` | 使用 APNs 生产环境端点 |
| `--fcm-key-file` | | FCM 服务账号 JSON 文件路径 |
| `--fcm-project-id` | | FCM / GCP 项目 ID |
| `--base-url` | | 本部署的公网 origin（如 `https://levee.example.com`），用于 **web（show）深链**；approve/reject 深链走 `levee://` scheme，不需要它 |

**说明**

- 不带任何选项时报错退出（`no flags given; supply APNs and/or FCM configuration`，exit=2）
- 提供 `--apns-*` 选项（key-file/team-id/key-id/bundle-id 至少一项）配置 APNs；任一非空即强制读取 `--apns-key-file`（仅传 team-id/key-id/bundle-id 也会读，文件不可读即报错）
- 提供 `--fcm-key-file` 或 `--fcm-project-id` 配置 FCM
- 凭证持久化到 LEVEE 数据目录，后续 `levee push` 命令自动加载

**示例**

```命令示例：配置 APNs
levee push config --apns-key-file AuthKey.p8 --apns-team-id TEAM456 --apns-key-id ABC123 --apns-bundle-id com.example.app

命令示例：配置 FCM
levee push config --fcm-key-file sa.json --fcm-project-id my-project
```

## 第24章 alert — 告警网关

接收、去重、静默与分发告警。网关接收来自 Prometheus Alertmanager 与自定义 webhook 的告警，归一化为统一模型后，应用去重、聚合与静默规则，再转发给下游处理器。所有子命令均支持全局 `--json` 输出。

### 24.1 alert serve

在当前进程运行告警网关 HTTP 服务器，注册 Prometheus 与自定义 webhook 适配器，阻塞直到收到 SIGINT / SIGTERM。

```text
levee alert serve [--addr <a>] [--dedup <d>] [--aggregate <d>]
```

**选项**

| 选项 | 默认值 | 说明 |
|------|--------|------|
| `--addr` | `:9095` | HTTP 监听地址 |
| `--dedup` | `5m` | 去重窗口（`0` 关闭去重） |
| `--aggregate` | `30s` | 聚合窗口（`0` 关闭聚合） |

**示例**

```命令示例：启动告警网关
levee alert serve --addr :9095

命令示例：关闭聚合
levee alert serve --aggregate 0
```

### 24.2 alert list

列出最近接收到的告警。

```text
levee alert list --server <url>
```

**选项**

| 选项 | 默认值 | 说明 |
|------|--------|------|
| `--server` | | 网关 URL（必填，如 `http://host:9095`） |

**示例**

```命令示例：列出最近告警
levee alert list --server http://localhost:9095
```

### 24.3 alert show

按 ID 查看单条告警（在最近缓冲区中查找）。

```text
levee alert show <id> --server <url>
```

**参数**

| 参数 | 必填 | 说明 |
|------|------|------|
| `<id>` | 是 | 告警 ID |

**选项**

| 选项 | 默认值 | 说明 |
|------|--------|------|
| `--server` | | 网关 URL（必填） |

**说明**

- 未找到对应 ID 时返回退出码 6

**示例**

```命令示例：查看单条告警
levee alert show alert-001 --server http://localhost:9095
```

### 24.4 alert silence add

添加静默规则。省略 `--server` 时在进程内演算规则（用于测试匹配表达式），否则调用网关 REST API。

```text
levee alert silence add [--match k=v]... [--duration <d>] [--reason <text>] [--source <s>] [--server <url>]
```

**选项**

| 选项 | 默认值 | 说明 |
|------|--------|------|
| `--match` | | 标签匹配 `k=v`，可重复 |
| `--duration` | `1h` | 静默时长 |
| `--reason` | | 人类可读原因 |
| `--source` | | 限定适配器来源（空 = 所有来源） |
| `--server` | | 网关 URL（空 = 进程内演算） |

**示例**

```命令示例：添加静默规则到网关
levee alert silence add --match env=prod --match severity=info --duration 2h --reason "计划内维护" --server http://localhost:9095

命令示例：进程内测试规则匹配
levee alert silence add --match env=prod --duration 1h
```

### 24.5 alert silence list

列出静默规则。

```text
levee alert silence list --server <url>
```

**选项**

| 选项 | 默认值 | 说明 |
|------|--------|------|
| `--server` | | 网关 URL（必填） |

**示例**

```命令示例：列出静默规则
levee alert silence list --server http://localhost:9095
```

### 24.6 alert silence remove

移除静默规则。

```text
levee alert silence remove <id> --server <url>
```

**参数**

| 参数 | 必填 | 说明 |
|------|------|------|
| `<id>` | 是 | 静默规则 ID |

**选项**

| 选项 | 默认值 | 说明 |
|------|--------|------|
| `--server` | | 网关 URL（必填） |

**示例**

```命令示例：移除静默规则
levee alert silence remove sil-001 --server http://localhost:9095
```

### 24.7 alert history

查看告警历史（等价于 `alert list` 并附带 `--limit`，数据源相同）。

```text
levee alert history --server <url> [--limit <n>]
```

**选项**

| 选项 | 默认值 | 说明 |
|------|--------|------|
| `--server` | | 网关 URL（必填） |
| `--limit` | `50` | 最大返回条数（客户端截断最近 N 条） |

**示例**

```命令示例：查看最近 20 条告警历史
levee alert history --server http://localhost:9095 --limit 20
```

## 第25章 diagnose — 诊断引擎

对目标主机运行诊断引擎：并发采集与分析日志、探测健康状态，综合生成含发现项、根因与处置建议的诊断报告。

### 25.1 diagnose

```text
levee diagnose <target> [--alert <id>] [--logs] [--health] [--window <d>]
```

**参数**

| 参数 | 必填 | 说明 |
|------|------|------|
| `<target>` | 是 | 目标主机名 |

**选项**

| 选项 | 默认值 | 说明 |
|------|--------|------|
| `--alert` | | 触发本次诊断的告警 ID（报告标记为告警触发） |
| `--logs` | `false` | 仅运行日志采集与分析 |
| `--health` | `false` | 仅运行健康探针 |
| `--window` | `15m` | 日志回溯窗口（如 `15m`、`1h`） |

**说明**

- `--logs` 与 `--health` 互斥，同时传入返回退出码 2
- 本地模式下使用进程内 shell 执行器，`levee diagnose localhost` 开箱即用；远程目标需配置 SSH / WinRM 通道（后续阶段），此前报告目标不可达
- `--json` 输出完整诊断报告；`--quiet` 仅输出报告 ID

**示例**

```命令示例：诊断本机
levee diagnose localhost

命令示例：仅健康探针，回溯 1 小时日志窗口
levee diagnose web-01 --health --window 1h

命令示例：由告警触发的诊断（JSON 输出）
levee diagnose web-01 --alert alert-001 --json
```

## 第26章 converse — AI 对话引擎

与 LEVEE AI 对话引擎交互，支持单次消息与交互式多轮对话。命令默认装配推荐引擎（`/recommend` 开箱即用）；诊断引擎未配置时 `/diagnose` 返回说明性错误。

### 26.1 converse

```text
levee converse [message] [--interactive] [--session <id>] [--user <id>] [--alert <id>] [--history] [--list]
```

**参数**

| 参数 | 必填 | 说明 |
|------|------|------|
| `[message]` | 单次模式必填 | 发送给对话引擎的消息 |

**选项**

| 选项 | 短选项 | 默认值 | 说明 |
|------|--------|--------|------|
| `--interactive` | `-i` | `false` | 交互模式，进入 REPL 循环 |
| `--session` | | | 指定已有会话 ID |
| `--user` | | `cli-user` | 用户 ID |
| `--alert` | | | 从告警 ID 创建会话 |
| `--history` | | `false` | 显示会话历史并退出（需配合 `--session`） |
| `--list` | | `false` | 列出所有活跃会话并退出 |

**说明**

- 单次模式：发送一条消息、打印回复后退出
- 交互模式进入 REPL，本地特殊命令：`/exit`、`/quit`（退出）、`/help`（帮助）、`/state`（会话状态）、`/history`（历史）、`/sessions`（会话列表）、`/new`（新建会话）；其余文本转发给引擎；EOF（Ctrl-D）退出
- `--history` 必须与 `--session` 同时使用

**示例**

```命令示例：单次对话
levee converse "web-01 CPU 使用率过高"

命令示例：交互式对话
levee converse --interactive

命令示例：在已有会话中继续
levee converse --session sess-001 "继续诊断"

命令示例：列出活跃会话
levee converse --list

命令示例：查看会话历史
levee converse --session sess-001 --history
```

## 第27章 group — 目标分组管理

管理分层目标清单分组。分层分组用于组织目标（如 `prod/db`）；每个目标至多属于一个分组，横切维度由标签（labels）承担。

### 27.1 group add

创建清单分组。

```text
levee group add <name> [--parent <parent>]
```

**参数**

| 参数 | 必填 | 说明 |
|------|------|------|
| `<name>` | 是 | 分组名称，唯一的路径式名称（如 `prod/db`） |

**选项**

| 选项 | 默认值 | 说明 |
|------|--------|------|
| `--parent` | | 父分组名称（用于建立层级） |

**示例**

```命令示例：创建顶层分组
levee group add prod

命令示例：创建子分组
levee group add prod/db --parent prod
```

### 27.2 group list

列出所有清单分组。

```text
levee group list
```

**输出**

包含分组名称、ID 与父分组 ID。

**示例**

```命令示例：列出分组
levee group list
```

**远程模式**

- 加全局 `--remote` 时读**服务端**的分组表（`InventoryService.ListGroups`）。人类表格与 `--json` 都由同一份 `[]*state.InventoryGroup` 渲染，所以两种模式**逐字节相同**，不存在按模式分叉的输出。
- `--json` 里每行都带 `created_at`（本地结构体上这个字段没有 `omitempty`），它是 `time.Now()` 盖的、带亚秒。线上按 `google.protobuf.Timestamp` 的拆法分成 `Group.created_at`（int64 秒）与 `Group.created_at_nanos`（纳秒余数）两个字段，CLI 重建行时把两者合起来——所以逐字节比较成立，脚本不必按秒对齐。
- `tenant_id` 同样上线了（`Group.tenant_id`）。它在本地结构体上是 `omitempty`，所以只有在分组真有租户时才会出现在 `--json` 里——夹具留空的分组查不出这条映射。
- 服务端按部署范围的命名空间判定读权限（分组不声明环境，名字里的 `prod/db` 是命名习惯而不是策略可以依据的事实），所以带策略的部署里远程可能被拒绝；本地不判权。

## 第28章 backup / restore — 数据备份与恢复

备份与恢复 LEVEE 数据存储。SQLite 通过 `VACUUM INTO` 快照（守护进程运行时亦安全）并附带 SHA-256 校验和；PostgreSQL 由纯 Go 实现导出为 SQL 脚本（无需 `pg_dump`）。

### 28.1 backup

创建一致性备份。

```text
levee backup [--output <path>] [--verify-only] [--pg-dsn <dsn>]
```

**选项**

| 选项 | 默认值 | 说明 |
|------|--------|------|
| `--output` | 自动生成 | 备份输出文件路径（默认 `<db 目录>/levee-backup-<时间戳>.db` 或 `.sql`） |
| `--verify-only` | `false` | 仅校验已有备份文件的校验和与完整性，不创建新备份 |
| `--pg-dsn` | | PostgreSQL DSN；提供时备份 PostgreSQL（默认 SQLite，可用 `LEVEE_PG_DSN` 环境变量代替） |

**说明**

- 备份同时生成 `.sha256` 校验和 sidecar 文件
- 备份只覆盖数据库（SQLite / PostgreSQL）。以下文件型状态**不在**备份内，必须单独留存：
  - 模板库 `<dataDir 的父目录>/templates/*.json`（`levee template` / `levee new` 的存储）。恢复到新目录后 `template list` 为空，`levee new <name>` 会报 template not found
  - serve 的审计归档 `<dataDir>/audit-archive/audit-archive.jsonl`
  - `<dataDir>` 下的策略/角色/权限 YAML、`drift/` 基线与快照、`plugins/` 与插件注册库、`push.json` / `push_devices.json`、`feedback.json` 等
- 备份/恢复结果文档固定带 `scope: database-only` 与 `scope_note`，避免把「backup ok」误读成整个部署可恢复
- `--verify-only` 对已有备份执行完整性复检
- PostgreSQL 备份在单一连接的 `REPEATABLE READ READ ONLY` 快照事务内完成全部读取，并持有与 schema 迁移相同的 advisory lock——备份内部一致且绝不跨越迁移中点；表按外键依赖拓扑序（父表在前）写出

**示例**

```命令示例：备份 SQLite（默认路径）
levee backup

命令示例：备份到指定路径
levee backup --output /backup/levee-2026.db

命令示例：备份 PostgreSQL
levee backup --pg-dsn "postgres://user:pass@host:5432/levee"

命令示例：仅校验已有备份
levee backup --output /backup/levee-2026.db --verify-only
```

### 28.2 restore

从备份恢复数据存储。替换前会先验证备份的 SHA-256 校验和（SQLite 另做 `PRAGMA integrity_check`）。

```text
levee restore --input <path> [--yes] [--pg-dsn <dsn>] [--allow-destructive-restore]
```

**选项**

| 选项 | 默认值 | 说明 |
|------|--------|------|
| `--input` | | 待恢复的备份文件路径（必填） |
| `--yes` | `false` | 跳过交互确认（脚本 / 非交互模式必须提供） |
| `--pg-dsn` | | PostgreSQL DSN；提供时恢复到 PostgreSQL（默认 SQLite，可用 `LEVEE_PG_DSN` 环境变量代替） |
| `--allow-destructive-restore` | `false` | 允许恢复到**非空** PostgreSQL 数据库（仅灾难恢复；回放期间临时挂起 WORM 触发器并在提交前校验恢复） |

**说明**

- 恢复会用备份覆盖当前数据，默认需交互输入 `yes` 确认；`--json` 非交互模式下必须显式传 `--yes`
- 恢复只替换数据库；模板库、审计归档和 `<dataDir>` 文件型状态不会被恢复或回滚，恢复前需自行保留并与数据库备份对齐
- SQLite 恢复前自动在数据库旁写入 `<db>.pre-restore` 安全快照，误恢复可据此回退；替换前还会读取备份的 `schema_version`，高于本二进制支持版本时拒绝替换
- 校验失败时不做任何替换
- PostgreSQL 恢复主路径面向**空库**：恢复前自动重放迁移建齐当前 schema，再按目标库实时外键依赖重排回放（v1.13 及更早的字母序旧备份同样可恢复）；`schema_version` 行不回放，schema 版本始终由迁移器决定
- 目标库的 schema 版本高于本二进制支持版本时，恢复前的迁移重放会 fail closed；回退到旧版本请恢复到**新建空库**（步骤见 deployment.md §11）。PG dump 包含 `schema_version` 表及其行，但 `levee restore` 不回放这些行；恢复后的版本由目标二进制迁移器决定（手工用 `psql` 回放 dump 时需自行排除）
- PostgreSQL 目标库仍有数据时主路径**拒绝**并列出持数表；仅 `--allow-destructive-restore` 会在单事务内临时挂起用户触发器（含 trace 的 WORM 守卫，需表属主权限，外键约束保持生效）完成回放，提交前重新启用并校验 WORM 触发器在位，任何失败整体回滚

**示例**

```命令示例：恢复（交互确认）
levee restore --input /backup/levee-2026.db

命令示例：非交互恢复（脚本）
levee restore --input /backup/levee-2026.db --yes

命令示例：恢复到 PostgreSQL 空库（自动重放迁移建 schema）
levee restore --input /backup/levee-2026.sql --pg-dsn "postgres://user:pass@host:5432/levee" --yes

命令示例：灾难恢复到非空 PostgreSQL 库（显式破坏性恢复）
levee restore --input /backup/levee-2026.sql --pg-dsn "postgres://user:pass@host:5432/levee" --yes --allow-destructive-restore
```

## 第29章 sqlreview — SQL 审核

### 29.1 sqlreview

对一批 SQL 语句按 LEVEE 变更治理规则集逐条打分，输出 pass / warn / fail 判定。
这是 LEVEE 内置 SQL 审核能力的演示面：规则层 23 条全部自撰，解析器为嵌入的 Apache-2.0
组件（归属见根目录 NOTICE）。

**用法**

```text
levee sqlreview --sql "UPDATE t SET a=1 WHERE id=1"

levee sqlreview --file /path/to/change.sql

levee sqlreview --change <change-id>
```

**选项**

| 选项 | 默认值 | 说明 |
|------|--------|------|
| `--sql` | | 要审核的 SQL 批（多条语句以分号分隔）；与 `--file`、`--change` 三选一 |
| `--file` | | 存放 SQL 批的文件路径；与 `--sql`、`--change` 三选一 |
| `--change` | | 复算某个变更携带的 SQL，并与计划里固化的审核结论比对；与 `--sql`、`--file` 三选一 |

**输出**

逐条语句一行 `statement N (kind): <语句文本>`，每条发现一行 `[fail|warn] SR-xx: <说明>`；
批级发现（SR-19 / SR-20）归在 `batch:` 标题下。随后是 `impact (static, from the SQL
text):` 段——每张表一行「表: 操作[, 操作][, whole table]」，未指名表时不打印；有语句只被
读到一半时多一行 `incomplete:`，说明它涉及的表**不在**该列表内（下界，不是全集）。
末行 `verdict: pass|warn|fail (N fail, M warn)`。
`--json` 输出标准信封（`data` 为完整结果，含 `fail_count`/`warn_count`）。发现里 `dialect`
字段只在 SR-01 且语句带别方言标记语法时出现（值如 `postgresql`/`sqlserver`/`oracle`/`sqlite`/`hive`），
是给读者与 UI 的提示，不改变 severity。verdict 为 fail 时退出码 1，便于流水线卡点；warn 与 pass 退出码 0。

**`--change <change-id>`：与发布单的对齐**

`levee sqlreview --change` 读一个变更的**计划制品**，把其中可审核 SQL 步骤（`mysql.query`
与 `pg.query`；判定口径由 `plan.ReviewableSQL` 一处给出）的 SQL
用**当前规则集**复算一遍，并与计划里**固化**的那份结论（`plan_hash` 绑定的、审批当时
签下的那一份）并排给出：

```text
变更 run-e2e-1 的 SQL 复算
  计划状态: readable
  计划哈希: v2:e2e
  计划时结论（固化，绑定 plan_hash）: warn（fail 0 / warn 1）
  现规则复算结论: warn（fail 0 / warn 1）
  比对: 一致（计划时结论与现规则复算相同）
```

两边不一致时会逐条列出差异（`新增 SR-xx` / `消失 SR-xx`）。这一条回答的是发布单
**答不了**的问题：单上写的是「批准时按当时规则得出的结论」，而规则集后来可能变了。

- 复算与计划期门禁**共用同一份聚合核心**（`plan.ReviewSteps`），所以差异只可能来自
  规则或 SQL 的变化，不会来自两份实现各写各的；
- 比不了的时候如实说比不了：没有计划制品 / 计划不可读 / 没有 SQL 面，各自给出对应说法，
  不会给一个看起来正常的结论；
- 本命令**不改任何制品**：它是一次测量，不是第二次审批。

**规则集（23 条，SR-01..SR-23）**

- fail 档：SR-01 **整条读不了**（不猜测，放行即未审计）；语句若带别的方言的标记语法（`::`、`RETURNING`、`TOP (`、`PRAGMA`、`LATERAL VIEW`…），发现里点名方言，说明这是**方言缺口**而非语法错误。SR-02/SR-03 无 WHERE 的 DELETE/UPDATE；SR-04 WHERE 恒真（含 OR 臂恒真）；SR-05 TRUNCATE；SR-06 DROP DATABASE；SR-22 PostgreSQL `DO` 块或 `COPY ... PROGRAM`（服务端代码/命令不可审）；SR-23 PostgreSQL `GRANT`/`REVOKE`、`CREATE EXTENSION`、`ALTER SYSTEM`、`LOCK TABLE`（特权/控制面语句不可分类、fail-closed）。
- warn 档：SR-01 **半个读数**＝DDL 只读到一半（嵌入解析库对 DDL 会吞掉解析错误、把前缀当语句返回；`PARTITION BY`、`CREATE TABLE … LIKE / AS SELECT`、`FOREIGN KEY` 子句、语法表外的列类型都读成这样）。此时**前缀的规则发现被抑制**，只报这一条并由人工确认——旧行为是拿前缀冒充整条语句，于是 `CREATE TABLE … AS SELECT` 收到「建表无主键」的药方、PostgreSQL 的建表干净通过（tokenizer 现在会在 SR-01 文案中点名 `AS SELECT` / `SELECT` / `LIKE` 形态，仍为 warn）；SR-07 DROP 对象；SR-08 ALTER/CREATE INDEX 语句体不可见（如实声明判不了，人工审；`ALTER TABLE ... DROP` 类子句由 tokenizer 点名提示 destructive，但仍为 warn）；SR-09 RENAME；SR-10 建表无主键；SR-11 建表未声明 ENGINE；SR-12 SELECT *；SR-13 INSERT 省列名；SR-14/SR-15 有 WHERE 无 LIMIT；SR-16 SET GLOBAL；SR-17 管理语句（OPTIMIZE 等）；SR-18 加锁读；SR-19 批次混 DDL 与 DML；SR-20 批次多语句不主张跨语句原子性；SR-21 REPLACE INTO 会先删除冲突的旧行再插入，旧行其他列会丢失，优先用 INSERT ... ON DUPLICATE KEY UPDATE。

**示例**

```命令示例：审核一条高危 DELETE
levee sqlreview --sql "DELETE FROM t"

命令示例：审核一个变更文件（机器可读）
levee sqlreview --file change.sql --json

命令示例：复算一个已批准变更的 SQL，并与批准时的结论比对
levee sqlreview --change chg-20261113-001
```

## 第30章 dbchange — 数据库变更发布单

### 30.1 dbchange show

把一个变更的 **SQL 批、审核结论、回滚计划、执行窗口、审批链、执行证据与审计链完整性**
合成一张可出示的发布单。全部字段都从既有制品派生（run 行、`plan_json`、审批行、
trace/audit 链、步骤证据），**不写回、不重算**——一张会自己重算风险或重新审 SQL 的单
会是关于已批准制品的第二意见，那正是 `plan_hash` 要防的漂移。

**用法**

```text
levee dbchange show <change-id>
```

**选项**

| 选项 | 默认值 | 说明 |
|------|--------|------|
| `--json` | | 标准信封输出（`data` 为完整发布单）；另有全局 `-q` 只打印对象 ID |
| `--format` | `text` | `text` = 终端可读版；`markdown` = 可归档的文档版；`html` = 可打印/可存 PDF 的单页 |
| `--output` | | 把发布单写到该文件而不是标准输出 |

**导出（`--format markdown`）**

同一份事实、同一套诚实口径的**文档版**：六个分段各成一节（SQL 与审核 / 回滚计划 /
变更窗口 / 审批链 / 执行证据 / 审计链验证），SQL 与 findings 走表格，末尾注明文档由
既有制品派生、不含人工填写内容，并给出重新生成的命令。

第 1 节在审核结论下面还带**静态影响面**表（表 / 操作 / 是否整表），来自计划制品里的
`sql_review.table_impact`（同一遍解析的产物，被 `plan_hash` 覆盖）。它是「这条变更动到
哪些表」的回答，**不是**实测量：锁时长与影响行数需要活库，单子上只有一句「本单不猜」
（`docs/blocked-items.md` D-7）。若其中某条语句只被读到一半（SR-01），该表**不列入**
影响面并标注「影响面不完整」——那时上表是下界，不是全集。

- 渲染器在 `internal/dbchange`（`dbchange.Markdown`），**CLI 与 REST 导出共用一份**——
  两份渲染器会漂，而漂了的导出件比没有导出件更糟：印出来的那张单会不再等于屏幕上的那张；
- 诚实口径逐字保留：计划不可读时写「未知」而不是「没有 SQL / 没有回滚」；审计校验出错
  写「校验出错」而不是「还没有 trace 记录」；
- REST 侧同源：`GET /api/v1/changes/<id>/ticket?format=markdown` 返回同一份文档
  （`Content-Type: text/markdown` + `X-Content-Type-Options: nosniff`），浏览器拿到即可打印；
  默认仍是 JSON。
- 控制台同源：发布单页面的「导出 Markdown」按钮取的是上面那条 REST 路径，**前端不自己拼文档**
  ——拼一份等于对发布单给出第二意见，而导出件是要拿出去出证的。

**打印 / 另存为 PDF（`--format html`）**

同一份事实渲染成**自包含的可打印单页**：没有外部样式表、没有图片、没有外链，
浏览器打开即可打印或「另存为 PDF」。打印规则内嵌（表行不跨页、小节标题不落单页）。

- 与 `--format markdown` **同源**：html 是从那份 Markdown 文档渲染的，不是第二个
  渲染器——两个渲染器会漂，而漂了的导出件比没有导出件更糟；
- 操作者可控文本（标签、审批人、理由、SQL、规则说明）一律 HTML 转义，单页里
  唯一的脚本是 `window.print()` 这句静态字面量；
- REST 同源：`GET /api/v1/changes/<id>/ticket?format=html`（`?print=1` 自动弹打印
  对话框），响应带 `X-Content-Type-Options: nosniff` 与
  `Content-Security-Policy: default-src 'none'`——单页是惰性的，这条 CSP 让以后
  误加的脚本标签不会静默开始执行；
- 控制台的「打印 / 另存为 PDF」按钮走的就是这条 REST 路径，并在**独立窗口**打开
  它：控制台从不取回这段 HTML 再注入自己的文档里（那会把操作者可控的标记放进
  控制台自己的 origin）。

```命令示例：导出一份可归档的发布单
levee dbchange show chg-20261113-001 --format markdown --output ticket.md

命令示例：导出一份可直接打印/存 PDF 的单页
levee dbchange show chg-20261113-001 --format html --output ticket.html
```

**输出分段**

| 段 | 内容 | 为空时的说法 |
|----|------|--------------|
| 变更 | ID / 名称 / 状态 / 优先级 / 环境 / 发起人 / 工作流 / 计划哈希 / **计划状态** | 逐字段 `(无)` |
| SQL（已审核） | 每个可审核 SQL 步骤（`mysql.query` / `pg.query`）的 SQL 文本 + 审核结论与逐条发现 | 计划可读且确无 SQL：`无可审核的 SQL 步骤` / `审核结论: 无`；**计划不可读**：`计划制品不可读（plan_json 解析失败）：SQL 与审核结论未知` |
| 回滚计划 | 运行级策略（strategy / on_failure / verify_after / 快照路径）+ 逐步补偿声明 | 计划可读且确无声明：`未声明回滚`；**计划不可读**：`计划制品不可读（plan_json 解析失败）：回滚计划未知` |
| 执行窗口 | 校验时机，以及**是否随 run 持久化** | `随 run 持久化: 否` + 说明（窗口是工作流声明、plan 期校验，run 行不存） |
| 审批链 | 级别 / 状态 / 是否绑定当前计划哈希 / 审批人与决定 / 待决·已批·已拒计数 | `未进入审批链`；另有两条提示行——`legacy` 审批行（无 plan_hash，不对任何计划负责）与陈旧审批行（绑定的是本变更已不携带的计划） |
| 执行证据 | 证据判定（与 `levee show` 同一词表）/ 说明 / 批次·步骤·目标计数 | 判定为 `not_started` 等如实词 |
| 审计链 | 是否已验证 / 是否完好 / 记录数（含 legacy） | 无 trace 记录：`未验证: 该变更还没有 trace 记录`；**校验出错**：`未验证（校验出错: …）` |

**计划状态（`plan_state`）**：发布单区分三态，避免把「读不到」说成「没有」——

| 取值 | 含义 | 读者该怎么读 |
|------|------|--------------|
| `none` | run 行还没有落计划制品 | 这个变更还没规划到可执行计划 |
| `readable` | 计划制品可解析 | SQL / 审核结论 / 回滚三段的内容可信 |
| `unreadable` | 计划制品存在但解析失败 | 三段一律说「未知」——**不得**读成「这个变更没有 SQL / 没有回滚」 |

**示例**

```命令示例：出示一个变更的发布单
levee dbchange show chg-20261113-001

命令示例：机器可读（供审计归档）
levee dbchange show chg-20261113-001 --json
```