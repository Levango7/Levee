# LEVEE

> LEVEE = Lifecycle Enforcement & Verification Engine
> 高危变更执行与回滚控制面：变更影响生产、不可逆、需审批留痕的变更，都走 LEVEE

## 定位

**LEVEE 是面向生产高危变更的执行与回滚控制面**：把一条数据库/主机/中间件的高危变更从手工命令，
升级为 计划 -> 审批 -> 分批执行 -> 验证门禁 -> 自动回滚 -> 审计留痕 的受控闭环，
默认无代理、CLI 优先。

**对外身份（v1.5，2026-12-12 定位重启）**：不是「治理平台」，而是「**变更能安全做完、失败能回滚、
审计能自证**」的控制面。治理（审批绑定、权限、证据链）是内建约束，不是第一卖点。

**首销楔子**：只打 **MySQL / PostgreSQL 的核心库高危变更**——SQL 审核 → 计划 → 审批 → 执行 →
快照/补偿回滚 → 审计导出。主机/中间件/网络设备是路线图，不是首销话术。

**关于「治理」这个词**：它没有现成的采购品类词；把它当第一身份，会被拿去和 4A / 堡垒机 / 等保审计
平台比较，而当前无会话录像、无 2FA、无国密 TLS、无规模/HA 浸泡。LEVEE 的第一身份是执行与回滚控制面；
治理是它为什么可信，而不是它是什么。完整口径见
[`docs/product-positioning.md`](docs/product-positioning.md) §1 与
[`ADR-011`](docs/adr/ADR-011-execution-control-plane-positioning.md)。

### LEVEE 是一套系统，不只是一个 workflow 引擎

核心实体是**变更（Change）**，不是工作流：
<!-- BEGIN GENERATED: proto-scale -->
63 个 gRPC RPC（`proto/levee.proto` 44 个 + `proto/levee_extra.proto` 19 个），其中 **25 个**挂在 `ChangeService` 上，共 **10 个**已注册服务。
<!-- END GENERATED: proto-scale -->
工作流（LEVEELang 文档）只是变更的**声明式定义**，
计划（Plan）才是被 `plan_hash` 绑定、被审批、被执行的那份制品。

按 `internal/` 的实际构成，与编排直接相关的包只是一部分：
<!-- BEGIN GENERATED: code-scale -->
<!-- 本块由 internal/docgen 实测 internal/ 下的 Go 源码生成，请勿手工编辑。 -->
<!-- 口径：internal/ 下全部 .go 文件（含子包），排除 _test.go，物理行含空行。 -->
<!-- 刷新：go run ./internal/docgen -->
与编排直接相关的包（batch / cluster / dispatch / dsl / engine / executor / plan / wiring）共 **27968** 行非测试代码，
`internal/` 非测试代码合计 **141801** 行 —— 编排占 **19.7%**。
<!-- END GENERATED: code-scale -->
其余是支撑一套系统所需的
平台能力：身份与授权（auth / permission ABAC / credential 加密 / tenant）、
生命周期（calendar / backup / cluster 故障转移 / takeover）、
运维面（metrics / tracing / audit / notify / push / chatops）、
诊断与建议（diagnosis / recommend / autoplanner 已并入 recommend / drift）、
以及对外集成（itsm / opsmesh）。这些不是 workflow 引擎的组成部分——
workflow 引擎不拥有身份、不拥有数据生命周期、也不做集群故障接管。

术语由此确立：**产品面一律说「变更 / change」**，`workflow` 只在指代
LEVEELang 定义本身时出现。完整定义见
[`docs/leveelang-spec.md` 第 0 章](docs/leveelang-spec.md)（术语与状态词表的
权威来源，由 `internal/runstatus` 与跨语言一致性测试在 CI 中钉住）。

LEVEE 治理的边界是**变更的危险度**，不是资产的位置：

- 变更影响生产、动作不可逆、合规要求审批留痕 -> LEVEE
- 日常巡检/作业流/告警 -> 其他平台（如 OpsMesh）

- **云上云下、K8s 集群内外**的"高危变更"都归 LEVEE 管：物理机/虚拟机/
  数据库（含云上 RDS）/网络设备/中间件，经 SSH / WinRM 直推，默认无代理
- 与 ArgoCD/Flux 分层互补：集群内声明式交付（manifest 级、控制器调谐）
  归它们；集群外命令式高危变更（动作级、人工审批、显式回滚）归 LEVEE
- 与 OpsMesh 的边界（运维同宅、职责分层）：OpsMesh 是综合全能的私有化
  运维平台（agent 常驻纳管、CMDB、日志采集、作业流 DAG、告警引擎，日常
  操作都由它干）；LEVEE（堤坝）专管**高危变更**——无 agent、SSH/WinRM
  直推、强制走 计划→审批→分批→验证→回滚 门禁链。
  日常自动化走 OpsMesh，动生产数据的变更走 LEVEE。

## 核心特性

- **变更流水线**：计划 -> 审批 -> 分批执行 -> 验证门禁 -> 补偿回滚，全程审计哈希链留痕（WORM）；真实执行由执行引擎承担，显式 `--engine-enabled` 开启（默认关闭；计划持久化 + plan_hash 绑定，apply 执行的必是被批准的那份计划）
- **回滚边界（必读）**：自动回滚执行的是**计划里已声明的补偿**——作者写的 undo steps，或 `strategy: snapshot` 的快照恢复；**未声明 `rollback` 的步骤不会被恢复**（补偿缺口）。只有 `mysql.query`（DDL-only）与 `pg.query` 有动作级内置前像采集，其他动作的快照只覆盖 `snapshot_paths` 声明的文件。逐动作的恢复能力与不承诺项见 [`docs/recovery-capability-matrix.md`](docs/recovery-capability-matrix.md)
- **内置 SQL 审核能力**：`levee sqlreview` 把一批 SQL 按 23 条自撰治理规则（SR-01..SR-23）逐条打分，输出 pass / warn / fail；verdict 为 fail 时退出码 1，可直接卡流水线。解析器为嵌入的 Apache-2.0 组件（归属见根目录 `NOTICE`），规则文案全部自撰、不抄任何开源工具的规则文本。用法与完整规则集见 [`docs/cli-reference.md`](docs/cli-reference.md) 第 29 章
- **危险度评分与审批分级路由**：plan 生成时自动评分（不可逆步骤/破坏性动作/影响面/回滚覆盖/批次扇出五因子，明细可解释），分数+红线推导审批下限（任一不可逆步骤 ⇒ 至少 high），**tier = max(workflow 声明, 计划下限) 只升不降**；PlanChange 自动启动审批链（补齐"声明了但没人创建 pending 记录"断链），评分与下限随 plan_json 落盘
- **单步验证门 API**：`POST /gates/verify` 按需执行一条 cmd/probe/slo 验证（与引擎门禁同源构造器，零语义漂移）——操作员预检、流水线 pre-check、ChatOps 即席健康检查无需规划整个变更；human 检查点显式排除（归审批链）；每次执行留审计
- **ITSM Jira 审批镜像**：`notify.jira.*` 配置启用后审批链开始建 Jira issue、决策自动评论（纯出站镜像，LEVEE store 仍是唯一事实来源；禁用时零外发零装配）
- **双协议 API**：gRPC（10 个业务服务 + 标准 `grpc.health.v1`）+ REST 网关（`/api/v1/`），共享同一服务实例
- **AI 辅助（部分能力仅库就绪，见下方"能力可达性"）**：`internal/diagnosis`（日志采集+分析、健康探测）已接入 `serve` 与 `levee diagnose`；`levee converse` / REST 对话闭环已接入，确认的建议会变成 draft 变更进治理链（不执行、不跳审批）。**LLM 全链路接线且默认关闭**：`ai.llm` 配置节（`enabled/provider/api_key/model/base_url`）同时驱动 ① `recommend` 引擎的 hybrid 模式与 ② 诊断的多轮 LLM 根因推理（`diagnosis/llm_diag`，**收敛必须跨两轮同假设确认**，结果的 `ConfidenceSource` 显式标注为模型自报——不当作已验证事实）；`serve` 与 `levee converse` 都读它，构造失败降级回知识库/规则路径并打 warn。**效果学习闭环已闭合**：应用结论（成功/失败/回滚）喂入 `recommend/feedback`，成功合成新知识库模式、与推荐引擎**共享同一 KB**，快照落盘（重启不失忆），`levee converse` 同样读取学习成果。RAG（伪向量 embedding）已按定位退役删除。
- **多通道执行**：SSH / WinRM 无代理通道 + local 沙箱通道（CI/单机自测，程序白名单+参数策略+沙箱根三重门禁，fail-closed 默认）；新传输类型有**两条接入路**——编译期通道插件（实现 `channel.ChannelFactory` 随二进制构建）或**运行期插件**（`type: channel`，见下）。运行时插件（`levee plugin`，第 16 章）**四类全是活的执行面**：**notifier 接进 serve 通知管理器**（与 webhook 并列的投递渠道）；**gate 接进引擎门禁体系**（workflow 声明 `plugin: {name: xxx}`，计划期校验、执行期判 verdict，plan hash 纳入插件名）；**module 接进执行器**（step 的 `module:` 写插件名即分发，插件自持传输）；**channel 接进通道注册表**（插件名及 manifest `channel_types:` 声明的别名都成为可拨的 `channel_type`，会话子进程 connect 一次 exec 多次，明文凭据永不过管道——插件只拿引用名，密钥走自己的安装期配置）。**边界**：插件模块不在编译期「固有不可逆」词表里，破坏型插件步骤须由作者显式声明 `irreversible: true`；运行期通道单笔传输 ≤512 KiB（JSON 行帧，宿主越界拒发，`file.copy` 的小文件可用），且会话在 serve 进程内池化（跨 run 复用，见 `docs/channel-plugins.md` §8；一次性 CLI 进程无池）
- **快照回滚**：`rollback: {strategy: snapshot, snapshot_paths: [...]}` 声明式文件级备份——apply 前经通道采集目标机文件（base64 传输），回滚时原样恢复（与 undo-action 显式互斥）；快照按 change id 键存，手动回滚路径可达；`--engine-snapshot-dir` 一旗标启用
- **数据库动作模块**：`mysql.query` / `pg.query`（幂等 DDL/DML，SQL 一律 base64 管道防注入；pg 侧 `ON_ERROR_STOP=1` 不是可选项）、`mysql.pt_osc`（pt-online-schema-change 在线大表变更，白名单校验 alter 子句）、`mysql.replica_switch`（已提升新主的 GTID 副本改指向：可写/UUID/GTID 覆盖、relay 排空、启动后健康、原复制凭据/TLS 继承与重复调用只读幂等，强制确认门；证据与边界见 `docs/mysql-replica-switch-2026-11.md`）、`mysql.schema_snapshot` / `pg.schema_snapshot`（**变更前把目标表的定义取进 run 证据**：MySQL 走 `SHOW CREATE TABLE`、PostgreSQL 走 information_schema/pg_catalog 内省——不是 pg_dump 输出，捕获首行就写明；两者都只读、`Changed=false`、不生成 undo）；`pg.schema_snapshot_ddl/full + pg.schema_restore` 另提供真实 PostgreSQL 整表 DDL/行基线恢复，纯 DML 可显式恢复现存表，混合 DDL+DML 按表同时捕获 schema/full 负载并按「先 schema 还原后行恢复」顺序回滚，组外依赖和表外副作用 fail-closed；`pg.schema_undo` / `pg.schema_undo_apply` 对现存表就地生成并执行逆变换（仅列/索引增删子集，其余改动拒绝），回滚不再只会重建缺表（边界见 `docs/pg-schema-restore-2026-11.md`）；不可逆动作（含 replica_switch/pt_osc）在 plan 生成时自动标记并路由到高危审批（R2/R4 全链路接线）
- **资源沙箱**：Linux 下 cgroup v2 硬限制插件内存/CPU；墙钟超时全平台兜底
- **集群模式**：PostgreSQL 共享存储 + 持久化成员注册（心跳/stale 检测）+ 租约式分布式锁（过期自动可抢占）保证数据一致性；**在途变更故障接管**——执行节点崩溃后其运行中变更由执行租约（epoch 围栏）与 leader 接管循环收敛至 `interrupted` 终态（审计留痕、永不重跑副作用，`RetryChange` 显式重驱动）；**跨节点调度**——leader 将已批准 run 分派给空闲 worker 节点水平执行（run 级分派，loopback 通道已验证收敛到终态 + 审计证据）
- **高可用边界（必读）**：集群模式**不是**自带 HA——需要外部 PostgreSQL；不做 PG 选主/复制/fencing，不做多机房；接管只把在途 run 收敛到 `interrupted`、**不续跑**；快照默认在执行节点本地盘/emptyDir（跨节点不可见），可配共享 RWX 卷（`cluster.snapshotClaimName`）；`interrupted` 不接受 `RollbackChange`，只走 `RetryChange`（重驱动，可能整批重跑，非幂等步骤须谨慎）。逐项矩阵见 [`docs/ha-capability-matrix.md`](docs/ha-capability-matrix.md)
- **合规交付**：`levee audit report` 一键生成时间窗合规报告（HTML 自包含：变更清单+审批链+哈希链验证结论+回滚记录），监管/审计离线可读
- **ChatOps 审批桥**：`notify.chatops.*` 配置启用后，审批创建/决策事件投影到钉钉/飞书/Slack webhook bot（三平台适配器 + 扇出观察者槽位，与 Jira 镜像并存）；**默认关闭**（零装配），启用时每个 bot 的 name/webhook_url 缺失会拒绝启动并指名 bot；bot 生命周期由 serve 管理（启动即订阅、退出即停止）
- **安全默认**：auth 启动门禁、CORS 默认拒绝、限流、请求 ID 追踪、TLS 支持

### 能力可达性

上面的特性列表混着两种状态：**已接入 `levee` 二进制**，和**包已实现、包内测试完备、
但没有任何生产调用方**。这两件事对用户完全不同，所以单列。判定口径是可复现的：

```bash
# 二进制真实链入了哪些包（非测试构建）：
go list -deps ./cmd/levee | grep '^github.com/nexus/levee/internal'
# 某个包有没有生产调用方（去掉包自身的测试；结果为 0 即只有包内自测）：
grep -rl 'nexus/levee/internal/compat"' --include='*.go' . \
  | grep -v _test.go | grep -v '^./internal/compat/'
```

**`internal` 包已全部链入 `cmd/levee`**（`docgen` 是 CI 工具，不算）：2026-10 的逐包处置把历史上"库就绪、产品不可用"的 8 个包全部收口——接线 4 个（`diagnosis/llm_diag`、`recommend/feedback`、`notify/chatopsbridge`、`diagnosis/topology`）、补 CLI 入口 1 个（`compat` → `levee import ansible`）、平台集成 1 个（`opsmesh` → 结果回传）、按定位退役 2 个（`recommend/rag`、`internal/scheduler`）。逐包去向与证据见 `docs/product-roadmap.md` 的「未链入包逐包处置」行与各 PR。

其中三处值得单独说明：

- **`diagnosis/topology`（APM 拓扑）**：SkyWalking / Pinpoint 采集器接到诊断管线的**影响半径阶段**（`diagnosis.topology.*`，默认关）——拉取服务调用图、对目标所在服务分析上下游与不健康边（`ImpactRadius`），以 `service` 类 Findings 进入诊断报告；图谱里没有该目标是静默跳过而非报错。
- **`compat`（Ansible 导入）**：`levee import ansible <playbook> [--out f]` 做**纯翻译**——状态感知映射、无忠实动作 fail-closed 拒绝、产出经 `MarshalWorkflow` 发出并**先过 compile 严格模式的两道门**（parse + validate）再落盘，保证输出可编译；不执行、不建变更。
- **`opsmesh`（平台集成，两个方向都接线）**：按平台源码核实的真实契约（设计文档 §6.3 的 `service` 寻址只是草案）。**结果回传**（`opsmesh.*`，默认关）：带 `alert_id` 的告警驱动修复在终态 POST `/api/v1/alerts/{id}/resolution`——如实登记的平台缺口：平台目前只有 `ack`/`silence`，尚无 `resolution` 端点，上报会 404（记 warn、非致命）；改用 `ack` 被否决（不带结果载荷且会压制平台升级语义，属平台侧策略）。**拉取**：`GET /api/v1/catalog/topology`（目录图，节点带 status/metadata）与 `POST /api/v1/prometheus/query`（PromQL 透传）——诊断影响半径阶段可配 `provider: opsmesh`（host→节点的匹配在客户端经 name/metadata 值包含完成，无需平台侧寻址），操作员也可直接 `levee opsmesh topology|metrics` 查询。

## 快速开始

```bash
# 构建
make build

# 运行
./levee --help

# 模板库初始是空的（`template list` 返回 "No templates found."），
# 所以先建模板；参数要用 --params 以 JSON 显式声明：
./levee template create --name nginx-reload \
  --content 'name: nginx-reload
version: "1.0"
target:
  type: host
  query: "role=web"
steps:
  - name: reload-nginx
    action: shell.exec
    args:
      cmd: systemctl reload {{.service}}' \
  --params '[{"name":"service","type":"string","required":true}]'

# 从模板实例化一个变更（产出 draft，等计划与审批）
./levee new nginx-reload --params service=nginx

# 查看变更
./levee list
./levee show <run-id>

# 生成计划（目标主机要先在清单里：`levee target import --file inv.yaml`）
./levee plan <run-id> --targets web-1
```

以上五步在本仓库实测通过（2026-10-04，临时数据目录 + 一台 `web-1` 清单）：
`template create` 与 `new` 均 exit 0，`new` 输出 `run_id: run-…` 与渲染后的
`content`，`plan` 输出 `Plan for run …: 1 batch(es)` 与
`plan persisted and hash-bound`。

**`template create` 不会解析 `--content` 里的 `params:` 块**——参数必须经 `--params`
以 JSON 数组显式传入（实例化按记录里的 `tmpl.Parameters` 校验，
`internal/template/instantiate.go:120-127`；`examples/templates/*.yaml` 因此只是
工作流正文，参数在那里另写一份）。

**`levee new` 在写库之前把渲染结果过 `levee compile --strict` 的两道门**（解析 +
结构校验），并拒绝仍留着 `{{.参数}}` 占位符的模板；任一条不过就 `exit 2` 且**一条
run 都不建**。此前它会照常建出 draft，缺陷要到 `levee plan` 才现身，报的是
`LE001: cannot unmarshal !!str 'nginx-reload' into dsl.yamlWorkflowRaw`——既不提模板，
也不提真正的原因。同理 `examples/templates/patch-rolling.yaml` 早前是 `workflow:` 信封
+ `params:` 块的旧方言（那种形状没有任何代码读，模板库只认 `<name>.json`），现已按
现形重写，并被 `TestShippedExamplesCompile` 一并编译；它声明了 02:00-04:00 UTC 窗口，
窗口外 `plan` 会按规范 §4.2 拒绝（实测 `FailedPrecondition: change window is closed`）。

### 启动 API 服务

```bash
# 生产模式：必须提供 token（或设置 LEVEE_TOKEN 环境变量）
./levee serve --token <your-secret>

# 开发模式：跳过认证门禁（仅本地调试）
./levee serve --insecure

# 可选：CORS 白名单、限流、网关监听地址
./levee serve --token <secret> --cors-origin https://ops.example.com --rate-limit 200 --rate-burst 400 --http-addr :8080

# 执行引擎（默认关闭）：开启后 PlanChange 生成并持久化真实计划、
# ApplyChange 经 SSH/WinRM 通道真正执行被批准的计划（失败时对已声明的补偿执行回滚，见 docs/recovery-capability-matrix.md）。
# 关闭时两个入口行为不同，别按同一个心智模型写脚本：
#   · ApplyChange RPC 明确拒绝（FailedPrecondition "no engine wired"），不碰状态机；
#   · CLI `levee apply` 不拒绝——它把 run 置为 running 后 exit 0，并打印
#     "apply is status-only (no batches executed)"、JSON 里带 engine_wired:false。
#     所以 CLI 的 exit 0 只代表"没有报错"，不代表"执行过任何批次"。
# 并发执行上限 --engine-max-parallel-runs（默认 4，超出的 apply 快速失败）；
# slo 验证门禁需 --engine-gate-prometheus 提供 Prometheus 地址，缺省则 slo 门禁 fail-closed。
# 目标凭据解析依赖 LEVEE_MASTER_PASSWORD 环境变量（未设置时通道匿名拨号并输出警告）。
./levee serve --token <secret> --engine-enabled
```

无 token 且未传 `--insecure` 时服务拒绝启动；无 TLS 时输出明文传输警告。

**提交审批需要能识别到人的凭据**：`approve` / `reject` 的投票人取自已认证主体，不接受
请求里自报的名字——共享 `--token` 只证明"部署内部有人"，不足以支撑一条审批记录。需要
审批请配置命名令牌（`server.auth_tokens`，每个令牌绑定一个身份）或 SSO / OIDC；
`--insecure` 只放宽**传输**（允许明文端口/自签证书），**不放宽审批主体**：`approve` / `reject`
一律取自可验证的认证主体，所以 `--insecure` 下没有命名令牌或 SSO/OIDC 身份时，投票返回
401；CLI 本地模式是另一回事（进程内调用即权威，不经 HTTP 主体）。

**治理动作会按策略准入**：配了权限矩阵（`permissions.yaml`，用 `levee team add` /
`rbac grant` 维护）的部署，`apply` / `rollback` / `approve` / `reject` 还会再问一次
策略——矩阵决定"这个队能在哪些环境活动"，角色树（`roles.yaml`，`levee user add`
里的 role）决定"在这些环境里能做什么"。没有矩阵的部署不受影响（启动会 WARN 明示
未启用）。排查一次拒绝用 `levee authz explain --subject <你> --env <环境> --action apply`，
它会打印解析到的队/角色、命中的判定轴与拒绝原因。

健康探针：标准 gRPC health service（`grpc.health.v1`）；REST 网关（默认监听
`:8080`，可用 `--http-addr` 调整）提供 `/healthz`——在服务注册完成前返回
503 `{"status":"unavailable"}`，`serve` 启动流程会自动注册服务，正常运行时为 200。

## 项目结构

```text
levee/
├── cmd/levee/              # CLI 入口
├── internal/
│   ├── engine/             # 工作流引擎
│   ├── executor/           # 模块执行器 (file/pkg/shell/svc/user/mysql/pg)
│   ├── channel/            # 通道抽象层 (SSH/WinRM)
│   ├── plugin/             # 插件系统 + cgroup 沙箱
│   ├── approval/           # 审批服务
│   ├── audit/              # 审计哈希链 (WORM)
│   ├── state/              # SQLite / PostgreSQL 存储
│   ├── plan/               # plan 生成与哈希锁定
│   ├── rollback/           # 回滚协议
│   ├── verify/             # 验证门禁
│   ├── batch/              # 批次控制
│   ├── lock/               # 互斥锁
│   ├── credential/         # 凭据管理
│   ├── template/           # 模板库
│   ├── compat/             # playbook 导入层（执行器已去莠删除，见"能力可达性"）
│   ├── dsl/                # YAML 子集解析 (LEVEELang)
│   ├── sqlreview/          # SQL 审核规则引擎（内置能力）
│   ├── notify/             # 通知
│   ├── config/             # 配置管理
│   ├── permission/         # RBAC 权限
│   ├── pause/              # 全局暂停
│   ├── grpc/               # gRPC 服务 + REST 网关
│   ├── web/                # Web UI
│   ├── cluster/            # 集群模式
│   ├── tenant/             # 多租户隔离（默认关闭，见 config.example.yaml 的 tenant 段）
│   ├── drift/              # 漂移检测
│   ├── calendar/           # 变更日历
│   ├── chatops/            # ChatOps 集成
│   ├── agent/              # agent
│   ├── alert/              # 告警网关 (Zabbix/Nagios 适配)
│   ├── diagnosis/          # 诊断引擎 (拓扑分析/LLM 推理)
│   ├── recommend/          # AI 推荐 (LLM 混合模式/反馈学习) — 产出 LEVEELang 草稿
│   ├── opsmesh/            # OpsMesh 平台集成
│   └── conversation/       # 对话引擎
├── configs/                # 配置文件示例
├── docs/                   # 设计文档 + 发布说明
├── examples/               # 示例工作流/模板/插件
├── tests/                  # 集成/E2E 测试
└── scripts/                # 脚本
```

## 文档

| 文档 | 说明 |
|---|---|
| [docs/quickstart.md](docs/quickstart.md) | 快速上手指南 |
| [docs/product-positioning.md](docs/product-positioning.md) | 产品定位（它是什么 / 不是什么 / 边界） |
| [docs/ui-blueprint.md](docs/ui-blueprint.md) | UI 蓝图（导航、线框、关键交互） |
| [docs/product-roadmap.md](docs/product-roadmap.md) | 产品路线图（代码 / 可视化 / 交互 / 运营四层） |
| [docs/levee-design.md](docs/levee-design.md) | 完整设计文档 |
| [docs/leveelang-spec.md](docs/leveelang-spec.md) | LEVEELang DSL 规范 |
| [docs/levee-api.md](docs/levee-api.md) | CLI 命令与 API 设计 |
| [docs/cli-reference.md](docs/cli-reference.md) | CLI 参考手册 |
| [docs/deployment.md](docs/deployment.md) | 生产部署与升级手册（含 §14 Helm、§15 交付检查单） |
| [deploy/README.md](deploy/README.md) | 交付物索引：裸金属一键安装 / systemd 单元 / Helm chart / 镜像来源 |
| [docs/scenario-cross-region-ops.md](docs/scenario-cross-region-ops.md) | 场景方案：中大型集团跨区域数据同步与运维的变更治理 |
| [docs/security-audit.md](docs/security-audit.md) | 安全审计与部署安全声明 |
| [docs/agent-board.md](docs/agent-board.md) | 多 agent 并行时的协作留言板格式（含校验器用法） |
| [docs/opsmesh-integration-design.md](docs/opsmesh-integration-design.md) | OpsMesh 集成设计 |
| [docs/release-notes/](docs/release-notes/) | 各版本发布说明 |
| [CHANGELOG.md](CHANGELOG.md) | 变更日志 |

## 技术栈

- Go 1.26+（静态编译，单二进制）
- SQLite（嵌入式，零依赖）/ PostgreSQL（集群模式可选）
- SSH: golang.org/x/crypto/ssh
- WinRM: masterzen/winrm
- gRPC + protobuf（REST 网关同进程反代）
- CLI: cobra

## 安全说明

- `serve` 默认要求认证 token，`--insecure` 仅限开发环境
- CORS 默认拒绝所有跨域，需显式白名单
- 内置限流（默认 200 rps）与请求 ID 全链路追踪
- 密码等敏感参数经临时文件传输，不出现在进程 argv
- Linux 插件受 cgroup v2 内存/CPU 硬限制约束
- CI 集成 gosec（静态扫描）+ trivy（镜像 CVE 扫描）

详见 [docs/security-audit.md](docs/security-audit.md)。

## 开发

前置条件：

- **Go 1.26+**（`go.mod` 钉住 `go 1.26.12`）；`make lint` 另需 `golangci-lint` v2.13（与 CI 同一版本，版本漂移会静默改变门禁口径）。
- **`-race` 需要 cgo**：`make test` 跑 `go test -race`，本机若报 `-race requires cgo` 先 `export CGO_ENABLED=1`。
- **前端检查只在改 `web/` 时需要**：`make build` 编译的是已提交的 `internal/web/dist`，**不需要 node/npm**；只有改了前端源码才需先 `make web`（= `cd web && npm ci && npm run build`，会把产物刷进 `internal/web/dist`）。注意 `web/src` 必须是 LF 行尾（CRLF 会让 vite chunk hash 与 CI 不一致，`make web` 会前置拒绝）。
- **PG-gated 测试**：`cluster` / `dispatch` / `takeover` / `backup` 等数据库腿在本地无 `LEVEE_PG_TEST_DSN` 时跳过（本地覆盖率为 0 属正常，CI integration 腿提供 DSN）。

```bash
make lint      # 静态检查
make test      # 单元测试（含 race + 覆盖率）
make build     # 构建（无需 node/npm）
make cross-build  # 跨平台编译

make web       # 前端构建（仅改 web/ 时需要；npm ci + vite build）
make test-integration  # PG 集成测试（需 LEVEE_PG_TEST_DSN 指向可达 PostgreSQL）
make test-e2e  # e2e（tags=e2e）

# 单包 / 单测 / 覆盖率
go test ./internal/channel/local/            # 单包
go test -run TestProbe ./internal/targetcap/ # 单测
go test -cover ./internal/dispatch/          # 单包覆盖率

# 真实 PostgreSQL 回放（需本地 PG 实例；脚本自带起栈/清理）
python3 scripts/replay_pg_schema.py --suite pg-fulldb
```

## 版本

当前版本 v1.27.0-rc.4。MVP (3 个月) -> V1 (6 个月) -> V2 (12 个月)

详见 [docs/mvp-tasks.md](docs/mvp-tasks.md) 与 [CHANGELOG.md](CHANGELOG.md)。
