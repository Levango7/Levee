# LEVEE 快速开始

## 安装

### 预编译二进制

从 GitHub Releases 下载对应平台的二进制文件：

| 平台 | 架构 | 文件名 |
|------|------|--------|
| Linux | amd64 | `levee_x.y.z_linux_amd64.tar.gz` |
| Linux | arm64 | `levee_x.y.z_linux_arm64.tar.gz` |
| macOS | amd64 | `levee_x.y.z_darwin_amd64.tar.gz` |
| macOS | arm64 | `levee_x.y.z_darwin_arm64.tar.gz` |
| Windows | amd64 | `levee_x.y.z_windows_amd64.zip` |
| Windows | arm64 | `levee_x.y.z_windows_arm64.zip` |

```命令示例：下载并解压 Linux amd64 二进制
curl -sL https://github.com/nexus/levee/releases/download/v1.25.0/levee_1.25.0_linux_amd64.tar.gz | tar xz -C /usr/local/bin levee
```

```命令示例：Windows 下解压并加入 PATH
Expand-Archive levee_1.25.0_windows_amd64.zip -DestinationPath C:\Tools\levee
$env:PATH += ";C:\Tools\levee"
```

验证安装：

```命令示例：验证版本
levee version
```

### 源码编译

需要 Go 1.26+。

```命令示例：从源码编译安装
git clone https://github.com/nexus/levee.git
cd levee
go build -o levee ./cmd/levee/
```

如需注入版本信息：

```命令示例：带 ldflags 编译
go build -ldflags "-s -w -X main.version=$(git describe --tags) -X main.commitHash=$(git rev-parse HEAD) -X main.buildTime=$(date -u +%Y-%m-%dT%H:%M:%SZ)" -o levee ./cmd/levee/
```

## 初始化

首次使用前运行诊断检查，确认环境就绪：

```命令示例：运行系统诊断
levee system doctor
```

输出示例：

```text
LEVEE Doctor: healthy

  config               OK
  database             OK
  permission_matrix    OK
    teams: 1
    environments: 1
```

如果诊断结果为 `unhealthy`，请根据提示修复对应项。常见问题：

- 配置文件缺失：创建 `~/.levee/config.yaml`
- 数据库不可达：检查 `database.path` 配置
- 权限矩阵未加载：创建 `permissions.yaml`

## 第一个 Workflow

### 1. 创建模板

```命令示例：创建一个 Nginx 重载模板
levee template create --name nginx-reload --content "name: nginx-reload
version: \"1.0\"
target:
  type: host
  query: \"role=web\"
steps:
  - name: reload-nginx
    action: shell.exec
    args:
      cmd: systemctl reload {{.service}}
    rollback:
      action: shell.exec
      args:
        cmd: systemctl restart nginx" --params '[{"name":"service","type":"string","required":true}]'
```

`--content` 存的是一份**现行方言的 LEVEELang 工作流正文**（占位符按 `{{.name}}`
字面替换）。参数声明只能经 `--params` 的 JSON 数组进来：正文里写 `params:` 块不会
被读。工作流形状本身见 `docs/leveelang-spec.md`，可直接抄
`examples/templates/patch-rolling.yaml`。

### 2. 实例化 Workflow

```命令示例：从模板创建 workflow
levee new nginx-reload --params service=nginx
```

输出中将包含 `run_id`，后续操作均以此 ID 为准。`new` 把**渲染后的工作流**写进 run
（`run.WorkflowName` 就是 plan 阶段解析的那个源），所以先过 `levee compile --strict`
的解析与结构校验两道门，且不允许留下未替换的 `{{.参数}}`：任一条不过就 `exit 2` 并
且不创建 run，而不是留一条到 `plan` 才报 `LE001` 的孤儿记录。

### 3. 查看 Workflow 详情

```命令示例：查看 run 详情
levee show <run-id>
```

## 变更生命周期

变更生命周期为：

```text
new（创建 draft run） -> plan（生成并落库计划） -> approve（审批通过） -> apply（执行）
```

`plan` 解析该 run 的工作流源、按清单校验目标主机、生成批次计划并把
`plan_json` + `plan_hash` 写在 run 上；`apply` 之后执行的正是这份被哈希绑定的产物，
并且只读存储与清单、不接触任何目标机：

```命令示例：生成计划
levee plan <run-id> --targets web-1,web-2
```

`apply` 内部依次完成：哈希校验、执行前快照、按批次顺序执行、验证门禁，
失败时自动触发回滚——验证与回滚都发生在 apply 阶段内，无需单独命令。

如需在执行前静态检查一个尚未实例化的文件，可使用 `levee compile <file.yml>`
做类型检查；用 `levee show <run-id>` 查看实例化后的 run（`--json` 输出里带完整的
工作流源）。

## 审批与执行

### 审批

```命令示例：审批通过
levee approve <run-id>
```

审批人身份取自 `LEVEE_ACTOR` 环境变量（未设置时为 `cli-user`），CLI 不提供
`--approver` 旗标。

可指定审批级别：

```命令示例：指定高级别审批
levee approve <run-id> --level high --comment "已确认变更窗口"
```

如需驳回：

```命令示例：驳回 run
levee reject <run-id> --reason "变更窗口已关闭"
```

### 执行

审批通过后触发执行：

```命令示例：触发 apply
levee apply <run-id>
```

紧急情况下可跳过审批强制执行：

```命令示例：强制执行（跳过审批）
levee apply <run-id> --force
```

## 查看结果

### 查看详情

```命令示例：查看 run 完整详情
levee show <run-id>
```

输出包含 run 状态、batch 执行进度、step 状态和审计 trace。

### 查看日志

```命令示例：查看日志
levee logs <run-id>
```

按主机过滤：

```命令示例：按主机过滤日志
levee logs <run-id> --target web01.prod
```

实时跟踪日志流：

```命令示例：实时跟踪日志
levee logs <run-id> -f
```

### 查看审计链

```命令示例：查看审计 trace 并验证哈希链
levee trace <run-id> --verify
```

哈希链验证通过时退出码为 0，验证失败时退出码为 6。

## 编译 Workflow

在执行前对 LEVEELang workflow 文件进行编译期类型检查，提前发现类型错误：

```命令示例：类型检查
levee compile deploy.yml
```

宽松模式下类型错误降级为警告，并输出中间表示（IR）：

```命令示例：宽松模式并输出 IR
levee compile deploy.yml --lenient --ir
```

仅做类型检查、不生成 IR：

```命令示例：仅类型检查
levee compile deploy.yml --check-only
```

## 变更日历

管理变更窗口与冻结期，避免在冻结期触发变更。

创建一个发版窗口：

```命令示例：创建变更窗口
levee calendar create --name "发版窗口" --start 2026-08-16T10:00:00Z --end 2026-08-16T12:00:00Z --targets web,batch
```

创建月末冻结期并设置 cron 重复规则：

```命令示例：创建冻结期
levee calendar create --name "月末冻结" --start 2026-08-31T00:00:00Z --end 2026-08-31T23:59:59Z --targets prod --frozen --cron "0 0 1 * *"
```

检查目标集当前是否处于冻结期：

```命令示例：检查冻结状态
levee calendar check --targets web,batch
```

列出所有窗口：

```命令示例：列出变更窗口
levee calendar list
```

## KMS 配置

查看外部密钥管理系统（HashiCorp Vault、AWS KMS）集成状态：

```命令示例：查看 KMS 状态
levee kms status
```

查看 KMS 配置（启用的 Provider、默认 Provider、降级开关）：

```命令示例：查看 KMS 配置
levee kms config
```

测试 KMS 连通性，并可选执行指定凭据的完整 GetSecret 往返：

```命令示例：测试 KMS 连通性
levee kms test

命令示例：测试凭据往返
levee kms test --name prod-ssh
```

## RBAC 配置

管理角色继承树与细粒度权限策略。

添加角色并建立继承关系：

```命令示例：添加角色
levee rbac role add --name operator --parent viewer
```

添加 `Resource × Action × Condition` 权限策略：

```命令示例：添加策略
levee rbac policy add --id p001 --resource "change:*" --action apply --effect allow --description "允许应用变更"
```

权限检查（支持基于标签的 ABAC）：

```命令示例：权限检查
levee rbac check --user zhangsan --action apply --resource change:run-001 --label env=production --verbose
```

查看角色继承树：

```命令示例：查看继承树
levee rbac tree
```

## 插件安装

安装插件（Channel/Gate/Module/Notifier 四类接口）：

```命令示例：安装插件
levee plugin install ./plugins/http-probe
```

安装并校验二进制签名：

```命令示例：安装并校验签名
levee plugin install ./plugins/http-probe --verify-signature
```

启用 / 禁用 / 查看插件：

```命令示例：启用插件
levee plugin enable http-probe

命令示例：查看插件详情
levee plugin info http-probe

命令示例：列出插件
levee plugin list
```

## ChatOps 启动

启动飞书 / 钉钉 / Slack 机器人，监听 LEVEE 事件并推送卡片消息：

```命令示例：启动飞书机器人
levee chatops start --platform feishu --config bot.json
```

通过机器人发送消息：

```命令示例：发送消息
levee chatops send --platform feishu --config bot.json --channel oc_123 --message "变更 run-001 已完成"
```

通过 ChatOps 一键审批 / 驳回：

```命令示例：一键审批
levee chatops approve --id run-abc123

命令示例：一键驳回
levee chatops reject --id run-abc123 --reason "变更窗口已关闭"
```

## Web UI 启动

LEVEE 有两种方式运行 Web UI：

### 方式一：内嵌网关（推荐）

`levee serve` 同时启动 gRPC 服务（:9090）和 REST-to-gRPC 网关（:8080），
Web UI 内嵌在二进制中。直接访问 http://localhost:8080 即可。

```命令示例：启动服务（gRPC + REST 网关 + Web UI）
levee serve
```

> **要跑「计划 → 审批 → 执行」这条链，请加 `--engine-enabled`。** 不加时服务是只读/状态模式：
> 变更列表、详情、审计日志、发布单都能看，但 `plan` 没有引擎可生成执行计划、`approve`
> 因此起不来（412）。这不是故障，是启动旗标没开——启动日志会照实写明哪一半可用。

### 方式二：独立 Web 服务器

`levee web` 单独启动 Web UI，可代理到已有的 gRPC-gateway 后端。

```命令示例：启动独立 Web UI
levee web
```

指定端口并代理 `/api/*` 到另一个 gRPC-gateway 实例：

```命令示例：指定端口并代理后端
levee web --port 8080 --api http://localhost:9091
```

开发模式（代理到 Vite dev server 支持热更新）：

```命令示例：开发模式
levee web --dev
```

## gRPC 服务启动

在当前进程运行 LEVEE gRPC 服务器（同时附带 REST 网关 :8080 和内嵌 Web UI）。
必须通过 `--token` 设置 Bearer token，否则服务拒绝启动：

```命令示例：启动 gRPC 服务（带鉴权）
levee serve --token s3cret
```

启用 TLS 与 Bearer token 鉴权：

```命令示例：启用 TLS 与鉴权
levee serve --addr :9090 --tls-cert server.crt --tls-key server.key --token s3cret
```

> **安全门禁**：不传 `--token` 时服务拒绝启动；如需本地开发跳过，显式传 `--insecure`。
> CORS 默认拒绝所有跨域请求，需要时用 `--cors-origin <origin>` 配置白名单（传 `*` 放开所有来源）。
> 标准健康探针位于 gRPC `grpc.health.v1.Health/Check`（无需鉴权）与 HTTP `/healthz`。

## SQL 审核（内置能力）

`levee sqlreview` 把一批 SQL 按 LEVEE 的变更治理规则集逐条打分，输出 pass / warn / fail。
这是 LEVEE 内置 SQL 审核能力的演示面：解析器为嵌入的 Apache-2.0 组件（归属见根目录 `NOTICE`），
20 条规则（SR-01..SR-20）的文案全部自撰。

```命令示例：审核一条高危 DELETE
levee sqlreview --sql "DELETE FROM t"
```

```命令示例：审核一个变更文件，输出机器可读
levee sqlreview --file change.sql --json
```

verdict 为 fail 时退出码 1，可直接卡流水线；完整选项、规则集与输出格式见
[CLI 参考文档](cli-reference.md) 第 29 章。

## 下一步

- 阅读 [CLI 参考文档](cli-reference.md) 了解全部命令
- 配置权限矩阵和团队管理
- 使用 `levee secret` 管理加密凭据
- 通过 `levee audit export` 导出合规审计数据

## 分布式执行 (F04)

启动 master 节点和 Agent，将变更任务分发到多台 Agent 执行：

```命令示例：启动 master 节点
levee serve --addr :9090
```

```命令示例：启动 Agent 并注册到 master
levee agent start --addr :9091 --master localhost:9090 --caps shell,file,pkg
```

查看已注册 Agent：

```命令示例：列出已注册 Agent
levee agent list
```

查看 Agent 详情与状态：

```命令示例：查看 Agent 状态
levee agent status

命令示例：查看 Agent 详情
levee agent show <agent-id>
```

移除 Agent：

```命令示例：移除 Agent
levee agent remove <agent-id>
```

## 多租户 (F07)

创建和管理租户，实现租户隔离与资源配额：

```命令示例：创建租户
levee tenant create --name acme --display "ACME Corp" --max-targets 100 --max-changes 10
```

查看租户列表与详情：

```命令示例：列出租户
levee tenant list

命令示例：查看租户详情
levee tenant show <tenant-id>
```

查看租户使用量与配额：

```命令示例：查看使用量
levee tenant usage <tenant-id>

命令示例：调整配额
levee tenant quota <tenant-id> --max-targets 200 --max-changes 20
```

暂停与恢复租户：

```命令示例：暂停租户
levee tenant suspend <tenant-id> --reason "合规审查"

命令示例：恢复租户
levee tenant resume <tenant-id>
```

暂停或删除会阻止该租户新的 gRPC / REST 业务请求，并在后续请求中重载 CLI 写入的注册表；已启动的后台执行仍可完成并落审计。`--max-changes` 只统计数据库中持久化的 `running` 变更，进入执行时原子占用槽位，终态后释放。

## 配置漂移检测 (F10)

检测和管理配置漂移，定期巡检目标机配置一致性：

```命令示例：从最近 apply 自动生成基线
levee drift baseline auto --host web-01 --run <run-id>

命令示例：把同一份快照另存为命名版本，供对照
levee drift baseline auto --host web-01 --run <run-id> --baseline-name cis
```

检测漂移：

```命令示例：检测漂移
levee drift detect --host web-01 --baseline auto
```

添加定期巡检调度：

```命令示例：添加每日凌晨巡检
levee drift schedule add --name daily-check --cron "0 2 * * *" --hosts web-01,web-02
```

立即触发一次巡检：

```命令示例：立即触发巡检
levee drift schedule run <schedule-id>
```

查看漂移报告与趋势：

```命令示例：查看 30 天漂移报告
levee drift report --host web-01 --days 30
```

## 移动端审批 (F12)

配置推送通知和移动端审批，支持 iOS（APNs）与 Android（FCM）：

```命令示例：配置 APNs
levee push config --apns-key-file AuthKey.p8 --apns-team-id TEAM456 --apns-key-id ABC123 --apns-bundle-id com.example.app
```

```命令示例：配置 FCM
levee push config --fcm-key-file sa.json --fcm-project-id my-project
```

注册移动设备：

```命令示例：注册 iOS 设备
levee push register --user alice --token <device-token> --platform ios
```

发送审批推送通知：

```命令示例：发送审批推送
levee push send --user alice --title "审批请求" --body "变更 run-123 待审批" --deep-link "levee://approval/run-123"
```

测试推送配置：

```命令示例：测试推送
levee push test --user alice
```

列出用户已注册设备：

```命令示例：列出用户设备
levee push devices --user alice
```