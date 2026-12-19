# LEVEE · 非云原生基础设施变更流水线引擎 — 设计文档

| 元信息项 | 内容 |
| --- | --- |
| 文档标题 | LEVEE · 非云原生基础设施变更流水线引擎 — 设计文档 |
| 文档类型 | 设计文档（评审稿） |
| 版本 | v1.0 |
| 日期 | 2026-08-15 |
| 性质 | 评审稿，待评审委员会确认 |
| 定位 | LEVEE = Lifecycle Enforcement & Verification Engine |
| 适用范围 | 非云原生基础设施变更治理 |
| 评审状态 | 待评审 |

---

## 执行摘要

LEVEE 是面向非云原生基础设施的变更流水线引擎：把"改一台主机 / 数据库 / 网络设备 / 中间件"从手工命令和线性 playbook，升级为"计划 → 审批 → 分批执行 → 验证门禁 → 自动回滚 → 审计留痕"的完整闭环，默认无代理、CLI 优先。

与 ArgoCD / Flux 分层互补：ArgoCD / Flux 管 K8s 集群内（云原生层），LEVEE 管 K8s 集群外（非云原生基础设施层），各管一摊，企业同时使用可覆盖全资产变更治理。

核心价值链：定义变更（LEVEELang / 模板）→ 预检 → 审批 → 分批执行 → 验证 → 回滚 → 审计。

落地节奏：MVP（3 个月，单二进制零依赖，兼容层进首版保证"第一天能干活"）→ V1（6 个月，LEVEELang 编译期 / SLO 门禁 / 多通道）→ V2（12 个月，Agent 模式 / 事件驱动规则引擎）。

---

## 第1章 定位与边界

### 1.1 一句话定位

LEVEE 是面向非云原生基础设施的变更流水线引擎。

它把"改一台主机 / 数据库 / 网络设备 / 中间件"这件事，从 SSH 直连敲命令、Ansible 线性 playbook、堡垒机人工点选，升级为一条带计划、审批、分批、验证、回滚、审计的完整闭环流水线，且默认无代理、CLI 优先、可嵌入现有 CI / CD 与 ITSM。

### 1.2 为什么要和云原生层分开

云原生层（K8s 集群内）与非云原生基础设施层（K8s 集群外）在资源模型、变更语义、回滚机制、安全边界上存在结构性差异，强行用一套引擎同时管理两层会带来语义污染与责任模糊。

表：云原生层与非云原生基础设施层对照表

| 维度 | 云原生层（K8s 集群内） | 非云原生基础设施层（K8s 集群外） |
| --- | --- | --- |
| 资源模型 | 声明式 CRD / GitOps，最终一致 | 命令式动作 + 状态快照，过程可逆 |
| 变更单位 | manifest / Helm release | 主机配置、数据库 schema、防火墙规则、中间件参数 |
| 执行通道 | kube-apiserver（集群内） | SSH / WinRM / 厂商 API / Agent |
| 回滚机制 | 上一版本 manifest 重新 apply | 显式快照 + 按批逆序 undo |
| 幂等性 | 控制器调谐保证 | 需要在动作层显式实现 |
| 状态来源 | etcd | 主机文件系统 / 数据库 / 设备运行配置 |
| 失败半径 | 单 Pod / 单副本 | 单台主机 / 单库 / 单链路 |
| 审批语义 | 通常合并即生效 | 强人工审批 + 分批 + 验证门禁 |
| 典型工具 | ArgoCD / Flux / Helm | Ansible / SaltStack / 堡垒机 / 自研脚本 |

分开的原因：

1. 资源模型不同：云原生层是"声明 + 调谐"，非云原生层是"动作 + 快照"，强行统一会让 DSL 既要表达 desired state 又要表达 action sequence，语义膨胀。
2. 执行通道不同：云原生层走 kube-apiserver，非云原生层走 SSH / WinRM / 厂商 API，连接治理、限速、跳板机策略完全不同。
3. 回滚语义不同：云原生层回滚 = 重新 apply 旧 manifest，非云原生层回滚 = 按动作逆序执行 undo + 校验快照。
4. 安全边界不同：云原生层 RBAC 在集群内闭环，非云原生层必须穿越堡垒机 / 4A / 网络隔离区，凭据治理和审计链路独立。
5. 客户心智不同：云原生团队习惯 GitOps，传统运维团队习惯审批 + 分批 + 验证，强行统一会两边都不顺手。

### 1.3 与 ArgoCD / Flux 的关系

LEVEE 与 ArgoCD / Flux 是并列互补关系，不是替代关系。两者管辖层不重叠，企业可同时部署。

表：LEVEE 与 ArgoCD / Flux 对照表

| 维度 | ArgoCD / Flux | LEVEE |
| --- | --- | --- |
| 管辖层 | K8s 集群内 | K8s 集群外 |
| 资源模型 | GitOps + manifest | LEVEELang + 动作序列 |
| 执行通道 | kube-apiserver | SSH / WinRM / 厂商 API / Agent |
| 变更单位 | application / Helm release | workflow（含多 step、多 batch） |
| 回滚 | 上一 revision 重新 sync | 快照 + 按批逆序 undo + 回滚后验证 |
| 审批 | ArgoCD Approval / Flux 人工 sync | 内置三级审批（标准 / 高危 / 紧急） |
| 分批 | 不原生支持（需 Helm hook 模拟） | 一等公民，批次边界显式 |
| 验证门禁 | PostSync hook | 内置 4 类门禁 + SLO 时序 |
| 状态来源 | etcd | 内部 store + 目标机快照 |
| 无代理 | 不适用（集群内） | 默认无代理 |
| 典型场景 | 应用发布、配置同步 | 主机补丁、DB schema、网络策略、中间件参数 |

边界明确：

- LEVEE 不管 K8s 集群内资源（Pod / Deployment / Service / ConfigMap / CRD）。
- ArgoCD / Flux 不管 K8s 集群外资源（主机 / 数据库 / 网络设备 / 中间件）。
- 两者通过 webhook 互触：ArgoCD sync 完成后可触发 LEVEE 跑前置预检（如 DB schema 已就绪），LEVEE apply 完成后可触发 ArgoCD sync（如主机配置已变更，应用需重启）。

### 1.4 目标客户画像

表：目标客户画像表

| 客户类型 | 占比 | 核心诉求 | LEVEE 价值 | 是否目标客户 |
| --- | --- | --- | --- | --- |
| 金融 / 电信 / 制造 / 政企 / 能源 | ~70% | 强审批、分批、可回滚、审计留痕、堡垒机集成 | 直接命中，核心客户 | 是，核心 |
| 互联网中大型 | ~20% | 自动化、可观测、与现有 CI / CD 集成 | 命中，作为 Ansible 的下一代替代 | 是，次要 |
| 全云原生头部 | ~10% | 全部资产已在 K8s / ArgoCD | 不命中，LEVEE 管的那摊他们没有 | 否，不是目标客户 |

### 1.5 不做什么

明确边界与不做的内容，避免范围蔓延。

表：不做什么清单

| 不做项 | 原因 | 谁来做 |
| --- | --- | --- |
| K8s 集群内交付 | ArgoCD / Flux 已是事实标准 | ArgoCD / Flux |
| Helm / Kustomize 渲染 | 属于云原生层资源模型 | Helm / Kustomize |
| 服务网格（Istio / Linkerd） | 属于集群内流量治理 | Istio / Linkerd |
| K8s Operator 开发 | 属于集群内扩展机制 | Operator SDK |
| 容器镜像构建 | 属于 CI 阶段，已有 Kaniko / BuildKit | CI 工具 |
| SLO 平台本身 | LEVEE 只消费 SLO 指标做门禁，不自己产 SLO | Prometheus / SLO 平台 |
| 日志平台本身 | LEVEE 只产出变更日志，不做日志分析 | ELK / Loki |

---

## 第2章 背景与动机

### 2.1 非云原生基础设施现状

非云原生基础设施仍是企业核心生产力的载体，尤其在金融、电信、制造、政企、能源行业，核心账务、核心网、工控系统跑在物理机 / 裸金属 / 传统数据库 / 专有网络设备上。

表：6 类资产现状与痛点对照表

| 资产层 | 典型变更 | 现状工具 | 痛点 |
| --- | --- | --- | --- |
| 计算层（物理机 / 虚拟机 / 裸金属） | OS 补丁、内核参数、sysctl、fstab、用户 / 组 | Ansible / 脚本 / 堡垒机 | 无审批、无分批、无验证门禁、回滚靠人记 |
| 存储层（SAN / NAS / 本地盘） | LVM、挂载、配额、FS 扩容 | Ansible / 厂商 CLI | 动作不可逆、无快照、误操作无回滚 |
| 网络层（路由 / 交换 / 防火墙 / LB） | ACL、路由策略、BGP 邻居、VIP | 厂商 CLI / NetBox + 脚本 | 配置语法异构、无统一 DSL、变更窗口硬约束 |
| 数据库层（MySQL / PostgreSQL / Oracle / Redis） | schema 变更、参数调优、主从切换、扩容 | 手工 SQL / pt-online-schema-change / 自研 | 大表 DDL 阻塞、无 SLO 门禁、回滚代价高 |
| 中间件层（Kafka / ZooKeeper / Nginx / Tomcat） | topic / partition / 配置 / 限流 | 厂商 API / 脚本 | 配置散落、无版本、无关联变更追踪 |
| 安全设备（IDS / IPS / WAF / 4A / 堡垒机） | 规则下发、策略变更 | 厂商 API / 人工 | 高危变更无门禁、审计断链 |

### 2.2 现有工具为什么不够

表：现有工具缺失项对照表

| 工具 | 强项 | 缺失项 |
| --- | --- | --- |
| Ansible | 无代理、模块化、生态成熟 | 无审批、无分批一等公民、无验证门禁、无 SLO 门禁、回滚靠 ignore_errors + 手写、无审计哈希链、线性 playbook 难表达批次边界 |
| SaltStack | 事件驱动、快 | Master 单点、无审批、无验证门禁、生态萎缩 |
| 堡垒机 | 4A 合规、审计录像 | 无自动化、无分批、无验证、无回滚、人工点选效率低 |
| ITSM 工单 | 流程合规、审批留痕 | 不执行、与执行层断链、工单状态与实际变更状态不一致 |
| 自研脚本 | 贴合业务 | 不可维护、无审计、无回滚、人员单点 |

### 2.3 事故驱动

近年几起高影响事故都指向同一类根因：变更缺乏门禁、缺乏分批、缺乏回滚、缺乏审计。

表：事故与 LEVEE 对应设计对照表

| 事故 | 时间 | 根因 | LEVEE 对应设计 |
| --- | --- | --- | --- |
| GitHub 2023-05 数据库主从切换事故 | 2023-05 | MySQL 主从切换中 relay log 不一致，无切换前 SLO 门禁 | D4 验证门禁 pre_apply / post_batch / grace_period 三段时序，主从切换前强制 SLO 查询 |
| CrowdStrike 2024-07 蓝屏事故 | 2024-07 | 单批次全量下发通道规则，无分批、无金丝雀、无回滚 | D5 批次一等公民 + D4 不可逆操作标记 + 强制金丝雀批次 + 自动回滚 |
| 腾讯 AIOps 复盘（自愈误触发） | 多次 | 自愈规则误触发，扩大变更半径 | D6 自愈默认关、双触发显式开关、自愈变更走完整审批闭环 |

---

## 第3章 设计原则

### 3.1 继承的优点（从 Ansible）

LEVEE 不重新发明轮子，从 Ansible 继承以下已被验证的优点：

1. 无代理默认：通过 SSH / WinRM / 厂商 API 直连目标机，不在目标机常驻 Agent，降低入侵面与运维负担。
2. 声明式 + 幂等契约：每个动作模块声明 desired state，重复执行结果一致，幂等性由模块保证而非外层重试。
3. 模块化动作库：变更动作以 module 形式封装，可复用、可测试、可版本化，社区可贡献。
4. 标签选目标：通过 `--tags` / `--limit` / 主机清单 + 动态分组选择目标集，灵活圈选变更范围。
5. 推模式即时生效：变更由控制端主动推送，不依赖目标机轮询，生效时序可控。

### 3.2 八条设计红线

红线是 LEVEE 在任何迭代中都不能突破的硬约束，每条都有对应验收机制。

表：八条设计红线与验收机制对照表

| 编号 | 红线 | 验收机制 |
| --- | --- | --- |
| R1 | 默认无代理 | 首版不引入任何目标机常驻进程；Agent 模式（V2）作为可选增强，不作为默认 |
| R2 | 变更必须可回滚 | 每个 workflow 提交时强制带 rollback plan；不可逆操作显式标记并要求白名单 |
| R3 | 变更必须可审计 | 每次 apply 产出 trace + 哈希链，写入 WORM 存储，不可篡改 |
| R4 | 高危变更必须人工审批 | 高危 workflow 不允许 auto-approve，审批人不能是发起人 |
| R5 | 分批执行必须有验证门禁 | 批次间默认插入 post_batch 门禁，门禁失败阻断后续批次 |
| R6 | 语言必须类型安全 | LEVEELang 在编译期做类型检查，运行期不再做隐式类型推断 |
| R7 | 失败必须可定位 | 每个动作产出结构化日志 + 目标机上下文快照，失败可重放 |
| R8 | 兼容层不能污染核心 | 兼容逃生舱独立模块，不引入核心路径依赖，可独立卸载 |

---

## 第4章 核心设计 D1-D9 + D12

> 编号说明：D10（自愈触发器）和 D11（多集群联邦编排）在原 OpsChain 设计中存在，LEVEE 精简时移除——自愈与 LEVEE"变更流水线"定位不符（自愈是运行时闭环，非变更闭环），多集群联邦属于云原生层（ArgoCD/Flux 已覆盖）。详见附录B 精简移除清单。

### 4.1 D1 执行通道重做

#### 4.1.1 痛点

Ansible 的 SSH 通道在以下场景失效：

- 大规模并发时 SSH 多路复用抖动，连接复用率低。
- 网络隔离区需穿越跳板机，Ansible 的 ssh ProxyJump 在多跳场景配置复杂且不可观测。
- 交互式命令（如 `mysql >` 提示符、`vty` 配置模式）需会话级独占，连接池复用会污染会话状态。
- 厂商 API（如 F5 BIG-IP REST、华为 eNSP）非 SSH，Ansible 需写成 module，缺乏统一连接治理。

#### 4.1.2 机制

执行通道抽象为统一的 `Channel` 接口，下层按通道类型实现，上层编排逻辑不感知通道差异。

#### 4.1.3 连接池策略

连接池按通道类型区分策略，避免不同通道特性互相污染。

表：连接池策略对照表

| 通道类型 | 连接池策略 | 理由 |
| --- | --- | --- |
| SSH（非交互） | 连接池 + 多路复用（ControlMaster） | 命令无状态，复用安全 |
| WinRM | 连接池 + 单连接单命令 | WinRM 协议本身无多路复用 |
| Agent | 连接池 + 长连接 | Agent 维持心跳，复用降低握手成本 |
| 交互式 SSH（mysql / vty / config 模式） | 会话级独占，用完即弃 | 会话有状态（提示符、当前库、配置模式），复用会污染 |
| 厂商 REST API | HTTP 客户端连接池 + token 复用 | 标准 HTTP keep-alive |

#### 4.1.4 目标机抽象层

目标机抽象为 `Target` 接口，统一 5 类通道的连接、执行、收证、断开生命周期。

表：5 类通道及阶段对照表

| 通道 | 建连 | 执行 | 收证 | 断开 |
| --- | --- | --- | --- | --- |
| SSH | ssh handshake + auth | exec / shell | stdout + stderr + exit_code | close session |
| WinRM | WinRM negotiate + auth | run command | stdout + stderr + exit_code | close shell |
| Agent | register + heartbeat | dispatch task | task result | deregister |
| 厂商 API | token / session login | REST call | response body + status | logout |
| 交互式 SSH | ssh + pty | send + expect | prompt match + buffer | close pty |

#### 4.1.5 通道抽象层插件化

通道实现以插件形式加载，核心只依赖 `Channel` 接口，第三方可扩展新通道（如 IPMI、Redfish、自定义 4A 网关）而不修改核心代码。插件通过 `channel.yaml` 声明能力（并发上限、是否支持交互、是否需跳板机），编排器按能力调度。

#### 4.1.6 限速与背压

- 全局并发上限：可配置，默认 100 并发连接。
- 单通道并发上限：按通道能力声明，如交互式 SSH 默认 1。
- 单目标机并发上限：默认 1，避免对同一主机并发执行造成状态竞争。
- 背压：当连接池满或目标机响应超阈值，新任务排队而非拒绝，排队超时按 R7 产出结构化失败。

#### 4.1.7 目标可达性预检

apply 前强制做目标可达性预检：对每个目标机尝试建连 + 执行 `noop`，失败的目标机从批次剔除并产出预检报告，避免 apply 中途因连不上某台主机而批次半成功。

---

### 4.2 D2 语言与体验

#### 4.2.1 痛点

YAML playbook 在以下场景失效：

- 大型 workflow YAML 层级深，编辑易错，IDE 补全弱。
- 缺乏类型系统，变量类型在运行期才暴露错误。
- 条件、循环、批次边界用 Jinja2 模板字符串表达，逻辑与配置混杂，可读性差。
- 跨 workflow 复用靠 `include` / `import`，缺乏显式接口和参数契约。

#### 4.2.2 机制：类型化 DSL LEVEELang

LEVEELang 是 LEVEE 的工作流定义语言，定位为"类型安全的变更 DSL"：

- 静态类型系统：target / window / batch / step / approval 均有显式类型，编译期检查。
- 原生原语：batch / gate / rollback / pause 是一等原语，非模板字符串。
- 模块化：workflow 可声明 input / output，跨 workflow 调用走显式接口。
- 编译期：LEVEELang 编译为 IR（中间表示），IR 再由编排器执行，编译期可做影响面分析、冲突检测、plan 哈希锁定。

#### 4.2.3 变更克隆与模板实例化

- 变更克隆：对历史变更执行 `levee clone <run-id>`，生成可编辑副本，保留原参数与批次结构，用于"上次成功再来一次"。
- 模板实例化：模板带参数占位，实例化时填入具体值（如 `levee new db-migrate --params table=orders,batch_pct=10%`），编译期校验参数完整性。

#### 4.2.4 dry-run

`levee plan --dry-run` 不真正执行，只产出执行计划：目标集、批次划分、影响面、预估耗时、潜在冲突。dry-run 是审批前的前置动作，审批人基于 dry-run 报告决策。

#### 4.2.5 CLI 优先

所有操作均可通过 CLI 完成，不强制 Web UI。CLI 输出结构化（默认 human-readable，`--json` 切换机器可读），便于嵌入 CI / CD 与脚本。Web UI 是 CLI 的可视化层，不引入 CLI 没有的能力。

#### 4.2.6 10 分钟测试门禁

PR 合并前强制跑 `levee test`，10 分钟内完成：单元测试（模块）+ 集成测试（对 mock target）+ Lint（LEVEELang 编译期）。超时即失败，避免长尾测试拖慢迭代。

#### 4.2.7 批次边界处理

批次边界在 LEVEELang 中显式声明，不靠运维心算：

- 按百分比：`batches: [10%, 30%, rest]`。
- 按数量：`batches: [3, 10, rest]`。
- 按标签：`batches: [{tags: [canary]}, {tags: [primary]}, {tags: [edge]}]`。
- 按主机分组：`batches: [{group: az-a}, {group: az-b}]`。

批次间默认插入 `post_batch` 验证门禁，门禁通过才进下一批。

---

### 4.3 D3 状态与漂移（简化）

#### 4.3.1 设计取舍

完整漂移检测（如 ArgoCD 的 sync status）在非云原生层代价高：目标机状态来源异构（文件系统 / 数据库 / 设备运行配置 / 内核参数），全量比对成本高且易误报。LEVEE 采取简化策略：

- 不做主动漂移检测：不周期性扫描目标机与 desired state 比对。
- 只读漂移报告：`levee drift report` 手动触发，对指定目标集做一次性比对，产出报告，不自动纠正。
- 显式删除：`remove` / `unmanage` 是显式动作，需走完整审批闭环，不做"发现漂移自动删除"。

#### 4.3.2 remove / unmanage 语义

- `remove`：从 LEVEE 管理范围移除目标机，并执行清理动作（如卸载已部署配置），需审批。
- `unmanage`：从 LEVEE 管理范围移除目标机，不执行任何动作，仅停止管理，需审批。

两者都产出审计记录，区别在于是否执行清理。

---

### 4.4 D4 变更闭环

变更闭环是 LEVEE 的核心，也是本设计最大章节。闭环覆盖从计划到归档的完整生命周期，每个阶段有明确输入、输出、失败语义。

#### 4.4.1 生命周期

```
plan → 审批 → apply → verify → (回滚 | 归档)
```

表：生命周期阶段输入输出对照表

| 阶段 | 输入 | 输出 | 失败语义 |
| --- | --- | --- | --- |
| plan | workflow + 目标集 + 参数 | 执行计划 + plan 哈希 + 影响面报告 | 阻断，不进审批 |
| 审批 | 执行计划 + 审批人 | 审批决策（通过 / 驳回 / 转授权） | 驳回则回 plan，超时按策略处理 |
| apply | 已审批计划 + plan 哈希 | 快照 + 执行 trace + 批次结果 | 按批次失败分级处理 |
| verify | 执行 trace + SLO 指标 | 门禁结果（通过 / 失败 / 超时） | 失败触发回滚或人工介入 |
| 回滚 | 快照 + 批次结果 | 回滚 trace + 回滚后验证结果 | 回滚失败升级人工 |
| 归档 | 全程 trace + 哈希链 | WORM 审计记录 | 归档失败告警，不阻断闭环 |

#### 4.4.2 plan 阶段

##### 4.4.2.1 目标预检

- 可达性预检：见 4.1.7。
- 权限预检：检查执行账号在目标机上的权限是否满足 workflow 声明的动作集。
- 依赖预检：检查 workflow 声明的目标机依赖（如主从关系、集群拓扑）是否满足。

##### 4.4.2.2 影响面分析

- 直接受影响目标机集合。
- 间接影响：如改主库影响从库、改上游 LB 影响下游服务、改 Kafka topic 影响消费者。
- 影响面报告随 plan 一并提交审批，审批人基于影响面决策。
- **数据库目标表集合（2026-11-16 补，第二条轴）**：目标机集合回答「改哪些机器」，SQL 侧
  还有一条独立的轴——「改哪些表、做哪种操作、有没有整表」。它由 `internal/sqlreview` 在
  与审核发现**同一遍解析**里读出（`sql_review.table_impact`，被 plan_hash 覆盖），进发布单
  与 `levee sqlreview` 输出；只被读到一半的语句（SR-01）**不列入**并标 `incomplete`——那时
  该表是**下界**，不是全集。影响**行数**与**锁时长**属于活库事实（EXPLAIN/统计），本设计
  不外推，见 `docs/blocked-items.md` D-7。

##### 4.4.2.3 冲突检测

- 同目标机同时刻只能有一个 workflow 在 apply（互斥锁，见 4.5.4）。
- plan 阶段检查目标机是否有未完成的相关变更，有则冲突告警。

##### 4.4.2.4 动态目标集处理

目标集可静态声明（主机清单）或动态计算（如"所有 tag=primary 且 az=a 的 MySQL 主库"）。动态目标集在 plan 阶段物化为具体列表并锁定，apply 阶段不再重新计算，避免目标集在 plan 与 apply 之间漂移。

##### 4.4.2.5 plan 哈希锁定

plan 阶段产出 `plan_hash = v2:sha256(workflow + 目标集 + 参数 + 批次划分 + 影响面 + 审批/回滚/门禁/不可逆/风险语义)`。审批基于此版本化哈希，apply 前按 hash 版本校验一致，不一致阻断（防止审批后偷偷改参数或治理要求）。存量裸 64 位 v1 hash 按旧 canonical 继续验证；重新 plan/re-approve 后升级为 v2。

#### 4.4.3 审批阶段

##### 4.4.3.1 分级

表：审批分级对照表

> 枚举值以 `internal/approval` 为权威来源（生成表见 [`docs/leveelang-spec.md` 审批级别表](leveelang-spec.md)，由 `internal/docgen` 生成并在 CI 校验）。本表为设计叙述版。

| 级别 | 枚举值 | 触发条件 | 审批人要求 | 超时 | 超时处理 |
| --- | --- | --- | --- | --- | --- |
| 标准 | `standard` | 默认级别 | 任一有权限审批人（最少 1 人） | 1d | 通知审批人并保持 pending（**不会自动驳回**） |
| 高危 | `high` | 命中高危规则（如删库、主从切换、防火墙全量变更） | 至少 2 人审批，且不能是发起人 | 4h | 升级到 `emergency` 并重新计时 |
| 紧急 | `emergency` | 紧急通道（如线上故障恢复） | 1 人审批 + 事后补审 | 30m | 自动驳回 |

##### 4.4.3.2 超时处理

超时默认驳回，发起人可重新提交。紧急审批超时升级告警（通知 oncall），不自动通过。

##### 4.4.3.3 驳回重提

驳回时需填写驳回理由，发起人基于理由修改后重新提交，新提交生成新 run-id，不复用旧 run。

##### 4.4.3.4 转授权

审批人可将审批权转授权给另一有权限人，转授权记录留痕，被转授权人不能再转授权（避免无限转）。

#### 4.4.4 apply 阶段

##### 4.4.4.1 哈希校验

apply 前强制校验 `plan_hash` 与审批时的哈希一致，不一致阻断。防止审批后 workflow 文件或参数被修改。

##### 4.4.4.2 快照创建

apply 前对每台目标机创建快照（按通道能力，如文件系统快照、数据库 logical backup、设备 running-config 备份）。快照是回滚的依据，快照创建失败则该目标机不进 apply。

##### 4.4.4.3 分批执行

按 plan 锁定的批次划分执行，批次间插入 `post_batch` 验证门禁。批次内并发执行（受 4.1.6 限速约束），批次间串行。

##### 4.4.4.4 主动暂停与恢复

- `levee pause <run-id>`：暂停当前 run，已完成批次保留，未开始批次不进。
- `levee resume <run-id>`：从暂停点恢复，不重跑已完成批次。
- 暂停 / 恢复留痕，需有权限操作。

##### 4.4.4.5 单台重跑

批次内某台失败可单独重跑：`levee retry-host <run-id> <host>`，不影响批次其他主机状态。重跑次数有上限（默认 3），超限升级人工。

##### 4.4.4.6 实时日志

apply 期间实时产出每台目标机的执行日志，CLI `levee logs <run-id> --target <host> -f` 跟随，Web UI 实时流。日志同时写入审计存储。

##### 4.4.4.7 目标机重启处理

部分变更（如内核参数、补丁）需重启目标机才生效。workflow 可声明 `requires_reboot: true`，apply 在该步完成后等待目标机重新可达再继续后续步骤，超时按失败处理。

#### 4.4.5 验证门禁

##### 4.4.5.1 四类门禁

表：四类验证门禁对照表

| 门禁类型 | 检查内容 | 时机 | 失败动作 |
| --- | --- | --- | --- |
| 命令门禁 | 在目标机执行检查命令，期望 exit_code / stdout 匹配 | pre_apply / post_batch / post_apply | 阻断后续 |
| SLO 门禁 | 查询外部 SLO 指标（错误率、延迟、可用性），期望在阈值内 | post_batch / grace_period | 阻断后续 + 触发回滚 |
| 探针门禁 | 调用外部探针端点（如健康检查、 readiness probe） | post_batch | 阻断后续 |
| 人工门禁 | 通知人工确认，等待人工通过 / 驳回 | post_batch（可选） | 超时按策略 |

##### 4.4.5.2 SLO 门禁时序

SLO 门禁分三段时序，覆盖变更前后全窗口：

1. `pre_apply`：变更前查询 SLO 基线，确认变更前系统健康，否则不开始变更。
2. `post_batch`：每批结束后立即查询，确认本批未引入异常，异常则阻断后续批次并触发回滚。
3. `grace_period`：所有批次结束后等待 grace period（默认 5min），再次查询，确认无延迟暴露的异常。

##### 4.4.5.3 重试与超时

- 门禁失败可配置重试（默认 3 次，间隔 10s），避免瞬时抖动误判。
- 重试全失败才判定门禁失败。
- 门禁整体超时（默认 5min），超时判定失败。

#### 4.4.6 回滚协议

##### 4.4.6.1 不可逆操作标记

部分动作天然不可逆（如 `DROP TABLE`、`DELETE FROM`、防火墙 `commit` 后的部分操作）。这类动作在 module 声明 `irreversible: true`，workflow 提交时强制要求：

- 进入白名单（显式允许该不可逆动作在该 workflow 使用）。
- 审批级别强制升高到高危。
- 不可逆判定**不决定**回滚是否执行：回滚 manager 不读该字段，wiring 使用 `WithWhitelistAll`。是否回滚只取决于该 step 的 `rollback` 声明；没有声明就是 compensation gap。见 [`docs/recovery-capability-matrix.md`](recovery-capability-matrix.md)。

##### 4.4.6.2 不受窗口约束

回滚不受原 workflow 的变更窗口约束。即使原窗口已关闭，回滚仍可执行，因为回滚是恢复安全状态，越快越好。

##### 4.4.6.3 白名单 + 快照 + 按批逆序

回滚执行策略：

1. 白名单：只有声明了 rollback plan 的 workflow 才可自动回滚。
2. 快照：按 apply 前创建的快照恢复。
3. 按批逆序：从最后一批向前逐批回滚，每批回滚后做回滚后验证。

##### 4.4.6.4 失败分级

表：回滚失败分级对照表

| 级别 | 含义 | 处理 |
| --- | --- | --- |
| 回滚成功 | 所有批次回滚完成且验证通过 | 归档，通知发起人 + 审批人 |
| 部分回滚 | 部分批次回滚成功，部分失败 | 告警，升级人工，保留已回滚部分 |
| 回滚失败 | 回滚本身失败（如快照损坏） | 紧急告警，立即升级人工，停止自动动作 |

##### 4.4.6.5 回滚后验证

回滚完成后强制跑 verify，确认系统回到变更前状态。回滚后验证失败按回滚失败处理。

##### 4.4.6.6 人工确认归档

回滚完成后不自动归档，需人工确认（确认系统稳定、确认无残留影响）后才归档。避免自动归档掩盖回滚未完全恢复的情况。

#### 4.4.7 全局暂停

`levee pause-all` 暂停所有进行中的 run，用于紧急情况（如全局故障）止血。pause-all 需高权限操作，留痕，恢复需逐个 resume 或 `levee resume-all`。

#### 4.4.8 补充操作

表：补充操作对照表

| 操作 | 命令 | 语义 | 权限 |
| --- | --- | --- | --- |
| 取消 | `levee cancel <run-id>` | 取消未开始批次，已开始批次按策略（等待完成 / 强制中断） | 发起人或管理员 |
| 重试 | `levee retry <run-id>` | 重试失败批次 | 发起人 |
| 单台重跑 | `levee retry-host <run-id> <host>` | 重跑批次内单台主机 | 发起人 |
| 克隆 | `levee clone <run-id>` | 基于历史 run 生成可编辑副本 | 有权限人 |
| 模板 | `levee new <template> --params k=v,...` | 基于模板实例化新 workflow | 有权限人 |
| 关联 | `levee link <run-id> --incident <id>` | 关联变更与 incident | 有权限人 |
| diff | `levee diff <run-id-a> <run-id-b>` | 对比两次 run 的参数与执行计划 | 有权限人 |

#### 4.4.9 失败语义五档

表：失败语义五档对照表

| 档位 | 含义 | 处理 |
| --- | --- | --- |
| retryable | 瞬时失败（如网络抖动），可重试 | 自动重试（默认 3 次） |
| manual_retry | 非瞬时但可重试（如目标机临时不可用） | 不自动重试，等待人工 retry |
| rollback | 失败需回滚（如 SLO 门禁失败） | 触发自动回滚 |
| escalate | 失败需人工介入（如回滚失败） | 升级告警，停止自动动作 |
| fatal | 不可恢复（如快照损坏、审计写入失败） | 紧急告警，停止所有自动动作 |

---

### 4.5 D5 编排

#### 4.5.1 批次一等公民

批次在 LEVEELang 中是一等原语，不是用 `serial: 1` + `when` 模拟的二级特性。批次有显式边界、批次间门禁、批次级暂停 / 恢复、批次级回滚。

#### 4.5.2 DAG

workflow 内步骤按 DAG（有向无环图）编排，支持并行 + 依赖声明，不支持循环（循环用批次 + 重试表达，避免无限循环）。

#### 4.5.3 原生原语

LEVEELang 提供原生原语，非模板字符串：

- `batch`：批次声明。
- `gate`：门禁声明。
- `rollback`：回滚声明。
- `pause` / `resume`：暂停 / 恢复。
- `parallel` / `sequence`：并行 / 串行。
- `try` / `catch`：步骤级错误捕获（catch 内只能声明 rollback 或 escalate）。

#### 4.5.4 互斥锁 TTL

同一目标机同时只能有一个 workflow 在 apply。互斥锁通过分布式锁（集群形态）或本地锁（单机形态）实现，带 TTL（默认 1h，避免持锁进程崩溃后死锁）。锁过期后其他 workflow 可抢占，但抢占前需检查目标机状态确认无残留变更。

---

### 4.6 D6 双触发（简化）

#### 4.6.1 计划触发（**2026-10-28 定档：不做**）

原设计：`levee schedule` 按 cron 表达式定时触发 workflow，用于常规变更窗口（如每周六 02:00 打补丁）。

**定档为不做，理由两条：**

1. **产品定位**（`docs/product-positioning.md` §2）：LEVEE 是**高危变更治理控制平面**，明确写着「**不是** generic workflow / DAG 调度器」。触发一个流程属于平台侧（OpsMesh 已有 schedules、K8s 有 CronJob、CI 有 schedule）；LEVEE 拥有的是「被触发的这次变更如何受治理」。
2. **治理那一半已经在**：`window`（变更窗口，plan 期阻断）+ `calendar`（冻结期）已经实现——它们回答的是「什么时候**允许**改」，这正是治理侧的职责；而「什么时候**发起**」是别人的活。

先例：`internal/scheduler`（agent 任务派发）曾因与已接入的 `internal/dispatch` 职责重叠而被**整包退役**——同一个形状的漂移不在本仓重演。

> 若未来出现**真实消费方**且要求在 LEVEE 内发起定时变更，正确的形态不是 cron 调度器，而是「受治理的定时变更」：外部触发 + LEVEE 强制窗口/审批/审计。届时另立项。

#### 4.6.2 webhook 触发

外部系统（如 ArgoCD sync 完成、Prometheus 告警、ITSM 工单状态变更）通过 webhook 触发 workflow。webhook 带签名校验，避免伪造触发。

#### 4.6.3 自愈默认关

自愈（基于告警自动触发修复 workflow）默认关闭。开启需显式声明，且自愈 workflow 仍走完整审批闭环（紧急审批通道），避免自愈误触发扩大变更半径（对应 2.3 腾讯 AIOps 复盘）。

---

### 4.7 D7 可观测与审计

#### 4.7.1 变更审计

每次 apply 产出完整 trace：

- 每个动作的输入、输出、耗时、目标机上下文。
- 哈希链：每个动作的 hash 包含前一个动作的 hash，形成链式结构，任何中间篡改都会断链。
- WORM 存储：trace 写入一次写多次读存储，不可篡改。

#### 4.7.2 哈希链分片

单次 run 动作量大时，哈希链按批次分片，每批一个子链，子链根 hash 串入主链。避免单链过长影响验证性能。

#### 4.7.3 变更-告警关联

LEVEE 变更 trace 与外部告警系统（Prometheus / Alertmanager）关联：变更时间窗口内的告警自动打上 `levee_run_id` 标签，便于复盘时定位"是不是这次变更引起的"。

#### 4.7.4 效能数据导出

变更效能指标（成功率、耗时、回滚率、门禁失败率）按 workflow / 模板 / 团队维度聚合导出，供 SRE 平台消费。

---

### 4.8 D8 安全与集成

#### 4.8.1 凭据代理

LEVEE 不直接持有目标机凭据，通过凭据代理（如 HashiCorp Vault、CyberArk、自研 4A）按需获取，用完即弃。凭据不落盘、不进 trace、不进日志。

#### 4.8.2 兼容逃生舱

为降低迁移成本，LEVEE 提供兼容逃生舱：

- 兼容层：可导入现有 Ansible playbook 执行，包一层审批 / 门禁 / 审计。
- 风险：兼容层不享受 LEVEELang 的类型安全与编译期检查，作为过渡使用，不推荐长期。

#### 4.8.3 兼容层风险评估

兼容层在每次执行前做风险评估：

- playbook 是否含 `shell` / `command` 等非幂等模块。
- playbook 是否含 `ignore_errors: yes`。
- playbook 是否无对应 rollback。

命中风险项标记为高危，强制升高审批级别。

#### 4.8.4 集成矩阵

表：集成矩阵对照表

| 集成对象 | 集成方式 | 用途 |
| --- | --- | --- |
| ArgoCD / Flux | webhook 互触 | 云原生层与非云原生层联动 |
| Prometheus | query + label | SLO 门禁、变更-告警关联 |
| Vault / CyberArk | 凭据代理 | 凭据治理 |
| ITSM（ServiceNow / Jira） | API | 工单驱动审批、审批留痕同步 |
| 堡垒机 / 4A | 通道插件 | 穿越堡垒机执行 |
| Slack / 飞书 / 钉钉 | webhook | 通知 |
| ELK / Loki | log export | 变更日志归档 |

#### 4.8.5 凭据轮换

凭据代理侧轮换，LEVEE 不感知轮换周期。LEVEE 仅在凭据获取失败时按 R7 产出结构化失败，不缓存旧凭据。

---

### 4.9 D9 通知与协作

#### 4.9.1 对象分级

表：通知对象分级对照表

| 对象 | 通知场景 |
| --- | --- |
| 发起人 | plan 完成、审批结果、apply 进度、apply 完成、回滚触发、回滚完成 |
| 审批人 | 待审批、审批超时预警、驳回后重提 |
| oncall | 紧急审批、回滚失败、fatal 错误 |
| 订阅人（团队） | run 完成、run 失败 |

#### 4.9.2 触发点

通知触发点贯穿闭环：plan 完成、审批待处理、审批通过 / 驳回、批次开始 / 完成、门禁失败、回滚触发 / 完成 / 失败、归档。

#### 4.9.3 渠道

支持 Slack / 飞书 / 钉钉 / 邮件 / webhook，可按触发点 + 对象配置渠道偏好。

#### 4.9.4 回滚通知

回滚触发必通知发起人 + 审批人 + oncall，回滚结果（成功 / 部分成功 / 失败）单独通知，不与 apply 通知合并，确保回滚可见性。

---

### 4.10 D12 部署形态

#### 4.10.1 三种形态

表：部署形态对照表

| 形态 | 适用场景 | 组件 | 高可用 |
| --- | --- | --- | --- |
| 单机 | 小规模（< 1000 目标机）、个人 / 小团队 | 单二进制（含 CLI + server + store） | 无，单点 |
| 集群 | 中大规模（> 1000 目标机）、企业生产 | server 集群 + 共享 store（PostgreSQL）+ 可选 LB | 有，server 无状态水平扩 |
| 气隙 | 强隔离（金融核心、政企涉密） | 单机或集群 + 离线镜像 + 离线凭据代理 | 按规模 |

#### 4.10.2 资源要求

表：部署形态资源要求对照表

| 形态 | CPU | 内存 | 磁盘 | 网络 |
| --- | --- | --- | --- | --- |
| 单机（< 100 目标机） | 2 核 | 2GB | 20GB | 百兆 |
| 单机（100-1000 目标机） | 4 核 | 4GB | 50GB | 千兆 |
| 集群（单节点） | 8 核 | 8GB | 100GB SSD | 千兆 |
| 集群（千级目标机） | 16 核 | 16GB | 200GB SSD | 万兆 |

#### 4.10.3 关键约束

- 单二进制零依赖：MVP 阶段单二进制打包，不依赖外部数据库（内嵌 SQLite），不依赖外部消息队列，降低部署门槛。
- 集群形态 store 必须高可用：store 是 plan 哈希、trace、审计的载体，单点 store 不可接受。
- 气隙形态不依赖任何外部 SaaS：所有集成（凭据代理、SLO 查询、通知）必须支持本地化部署。

---

## 第5章 工作流 DSL（LEVEELang）

### 5.1 设计理念

LEVEELang 的设计理念：

1. 类型安全：编译期检查，运行期不做隐式类型推断。
2. 原生原语：批次、门禁、回滚是一等原语，非模板字符串。
3. 可读性优先：语法贴近运维心智，不追求图灵完备。
4. 模块化：workflow 可声明 input / output，跨 workflow 调用走显式接口。
5. 编译期可分析：编译为 IR，编译期可做影响面分析、冲突检测、plan 哈希锁定。

### 5.2 代码示例

代码示例：数据库 schema 变更（LEVEELang）

> **目标态示例（V1+）**：数据库动作模块**已实现**（`internal/executor/modules/mysql`：`mysql.query` / `mysql.pt_osc` / `mysql.replica_switch`，当前口径见 README「数据库动作模块」一节）；本示例按完整目标态书写，不在 MVP YAML 子集内。

```leveelang
workflow db-migrate-orders {
  input {
    table: string          # 待迁移表名
    batch_pct: percent = 10%  # 首批百分比，默认 10%
    grace_period: duration = 5m  # SLO 门禁 grace period
  }

  target {
    type: "mysql"
    query: "role=primary AND cluster=orders-db"
    # 动态目标集在 plan 阶段物化并锁定
  }

  window {
    start: "02:00"
    end:   "04:00"
    timezone: "Asia/Shanghai"
  }

  batches {
    # 按主库分批，每批一个主库（避免多主库并发 DDL）
    strategy: "one-per-target"
    gate post_batch {
      slo {
        query: "rate(mysql_errors_total[5m]) < 0.01"
        source: "prometheus"
      }
      cmd {
        run: "mysqladmin ping -h {{target.host}}"
        expect_exit: 0
      }
    }
  }

  approval {
    level: high    # schema 变更属高危
    min_approvers: 2
    exclude_initiator: true
    timeout: 4h
  }

  step migrate {
    action: "mysql.pt-online-schema-change"
    args {
      host: "{{target.host}}"
      table: "{{input.table}}"
      alter: "ADD COLUMN status VARCHAR(32) DEFAULT 'active'"
    }
    requires_reboot: false
    irreversible: false
    # 补偿契约声明在被补偿的 step 内（spec §7.1）：workflow 级 rollback
    # 只承载运行态策略，声明补偿内容会被编译期拒绝（LE097）。
    rollback {
      # 白名单回滚：pt-online-schema-change 自带 --reverse 语义
      strategy: "undo-action"
      step undo_migrate {
        action: "mysql.pt-online-schema-change"
        args {
          host: "{{target.host}}"
          table: "{{input.table}}"
          alter: "DROP COLUMN status"
        }
      }
    }
  }

  # 运行态策略：失败即自动回滚，回滚后验证
  rollback {
    on_failure: "auto"
    verify_after: true
  }

  gate post_apply {
    slo {
      query: "rate(mysql_errors_total[{{input.grace_period}}]) < 0.01"
      source: "prometheus"
      wait: "{{input.grace_period}}"
    }
  }
}
```

该示例展示了一个完整的数据库 schema 变更 workflow，包含：

- 类型化 input 声明。
- 动态 target 查询。
- 变更窗口约束。
- 按主库分批 + 批次间 SLO 与命令门禁。
- 高危审批（2 人审批，排除发起人）。
- migrate 步骤。
- migrate 步骤内的白名单回滚补偿契约（带回滚后验证）。
- post_apply SLO 门禁含 grace period。

---

## 第6章 场景覆盖

### 6.1 八个核心场景

表：八个核心场景对照表

| 场景 | 变更类型 | 批次策略 | 关键门禁 | 回滚方式 |
| --- | --- | --- | --- | --- |
| 主机 OS 补丁 | 包升级 | 按 AZ 分批，先 canary 后全量 | 命令门禁（服务健康） + SLO | 快照回滚（包降级） |
| 数据库 schema 变更 | DDL | 按主库逐个 | SLO + 命令（ping） | pt-osc reverse / logical backup |
| 数据库主从切换 | 拓扑变更 | 单批 | pre_apply SLO + post_apply SLO + grace_period | 切回原主 |
| 防火墙规则下发 | 配置变更 | canary + 全量 | 探针（连通性） + SLO（丢包率） | 配置回滚（上一版本） |
| Kafka topic 扩容 | partition 增加 | 按集群 | SLO（消费者 lag） | 不可逆，标记 + 人工确认 |
| Nginx 配置变更 | 配置变更 | 按上游分组 | 命令（nginx -t） + 探针 | 上一配置 reload |
| 中间件参数调优 | 配置变更 | 按实例分批 | SLO + 命令 | 上一参数 + 重启 |
| 紧急故障恢复 | 多动作 | 紧急通道，单批 | 事后补审 | 按动作逆序 |

### 6.2 资产覆盖

表：6 类 20 子类资产覆盖对照表

| 资产层 | 子类 | 典型变更 | LEVEE 覆盖 |
| --- | --- | --- | --- |
| 计算层 | 物理机 | OS 补丁、内核参数 | 是 |
| 计算层 | 虚拟机 | OS 配置、用户管理 | 是 |
| 计算层 | 裸金属 | 固件、RAID、OS | 是 |
| 存储层 | SAN | LUN、掩码 | 是 |
| 存储层 | NAS | 共享、配额 | 是 |
| 存储层 | 本地盘 | LVM、fstab | 是 |
| 网络层 | 路由器 | 路由策略、BGP | 是 |
| 网络层 | 交换机 | VLAN、ACL | 是 |
| 网络层 | 防火墙 | 安全策略、NAT | 是 |
| 网络层 | LB | VIP、健康检查 | 是 |
| 数据库层 | MySQL | schema、参数、主从 | 是 |
| 数据库层 | PostgreSQL | schema、参数 | 是 |
| 数据库层 | Oracle | schema、参数 | 是 |
| 数据库层 | Redis | 配置、主从 | 是 |
| 中间件层 | Kafka | topic、partition、参数 | 是 |
| 中间件层 | ZooKeeper | 配置 | 是 |
| 中间件层 | Nginx | 配置、限流 | 是 |
| 中间件层 | Tomcat | 配置、JVM 参数 | 是 |
| 安全设备 | IDS / IPS | 规则下发 | 是 |
| 安全设备 | 4A / 堡垒机 | 策略变更 | 是 |

---

## 第7章 组件架构

LEVEE 采用 6 层架构，自上而下逐层抽象，层间通过明确接口解耦。

表：6 层架构对照表

| 层 | 职责 | 关键组件 |
| --- | --- | --- |
| L1 接入层 | CLI / Web UI / API / webhook 接入 | CLI、Web Server、API Gateway、Webhook Receiver |
| L2 编排层 | workflow 解析、编译、plan、调度 | LEVEELang Compiler、Planner、Scheduler、Batch Executor |
| L3 闭环层 | 审批、验证门禁、回滚、暂停恢复 | Approval Manager、Gate Manager、Rollback Manager、Pause Manager |
| L4 通道层 | 目标机连接、执行、收证 | Channel Interface、SSH / WinRM / Agent / API / Interactive Plugins |
| L5 状态层 | plan 哈希、trace、快照、互斥锁 | Store（SQLite / PostgreSQL）、Snapshot Manager、Lock Manager |
| L6 集成层 | 外部系统集成 | Vault / CyberArk、Prometheus、ITSM、Notification、WORM Audit |

数据流：

```
用户 → L1 接入层 → L2 编排层（plan）→ L3 闭环层（审批）
  → L2 编排层（apply 调度）→ L4 通道层（执行）→ L5 状态层（trace + 快照）
  → L3 闭环层（验证门禁）→（通过 → 下一批 | 失败 → 回滚）
  → L6 集成层（审计写入 WORM + 通知）
```

图：6 层架构与数据流示意图

```
┌─────────────────────────────────────────────────────┐
│ L1 接入层：CLI / Web UI / API / Webhook              │
└────────────────────────┬────────────────────────────┘
                         ▼
┌─────────────────────────────────────────────────────┐
│ L2 编排层：Compiler / Planner / Scheduler / BatchExec │
└────────────────────────┬────────────────────────────┘
                         ▼
┌─────────────────────────────────────────────────────┐
│ L3 闭环层：Approval / Gate / Rollback / Pause         │
└────────────────────────┬────────────────────────────┘
                         ▼
┌─────────────────────────────────────────────────────┐
│ L4 通道层：Channel Interface + Plugins                │
│   SSH / WinRM / Agent / REST API / Interactive        │
└────────────────────────┬────────────────────────────┘
                         ▼
┌─────────────────────────────────────────────────────┐
│ L5 状态层：Store / Snapshot / Lock                    │
└────────────────────────┬────────────────────────────┘
                         ▼
┌─────────────────────────────────────────────────────┐
│ L6 集成层：Vault / Prometheus / ITSM / Notify / WORM  │
└─────────────────────────────────────────────────────┘
```

---

## 第8章 落地路线图

三阶段交付，每阶段有明确交付物、门禁与不做项。

表：三阶段落地路线图对照表

| 阶段 | 周期 | 交付物 | 门禁 | 不做 |
| --- | --- | --- | --- | --- |
| MVP | 3 个月 | 单二进制零依赖（CLI + server + SQLite）；SSH / WinRM 通道；LEVEELang 基础语法（batch / gate / approval / rollback）；plan / apply / verify / rollback 闭环；命令门禁 + SLO 门禁；审计 trace + 哈希链；兼容层（导入 Ansible playbook）；通知（webhook） | 10 分钟测试门禁；单二进制可在空机器一键跑通；兼容层可导入并执行现有 Ansible playbook | 集群形态；Agent 通道；LEVEELang 编译期类型检查（仅做基础校验）；自愈；Web UI（仅 CLI） |
| V1 | 6 个月 | LEVEELang 编译期类型检查 + IR；SLO 门禁三段时序（pre_apply / post_batch / grace_period）；多通道（Agent / 厂商 API / 交互式）；批次一等公民 + DAG；互斥锁 TTL；集群形态 + PostgreSQL store；Web UI；ITSM 集成；凭据代理（Vault） | 类型检查通过率 100%；SLO 门禁覆盖所有高危 workflow；集群形态 3 节点高可用验证 | Agent 模式（常驻）；事件驱动规则引擎；自愈；气隙形态离线镜像 |
| V2 | 12 个月 | Agent 模式（可选常驻，用于无 SSH 场景）；事件驱动规则引擎；自愈（默认关，显式开）；气隙形态；变更-告警关联；效能数据导出；更多通道插件（IPMI / Redfish） | 自愈触发全部走审批闭环；气隙形态不依赖任何外部 SaaS；规则引擎可灰度 | 不追求图灵完备；不做 K8s 集群内交付；不做 SLO 平台本身 |

---

## 第9章 风险与待验证项

表：风险与待验证项对照表

| 编号 | 风险 / 待验证项 | 影响 | 缓解 / 验证方式 |
| --- | --- | --- | --- |
| K1 | LEVEELang 学习成本 | 运维团队需学习新 DSL，可能抵触 | 兼容层降低迁移门槛；提供 Ansible → LEVEELang 迁移指南；MVP 阶段可只用兼容层 |
| K2 | 通道插件生态 | 非标设备通道需自研插件 | 提供插件 SDK + 文档；首版覆盖 SSH / WinRM / 主流厂商 API |
| K3 | SLO 门禁误判 | SLO 指标抖动导致门禁误判，阻断正常变更 | 门禁重试 + grace period；可配置 SLO 查询聚合窗口 |
| K4 | 回滚不可行 | 部分动作回滚代价高或不可逆（如 Kafka partition 增加） | 不可逆操作标记 + 白名单 + 人工确认；回滚协议显式跳过 |
| K5 | 大规模并发性能 | 单机形态下万级目标机并发可能瓶颈 | 集群形态水平扩；单机形态明确资源上限 |
| K6 | 兼容层污染核心 | 兼容层引入 Ansible 依赖，可能污染核心路径 | 兼容层独立模块，不引入核心路径依赖（R8） |
| K7 | 凭据代理可用性 | 凭据代理故障导致无法获取凭据，变更阻断 | 凭据代理高可用；失败按 R7 产出结构化失败，不缓存旧凭据 |
| K8 | 审计 WORM 成本 | WORM 存储成本高，长期归档压力大 | 按保留策略定期归档；哈希链分片降低单链验证成本 |
| K9 | 审批人可用性 | 审批人不在 / 超时，阻断变更 | 转授权 + 超时升级告警；紧急审批通道 |
| K10 | 双触发误触发 | webhook 误触发导致非预期变更 | webhook 签名校验；触发限速；自愈默认关 |

---

## 第10章 评审议题

以下议题在评审中需明确取舍，每项给出当前倾向与待评审确认点。

表：评审议题取舍对照表

| 编号 | 议题 | 选项 | 当前倾向 | 待确认 |
| --- | --- | --- | --- | --- |
| C1 | LEVEELang 是否支持循环 | A：支持有限循环（for + 上限）；B：不支持循环，用批次 + 重试表达 | B | 是否有场景必须用循环而非批次 |
| C2 | 兼容层保留周期 | A：长期保留；B：V2 后废弃；C：MVP 后即废弃 | B | 兼容层实际迁移完成后是否仍需保留 |
| C3 | 自愈默认开关 | A：默认关（当前）；B：默认开但仅高危 workflow | A | 自愈在客户环境的实际触发频率 |
| C4 | 单二进制 vs 集群形态默认 | A：单二进制为默认，集群为可选；B：集群为默认 | A | MVP 后单机形态实际承载规模 |

---

## 附录A 与原 OpsChain 设计的差异

LEVEE 在原 OpsChain 设计基础上做了精简与聚焦，主要差异：

1. 定位聚焦：从"通用运维编排"聚焦到"非云原生基础设施变更流水线"，明确不管 K8s 集群内。
2. 语言重做：从 YAML + Jinja2 转向类型化 DSL LEVEELang，编译期类型检查。
3. 通道重做：从依赖 Ansible SSH 转向插件化通道抽象，支持 SSH / WinRM / Agent / 厂商 API / 交互式。
4. 闭环强化：plan 哈希锁定、SLO 门禁三段时序、回滚协议显式化、失败语义五档。
5. 状态简化：不做主动漂移检测，只读漂移报告 + 显式 remove / unmanage。
6. 双触发简化：自愈默认关，避免误触发。
7. 部署形态明确：单二进制零依赖（MVP）→ 集群（V1）→ 气隙（V2）。
8. 兼容层引入：兼容逃生舱降低迁移成本，但独立模块不污染核心。

---

## 附录B 精简移除清单（25 项）

以下 25 项在原 OpsChain 设计中存在，LEVEE 精简移除或简化：

表：精简移除清单对照表

| 编号 | 移除项 | 原因 | 替代 |
| --- | --- | --- | --- |
| 1 | 主动漂移检测 | 非云原生层代价高，易误报 | 只读漂移报告 |
| 2 | 自动漂移纠正 | 风险高，需走审批 | 显式 remove / unmanage |
| 3 | 完整 SLO 平台 | 范围过大 | 消费外部 SLO 指标做门禁 |
| 4 | 完整日志平台 | 范围过大 | 产出变更日志，归档到外部日志平台 |
| 5 | K8s 集群内交付 | ArgoCD / Flux 已覆盖 | 不做 |
| 6 | Helm / Kustomize 渲染 | 属云原生层 | 不做 |
| 7 | 服务网格管理 | 属集群内 | 不做 |
| 8 | K8s Operator 开发 | 属集群内扩展 | 不做 |
| 9 | 容器镜像构建 | 属 CI 阶段 | 不做 |
| 10 | 图灵完备 DSL | 复杂度过高 | LEVEELang 不追求图灵完备 |
| 11 | 无限循环 | 风险高 | 用批次 + 重试表达 |
| 12 | 自愈默认开 | 误触发风险 | 默认关，显式开 |
| 13 | 多租户 | MVP 范围外 | V2 再评估 |
| 14 | RBAC 细粒度到字段 | 过度复杂 | RBAC 到 workflow 级 |
| 15 | 变更模板市场 | 范围外 | 内置模板 + 自定义 |
| 16 | 可视化 workflow 编辑器 | 范围外 | LEVEELang 文本编辑 |
| 17 | 移动端 App | 范围外 | Web UI 响应式 |
| 18 | AI 变更建议 | 范围外 | 不做 |
| 19 | 变更影响预测 ML | 范围外 | 影响面分析基于规则 |
| 20 | 多语言 SDK | 范围外 | CLI + API |
| 21 | GraphQL API | 范围外 | REST API |
| 22 | 实时大屏 | 范围外 | CLI + Web UI |
| 23 | 变更回放可视化 | 范围外 | trace 文本回放 |
| 24 | D10 自愈触发器 | 自愈是运行时闭环，非变更闭环，与 LEVEE"变更流水线"定位不符 | 不做（自愈由外部运行时系统负责） |
| 25 | D11 多集群联邦编排 | 属云原生层，ArgoCD / Flux 已覆盖 | 不做 |

> **2026-11-11 辨析（v1.2 之后）**：本表是**原 OpsChain 设计里被 LEVEE 精简移除**的 25 项，与 `product-positioning.md` 的「范围」不是同一张表。定位 v1.2（`a148c4c`）新增的「数据库变更的 SQL 审核与发布」归 LEVEE，与本表第 15 项「变更模板市场」、第 16 项「可视化 workflow 编辑器」**不同类**：前者是执行前的**规则审核与发布治理**（`levee sqlreview`），不含模板分发、不含图形化编排——故第 15/16 项的「范围外」判定**继续成立**，本表无需增删行。

---

（文档结束）
