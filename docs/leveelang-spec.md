# LEVEELang DSL 规范

| 元信息项 | 内容 |
| --- | --- |
| 文档标题 | LEVEELang DSL 规范 |
| 文档类型 | 语言规范 |
| 版本 | v0.1（MVP 阶段用 YAML 子集，本文档定义目标规范） |
| 日期 | 2026-08-15 |
| 定位 | LEVEE 工作流定义语言的目标规范 |
| 适用范围 | LEVEELang 编译器、模板作者、workflow 开发者 |
| 关联文档 | LEVEE 设计文档（levee-design.md）第 4 章 D2、第 5 章 |

---

## 第0章 术语（权威定义）

> 本章是全项目术语的**唯一权威来源**。其余文档、代码注释、CLI 帮助、API 文档与 UI 文案都必须与本章一致；发现不一致时以本章为准，并修正那一处。
>
> **为什么需要它**：项目已从"workflow 引擎"长成一套独立系统——48 个 `internal` 包里，与编排直接相关的（dsl / plan / engine / wiring / executor / dispatch / batch / cluster）只占约三成，其余是诊断、推荐、身份、凭据、租户、审计、备份、集群故障转移、ChatOps 等平台能力。术语若不定，各包会各自造词，于是出现「同一个字段在两层各有一份词表」「UI 与状态机状态词不一致」这类缺陷（历史实例：`batches.strategy`、run 状态词表、`idempotent` 是否进 plan 哈希）。**新增概念时先在此定义，再写代码。**

### 0.1 核心实体

| 术语 | 英文 / 代码标识 | 定义 | 不是什么 |
| --- | --- | --- | --- |
| **变更** | `Change` | **系统的核心实体**：一次受治理的基础设施变更，从创建到归档的完整生命周期。对应 proto 的 `ChangeService`（全部 63 个 RPC 里占 25 个：`levee.proto` 44 + `levee_extra.proto` 19），数据库里的 `runs` 表存的是它的当前状态。 | 不是"工作流"。工作流只是变更的**声明式定义**。 |
| **工作流** | `workflow` / `dsl.Workflow` | 变更的**声明式定义文档**（LEVEELang YAML），描述目标集、步骤、批次、审批、回滚。是变更的输入，不是变更本身。 | 不是执行实例，不持有运行状态。 |
| **计划** | `Plan` / `plan.Plan` | 由工作流 + 具体目标主机**生成**的可执行制品：批次已切分、步骤已绑定目标、风险已评分、审批下限已推导。**被 plan_hash 绑定**，执行的就是被批准的那一份。 | 不是工作流的别名。同一工作流对不同目标集会生成不同的计划。 |
| **执行** | `run` / `run_assignment` | 计划的一次实际执行尝试。`run` 行记录状态机位置，assignment 记录某批次在某主机上的派发。 | 不是工作流，也不是计划。 |
| **步骤** | `Step` / `PlanStep` | 计划中一个带目标绑定的动作单元，及其回滚声明与门禁。 | 不是工作流里的"逻辑步骤"——后者尚未绑定目标。 |
| **补偿** | compensation / undo | 回滚执行时对某个已执行步骤的撤销动作。与步骤一一归属（见 0.2）。 | 不是"再跑一遍计划"。 |

### 0.2 命名约定

- **产品面文案、API 语义、错误信息一律用「变更 / change」**，不用「工作流」描述一次运行中的事务。`workflow` 只在三种场合出现：LEVEELang 文档里的 DSL 关键字、`workflow_file` / `workflow_content` 这类**指向定义文件**的字段名、以及"这个 DSL 定义本身叫什么"。
- **状态词表的唯一权威**是 `internal/runstatus`（15 个状态常量与 `Terminal` / `RetryAdmitted` / `RollbackAdmitted` 等派生集合）。`change_service.go` 的状态机、UI、REST 过滤、proto 注释、CLI 终态矩阵、metrics 标签都不得各自维护另一份名字集合。
- **枚举词表的唯一权威是对应 Go 包**（如 `dsl.BatchStrategies`、`plan` 的状态集）。解析器与执行器必须引用同一份，跨层一致性由测试钉住。
- **治理字段必须进 plan 哈希**。任何影响"会发生什么"的声明（审批、回滚命令、快照路径、门禁、幂等声明、不可逆标记）若不在 `canonicalPlanV2` 覆盖范围内，就等于批准后可被改写。

### 0.3 run 状态词表

> **权威来源**：`internal/runstatus`（Go 包）。本表由 `internal/docgen` 生成，CI 以 `go run ./internal/docgen -check` 校验（漂移即红）。Web UI 的取值清单由同一台生成器写进 `web/src/types/vocabulary.ts`（2026-10-16 起，此前是手抄的 TypeScript 联合类型），`TestWebStatusMirrorMatchesGo` 钉住那份产物与 `runstatus.All` 逐项相等、`TestWebStatusVocabularyIsWiredNotCopied` 钉住消费方只再导出不再抄写；CLI 终态矩阵、proto 注释、metrics 标签、REST 过滤同样必须与它一致。

<!-- BEGIN GENERATED: run-status -->
<!-- 本表由 internal/docgen 从 internal/runstatus 生成，请勿手工编辑。 -->
| 状态 | 含义 | 生命周期终态 | 可 RetryChange 再驱动 | 可 RollbackChange 撤销 |
| --- | --- | --- | --- | --- |
| `draft` | 草稿，未审批 | 否 | 否 | 否 |
| `pending` | 待审批 | 否 | 否 | 否 |
| `planned` | 仅预览（dry-run），未派发 | 否 | 否 | 否 |
| `approved` | 审批已结算，计划版本已绑定 | 否 | 否 | 否 |
| `running` | 执行中 | 否 | 否 | 否 |
| `paused` | 已挂起，可恢复 | 否 | 否 | 否 |
| `completed` | 全部批次成功 | 是 | 否 | 是 |
| `failed` | 执行失败（回滚结论由三个回滚判定承载） | 是 | 是 | 是 |
| `cancelled` | 操作者放弃 | 是 | 否 | 否 |
| `rolled_back` | **干净回滚**：必要补偿全部完成，状态已恢复 | 是 | 是 | 否 |
| `rolled_back_partial` | **部分回滚**：部分必要补偿未完成，状态**未完全恢复** | 是 | 是 | 是 |
| `rollback_incomplete` | **回滚未完成**：无必要补偿完成 | 是 | 是 | 是 |
| `rejected` | 审批否决 | 是 | 否 | 否 |
| `archived` | 历史封存 | 是 | 否 | 否 |
| `interrupted` | 执行节点中途死亡，集群接管已裁定（仅集群模式） | 是 | 是 | 否 |
<!-- END GENERATED: run-status -->

**只有 `rolled_back` 表示"状态已恢复"**。`rolled_back_partial` / `rollback_incomplete` 在 API、UI、CLI 上一律不得呈现为已回滚——这正是 D-2 建立它们的目的。

> **已废弃**：`pending_approval` 从不存在于状态机（待审批是 `pending`）。Web UI 曾把它当作第二个待审批键，因 REST 过滤精确匹配而无任何报错地查空列表——待审批页签与移动端批准按钮因此长期静默失效。

---

## 第1章 概述

### 1.1 LEVEELang 是什么

LEVEELang 是 LEVEE 的领域专用语言（DSL），用于定义非云原生基础设施的变更工作流。它把"改一台主机 / 数据库 / 网络设备 / 中间件"这件事从手工命令、线性 playbook、堡垒机点选，升级为带类型、带审批、带分批、带验证门禁、带回滚、带审计的声明式工作流。

LEVEELang 不是通用编程语言，不追求图灵完备，而是面向变更治理领域收敛语法原语。它的核心表达力集中在以下五类对象：

- 目标集（target）：变更作用范围。
- 变更窗口（window）：时间约束。
- 批次（batches）：分批策略与边界。
- 审批（approval）：人工门禁分级。
- 步骤（step）：动作序列、验证门禁、回滚声明。

### 1.2 设计目标

表：LEVEELang 设计目标与对应机制对照表

| 设计目标 | 机制 | 收益 |
| --- | --- | --- |
| 类型化 | 静态类型系统，编译期检查 | 运行期不做隐式类型推断，错误前置 |
| 编译期校验 | LEVEELang 编译为 IR，编译期做类型检查、引用检查、影响面分析 | plan 哈希锁定，审批基于不可变计划 |
| 模板与逻辑分离 | 动作模块封装执行逻辑，workflow 只声明编排 | 模块可复用、可测试、可版本化 |
| 原生原语 | batch / gate / rollback / pause 是一等原语 | 非模板字符串，语法显式、可读性强 |
| 可读性优先 | 语法贴近运维心智，关键字短、结构扁平 | 降低学习成本，IDE 补全友好 |
| 模块化 | workflow 声明 input / output，跨 workflow 调用走显式接口 | 复用有契约，不靠隐式 include |

### 1.3 与 Ansible YAML 的对比

Ansible YAML + Jinja2 在大型变更场景存在结构性缺陷，LEVEELang 针对性解决。

表：LEVEELang 与 Ansible YAML 对照表

| 维度 | Ansible YAML + Jinja2 | LEVEELang |
| --- | --- | --- |
| 类型系统 | 无，变量类型运行期暴露 | 静态类型，编译期检查 |
| 引号处理 | YAML 引号规则复杂，Jinja2 模板字符串嵌套引号地狱 | 显式类型字面量，无引号歧义 |
| 变量优先级 | 多层 inventory / group_vars / host_vars / extra_vars 优先级混乱 | 显式 input 声明，无隐式覆盖 |
| 批次边界 | serial: 1 + when 模拟，非一等公民 | batches 一等原语，显式声明 |
| 验证门禁 | 靠 post_task 手写，无时序约束 | gate 原语 + pre_apply / post_batch / grace_period 三段时序 |
| 回滚 | ignore_errors + 手写 undo，无白名单 | rollback 原语 + 白名单 + 不可逆标记 |
| 审批 | 无原生支持 | approval 原语 + 三级审批 |
| 报错定位 | YAML 行号 + Jinja2 模板行号错位 | 编译期错误码 + 精确行号 + 类型信息 |
| 复用 | include / import 无接口契约 | workflow input / output 显式契约 |
| 编译期分析 | 无 | IR + 影响面分析 + 冲突检测 + plan 哈希 |

典型痛点对照：

- 引号地狱：Ansible 中 `cmd: "echo '{{ var }}' && do_something '{{ other_var }}'"` 三层引号嵌套，编辑易错；LEVEELang 用 `cmd { run: "..."  args: {...} }` 结构化表达，引号层级扁平。
- 变量优先级混乱：Ansible 中同一变量被 inventory、group_vars、host_vars、extra_vars 多层覆盖，最终值难追溯；LEVEELang 变量只来自 input 声明和 step output，来源单一。
- 报错错行：Ansible 报错指向 YAML 行号，但实际错误在 Jinja2 模板内部，定位需二次解读；LEVEELang 编译期报错带类型信息和精确行号，一次定位。

---

## 第2章 语法结构

### 2.1 顶层结构

LEVEELang 的顶层结构是 `workflow` 声明块，一个文件可包含一个或多个 workflow 声明。

workflow 声明块包含以下子块，顺序建议但不强制：

1. `input`：参数声明块（可选）。声明会被解析、类型校验并进 IR（因此进计划哈希）；取值在**计划期**解析（`dsl.ResolveInputs`）：声明的参数从本次运行的参数袋（`create` 的 `params` / CLI）取值，缺失则用声明默认值，两者都无则报错。`{{input.x}}` 会被替换成具体值——**解析后的值进计划哈希**，因此同一 workflow 不同取值是不同的计划、需重新审批。未声明引用 / 必填缺失 / 类型不符在 plan 期报错（`ErrInputUndeclared` / `ErrInputMissing` / `ErrInputType`）；绝不让字面量进模块。模板实例化的 `{{.name}}` 是**打包层**的另一套替换，二者刻意分开。编译期不再有 input 告警（LE004 已撤回）。
2. `target`：目标集声明块（必需）。
3. `window`：变更窗口声明块（可选）。
4. `batches`：批次声明块（可选，缺省单批）。
5. `approval`：审批声明块（可选，缺省 standard）。
6. `step`：步骤声明块（必需，可多个）。
7. `gate`：门禁声明块（可选，可多个）。
8. `rollback`：回滚声明块。默认声明在 `step` 内（补偿契约，对应设计红线 R2）；workflow 级只承载运行态策略（失败触发方式，见第 7 章）。

代码示例：完整 workflow 顶层结构

```leveelang
workflow <name> {
  input {
    <param>: <type> [= <default>]    # 参数声明
  }

  target {
    type: "<asset-type>"
    query: "<label-expr>"            # 标签表达式选目标
  }

  window {
    start: "HH:MM"
    end:   "HH:MM"
    timezone: "<tz>"
  }

  batches {
    strategy: "<strategy-name>"
    # 批次划分声明
    gate post_batch { ... }          # 批次间门禁
  }

  approval {
    level: <approval_level>
    min_approvers: <int>
    exclude_initiator: <bool>
    timeout: <duration>
  }

  step <step-name> {
    action: "<module.name>"
    args { ... }
    requires_reboot: <bool>
    irreversible: <bool>
    idempotent: <bool>                # 作者标注该步可安全重跑（advisory，不进 plan 哈希；见 §4.5 step 块）

    rollback {                        # 补偿契约：声明"这一步做完之后怎么撤销"
      strategy: "<rollback-strategy>"
      snapshot_paths: [ ... ]         # strategy = snapshot 时
      step <undo-step> { ... }        # strategy = undo-action / config-revert 时
    }
  }

  gate <position> { ... }            # pre_apply / post_apply 门禁

  rollback {                          # workflow 级：运行态策略，不含补偿内容
    on_failure: "auto" | "manual"
    verify_after: <bool>
  }
}
```

### 2.2 关键字清单

关键字分为声明关键字、块关键字、字段关键字、修饰关键字四类。

表：声明关键字清单

| 关键字 | 语义 | 必需 | 示例 |
| --- | --- | --- | --- |
| workflow | 声明一个工作流，后接 name | 是 | `workflow db-migrate { }` |
| input | 声明 workflow 输入参数（**计划期**解析 `{{input.x}}`） | 否 | `input { table: string }` |
| target | 声明目标集 | 是 | `target { type: "mysql" }` |
| window | 声明变更窗口 | 否 | `window { start: "02:00" }` |
| batches | 声明批次策略 | 否 | `batches { strategy: "percent" }` |
| approval | 声明审批要求 | 否 | `approval { level: high }` |
| step | 声明一个步骤，后接 step-name | 是 | `step migrate { }` |
| gate | 声明验证门禁，后接 position | 否 | `gate post_batch { }` |
| rollback | 声明回滚。step 内是补偿契约（必需于被补偿的 step），workflow 级是运行态策略 | 是（step 内，对应设计红线 R2） | `rollback { on_failure: "manual" }`（workflow 级）；`rollback { strategy: "snapshot" }`（step 内） |
| action | 引用动作模块 | 是（step 内） | `action: "mysql.pt-osc"` |
| args | 声明动作参数 | 否 | `args { host: "{{target.host}}" }` |
| verify | 声明验证动作 | 否 | `verify { cmd { ... } }` |
| batch | 批次内单批声明 | 否 | `batch { percent: 10% }` |
| name | 命名字段 | 否 | `name: "canary-batch"` |

表：块关键字清单

| 关键字 | 语义 | 出现位置 |
| --- | --- | --- |
| slo | SLO 门禁块 | gate 内 |
| cmd | 命令门禁块 | gate / verify 内 |
| probe | 探针门禁块 | gate 内 |
| human | 人工门禁块 | gate 内 |
| plugin | 插件门禁块（由已安装的 gate 插件执行） | gate / verify 内 |
| k8spolicy | Kubernetes 工作负载策略门禁块 | gate / verify 内 |
| any | OR 逻辑门禁组合：任一通过即通过（见 §6.2.2） | gate 内 |
| all | AND 逻辑门禁组合：全部通过才通过；可嵌套于 any，最多 2 层（见 §6.2.2） | gate / any 内 |

表：字段关键字清单

| 关键字 | 类型 | 语义 |
| --- | --- | --- |
| type | string | 资产类型或目标类型 |
| query | label_expr | 标签表达式选目标 |
| start | string | 窗口起始时间 HH:MM |
| end | string | 窗口结束时间 HH:MM |
| timezone | string | 时区，IANA 名称 |
| strategy | string | 批次或回滚策略名 |
| level | approval_level | 审批级别 |
| min_approvers | int | 最少审批人数 |
| exclude_initiator | bool | 是否排除发起人审批 |
| timeout | duration | 超时时长 |
| run | string | 命令门禁要执行的命令 |
| expect_exit | int | 期望退出码 |
| expect_stdout | string | 期望 stdout 匹配（正则） |
| source | string | SLO 指标来源（如 prometheus） |
| wait | duration | 等待时长（grace period） |
| requires_reboot | bool | 该步是否需要目标机重启 |
| irreversible | bool | 该步是否不可逆 |
| allow_irreversible | list | workflow 级字段（V14，已接线）：不可逆动作白名单。判定为不可逆的步骤——显式 `irreversible: true` 或引擎固有破坏性词表（pkg.remove / file.delete / user.remove / mysql.replica_switch / mysql.pt_osc）——必须列名于此，否则编译期 LE082 拒绝；**白名单缺席 = 什么都没授权**。条目要求 `module.action` 形式（LE101）。运行时两层机制保持原位：模块内 `confirm=yes` 硬门与计划侧高危审批路由。迁移说明见 CHANGELOG v1.19.0 |
| idempotent | bool | **前瞻步（step）上的 `idempotent` 是作者标注（advisory）**：编译进 IR 供工具链读取，但**不进 plan 哈希**、也不是任何运行期门禁的判据。断点续跑"跳过哪一批"看的是 **executor 模块类型自身**声明的幂等性（`executor.IsIdempotent`），作者的逐步声明被刻意排除——见 `docs/design-cluster-failover.md` §7.5 Q3（"需要 executor 逐类型幂等声明"），因为让调用方自证"可安全重跑"等于把安全属性交给调用方断言，与"客户端控制 autoApprove"同族。**真正进 plan 哈希、并被回滚补偿门禁 `compensationRepeatable` 读取的 `idempotent`，是 `rollback {}` 内 undo step 上的同名声明**（见 §4.5.5 rollback 声明与 `internal/plan/hash.go` canonicalRollbackStep） |
| on_failure | string | workflow 级回滚触发策略：auto / manual（见 §7.1） |
| verify_after | bool | workflow 级运行态策略：回滚后是否验证 |

表：修饰关键字清单

| 关键字 | 语义 |
| --- | --- |
| pre_apply | 门禁位置：变更前 |
| post_batch | 门禁位置：每批后 |
| post_apply | 门禁位置：全部变更后 |
| rest | 批次声明中的剩余全部 |
| auto | 自动触发 |
| manual | 人工触发 |

### 2.3 注释规则

LEVEELang 支持单行注释和多行注释，注释不参与编译，不出现在 IR 中。

单行注释以 `#` 起始，从 `#` 到行尾为注释内容：

```leveelang
workflow example {
  # 这是单行注释，整行被忽略
  target {
    type: "mysql"   # 行尾注释，从 # 到行尾被忽略
    query: "role=primary"
  }
}
```

多行注释以 `/*` 起始、`*/` 结束，可跨行，不可嵌套：

```leveelang
workflow example {
  /*
   * 这是多行注释，
   * 可跨多行，常用于解释复杂批次策略。
   */
  target {
    type: "mysql"
    query: "role=primary"
  }
}
```

多行注释不可嵌套，`/* /* */ */` 中第一个 `*/` 即结束，后续 `*/` 报语法错误。

---

## 第3章 类型系统

### 3.1 基本类型

LEVEELang 静态类型系统在编译期完成类型检查，运行期不做隐式类型推断（对应设计红线 R6）。

表：基本类型清单

| 类型 | 语义 | 字面量示例 | 用途 |
| --- | --- | --- | --- |
| string | 字符串 | `"mysql"` | 名称、命令、路径 |
| int | 整数 | `42` | 数量、退出码、并发数 |
| float | 浮点数 | `0.01` | 阈值、比率 |
| bool | 布尔 | `true` / `false` | 开关、标记 |
| duration | 时长 | `5m` / `4h` / `30s` | 超时、grace period |
| percent | 百分比 | `10%` | 批次百分比 |
| label_expr | 标签表达式 | `role=primary AND az=a` | target query |
| percent_array | 百分比数组 | `[1, 10, 50, 100]` | batches 划分 |
| approval_level | 审批枚举 | `standard` / `high` / `emergency` | approval level |
| action_ref | 动作引用 | `mysql.pt-online-schema-change` | step action |
| target_ref | 目标引用 | `{{target.host}}` | args 中引用目标属性 |
| input_ref | 输入引用（计划期替换为具体值；未声明 / 未供给 / 类型不符则报错） | `{{input.table}}` | args 中引用输入参数 |
| output_ref | 输出引用（**尚未实现**：同样不替换；对应的 LE061 已于 2026-10-12 撤回，见第 13 章说明） | `{{step.migrate.output}}` | 引用前步输出 |

duration 字面量支持单位：`s`（秒）、`m`（分）、`h`（时）、`d`（天），如 `90s`、`5m`、`4h`、`1d`。

percent 字面量以 `%` 后缀标识，如 `10%`，等价于 float 0.10，但类型独立以避免与 float 混用。

### 3.2 标签表达式

标签表达式（label_expr）用于 target query，按标签键值对圈选目标集。语法支持四种原子谓词和逻辑组合。

表：标签表达式原子谓词

| 谓词 | 语义 | 示例 |
| --- | --- | --- |
| `key=value` | 标签 key 等于 value | `role=primary` |
| `key!=value` | 标签 key 不等于 value | `role!=replica` |
| `key in [v1,v2]` | 标签 key 在值列表中 | `az in [a,b]` |
| `key matches <regex>` | 标签 key 匹配正则 | `hostname matches "^db-.*-primary$"` |

原子谓词通过 `AND`、`OR`、`NOT` 组合，`AND` 优先级高于 `OR`，可用括号改变优先级。

代码示例：标签表达式

```leveelang
target {
  # 选所有 az=a 或 az=b 的 MySQL 主库
  query: "role=primary AND az in [a,b] AND cluster=orders-db"
}

target {
  # 选非 canary 的所有 Linux 主机
  query: "os=linux AND NOT tier=canary"
}

target {
  # 按主机名正则圈选
  query: "hostname matches \"^web-\\d+-prod$\" AND env=prod"
}
```

标签表达式编译期做语法检查（括号匹配、正则合法性、键名符合命名规范），运行期由 target resolver 物化为具体目标列表。

### 3.3 百分比数组

百分比数组（percent_array）用于 batches 声明按百分比划分批次。

语法形式：`[p1, p2, ..., pn]`，其中 `pi` 为正整数，表示累计百分比。

语义：`[1, 10, 50, 100]` 表示四批，累计目标机比例分别达到 1%、10%、50%、100%，即：

- 第 1 批：1% 的目标机（金丝雀）。
- 第 2 批：累计 10%，即本批新增 9%。
- 第 3 批：累计 50%，即本批新增 40%。
- 第 4 批：累计 100%，即本批新增剩余 50%。

边界规则：

1. 数组必须递增，`p1 < p2 < ... < pn`，否则编译期报错 LE031。
2. 最后一个元素必须为 100，表示覆盖全部目标机，否则编译期报错 LE032。
3. 每批目标机数量向下取整，但每批至少 1 台（避免小规模时首批 0 台）。
4. 最后一批包含剩余全部目标机（避免取整导致遗漏）。
5. 首批建议不超过 5%（金丝雀原则），超过告警 LE033（warning，不阻断）。

代码示例：百分比数组

```leveelang
batches {
  strategy: "percent"
  steps: [1, 10, 50, 100]    # 1 台金丝雀 → 10% → 50% → 100%
}

batches {
  strategy: "percent"
  steps: [5, 30, 100]        # 5% → 30% → 100%
}
```

也可用 `rest` 关键字显式标记最后一批为剩余全部：

```leveelang
batches {
  strategy: "percent"
  steps: [1, 10, 50, rest]   # 等价于 [1, 10, 50, 100]
}
```

### 3.4 审批枚举

审批枚举（approval_level）对应设计文档 4.4.3.1 的三级审批。

表：审批级别枚举

> 本表由 `internal/docgen` 从 `internal/approval.NewLevelManager` 生成，请勿手工编辑。生成前该表有三列与代码不符：emergency 超时写作 15min（实为 30min）、standard 与 high 的超时处理都写作"超时驳回"（实为 standard 通知并保持 pending、high 升级到 emergency）。`SetConfig` 无生产调用者，故默认值即实际行为——按旧表操作的运维会等一个永远不会来的驳回。

<!-- BEGIN GENERATED: approval-level -->
<!-- 本表由 internal/docgen 从 internal/approval.NewLevelManager 生成，请勿手工编辑。 -->
| 枚举值 | 触发条件 | 最少审批人 | 超时 | 超时处理 |
| --- | --- | --- | --- | --- |
| `standard` | default tier for reversible operations | 1 | 1d | 通知审批人，保持 pending（**不会自动驳回**） |
| `high` | irreversible or destructive operations (explicit mark or whitelist match) | 2 | 4h | 升级到 `emergency` 并重新计时 |
| `emergency` | emergency change channel, fast turnaround, single approver | 1 | 30m | 自动驳回 |
<!-- END GENERATED: approval-level -->

枚举值在编译期校验合法性，非三类之一报错 LE041。（LE041 已撤回：当前实现不产出该错误，见第 13 章）

---

## 第4章 字段定义

### 4.1 target 字段

target 字段声明变更的目标集，是 workflow 的必需块。

表：target 字段定义

| 字段 | 类型 | 必需 | 语义 | 约束 |
| --- | --- | --- | --- | --- |
| type | string | 是 | 资产类型，决定通道与动作模块 | 必须在资产类型白名单内 |
| query | label_expr | 是 | 标签表达式圈选目标 | 编译期语法检查 |
| static | bool | 否 | 是否静态目标集，缺省 false | 静态集在 plan 前固定 |
| min_count | int | 否 | 目标集最小数量，少于则阻断 plan | 正整数 |
| max_count | int | 否 | 目标集最大数量，超过则阻断 plan | 正整数 |

资产类型白名单（对应设计文档 6.2 资产覆盖）：

- 计算层：`host`、`vm`、`baremetal`
- 存储层：`san`、`nas`、`localdisk`
- 网络层：`router`、`switch`、`firewall`、`lb`
- 数据库层：`mysql`、`postgresql`、`oracle`、`redis`
- 中间件层：`kafka`、`zookeeper`、`nginx`、`tomcat`
- 安全设备：`ids`、`ips`、`waf`、`bastion`

代码示例：target 字段

```leveelang
# 动态目标集
target {
  type: "mysql"
  query: "role=primary AND cluster=orders-db"
  min_count: 1
  max_count: 10
}

# 静态目标集
target {
  type: "host"
  static: true
  query: "hostname in [web-01, web-02, web-03]"
}
```

语义：

- 动态目标集在 plan 阶段物化为具体列表并锁定，apply 阶段不再重新计算（对应设计文档 4.4.2.4）。
- min_count / max_count 在 plan 阶段校验，不满足则阻断 plan，不进审批。

### 4.2 window 字段

window 字段声明变更时间窗口，是 workflow 的可选块，缺省表示无窗口约束（任何时刻可变更，不推荐）。

表：window 字段定义

| 字段 | 类型 | 必需 | 语义 | 约束 |
| --- | --- | --- | --- | --- |
| start | string | 是 | 窗口起始时间 | HH:MM 格式，24 小时制 |
| end | string | 是 | 窗口结束时间 | HH:MM 格式；等于 start 非法（LE020） |
| timezone | string | 否 | 时区 | IANA 时区名，缺省 UTC |
| days | string[] | 否 | 允许的星期 | ["Mon","Tue",...]，缺省每天 |

时间格式为 24 小时制 `HH:MM`，如 `"02:00"`、`"23:30"`。

窗口边界语义：

- 区间为 `[start, end)`：start 时刻含入，end 时刻排除。
- `start > end` 表示跨零点窗口（如工作日夜间 `"23:00"`–`"02:00"`）。`days`
  标注的是**开窗的那一天**：周五列在 `days` 内，则周五 23:00 到周六 02:00 属于该窗口。
- `start == end` 非法（LE020）：零长度窗口与全天窗口在声明上无法区分。
  需要全天窗口写 `"00:00"`–`"23:59"`。

时区处理：

- timezone 用 IANA 时区名，如 `"Asia/Shanghai"`、`"America/New_York"`、`"UTC"`。
- 窗口校验在 plan 阶段做：plan 时刻不在窗口内则阻断，不进审批。
- 声明不可判定同样阻断 plan（失败关闭）：把"判不了"默认放行，等于让一个
  写坏的窗口重新变成没有窗口。
- 跨时区团队建议显式声明 timezone，避免隐式 UTC 导致误判。
- 回滚不受窗口约束（对应设计文档 4.4.6.2），即使窗口已关闭回滚仍可执行。

代码示例：window 字段

```leveelang
window {
  start: "02:00"
  end:   "04:00"
  timezone: "Asia/Shanghai"
  days: ["Sat", "Sun"]    # 仅周末窗口
}
```

### 4.2b 组织级冻结期（change calendar）执行契约

`window` 是**单个 workflow 自带**的时间窗；冻结期（freeze）是**组织级**的日历条目，
由 `levee calendar create --frozen` 建立，作用于命中的那批目标的所有变更。两者是两回事，
错误信息里都会出现「窗口/frozen」字样，判读时按来源区分：

| 概念 | 谁声明 | 判定时机 | 回滚是否豁免 |
| --- | --- | --- | --- |
| `window`（§4.2） | workflow 作者 | plan 阶段 | 豁免 |
| 冻结期（本节） | 运维/发布经理（日历） | plan 阶段 + apply 执行前各一次 | 豁免 |
| 清单主机 `status=frozen` | 资源清单 | plan 入口 + 执行前 host guard | 不属本节（另一套机制） |

匹配规则（一次说清，因为文档里同时出现过两种写法）：某条冻结期命中这次变更，当且仅当
它的 `--targets` 任一项等于本次目标主机词汇表里的一项，词汇表 = 主机名 ∪ 清单分组名 ∪
每个标签的 `key=value` ∪ 每个标签的裸 `value`。**裸标签名（如 `env`）刻意不算**：每台主机
都有 `env`，接受它等于一条 `--targets env` 冻结整个机群。

其他契约事实：

- 拒绝发生在**任何状态写入之前**，且不带产物：被拒的 plan 不会留下 `plan_json`/`plan_hash`。
- 应急覆盖只认**作者在 workflow 里写的** `approval.level: emergency`；由 risk 分数抬上去的
  派生档位不构成覆盖——否则一个高分变更就能自己解锁绕过冻结。
- 日历**读不到**时按失败关闭处理（plan 被拒），而不是"判不了就放行"。
- 重叠的普通变更窗口只告警（服务端 WARN 日志），不拒绝：只有冻结拒绝。
- 存储形状：`calendar_windows` 表与 run 记录同库；SQLite 与 PostgreSQL 两种方言由
  `calendar.Dialect` 显式声明（PostgreSQL 用 `TIMESTAMPTZ`，`DATETIME` 在该服务端不存在），
  两条 DDL 的列集合由测试钉住不漂移。
- 连哪个库只有一处决定：`database.driver`（`sqlite` / `postgres`）配 `database.path` 或
  `database.dsn`。所有 CLI 命令、未加 `--cluster` 的 `serve`、`system status`/`doctor` 的探活
  与本表的读写共用同一个取库函数，因此"冻结期写在 A 库、执行读 B 库"不可能由命令种类造成；
  配对错误（`postgres` 缺 `dsn`、`sqlite` 多 `dsn`、未知驱动）是启动失败，而不是退回本机文件。
  `serve --cluster` 仍用 `--pg-dsn`，且当 `database.dsn` 也存在时两者必须相等；只给 `--pg-dsn`
  而不给 `--cluster` 同样启动失败——未启协调（无成员、无租约、无 fencing）的进程连集群共享库，
  比它退回本机文件更危险。
- `levee calendar create --frozen` 成功后在 stderr 打印这一行落在哪个库（驱动 + 位置），
  `driver: sqlite` 时额外警告"本地文件，跑在 PostgreSQL 上的服务端读不到"；服务端启动时若该库
  日历表为空会打 WARN。DSN 含凭据，故所有输出面（通知、`system status`、`system config get
  database.dsn`、错误串、备份结果文档）一律打印 `postgres@host:port/db`，非 URL 形态的连接串
  整体 withheld 而不回显。
- 多租户（`tenant.enabled: true`）不改变以上判定：服务端持有的是 `tenant.TenantStore` 装饰器，
  方言与后端名按底层真实库解析（`state.Underlying`），开启隔离不会让冻结门禁失效。

### 4.3 batches 字段

batches 字段声明批次划分策略，是 workflow 的可选块，缺省表示单批全量执行（不推荐，告警 LE051 warning）。

表：batches 字段定义

| 字段 | 类型 | 必需 | 语义 |
| --- | --- | --- | --- |
| strategy | string | 是 | 批次策略名 |
| steps | percent_array / int[] / batch[] | 是 | 批次划分 |
| gate post_batch | gate 块 | 否 | 批次间门禁，缺省无门禁（告警 LE052 warning） |

批次策略（strategy）取值：

表：批次策略清单

> **权威来源**：`dsl.BatchStrategies`（`internal/dsl/ast.go`）。本表由 `internal/docgen` 生成；`dsl` 校验器与 `plan` 生成器共用同一列表，一致性由 `TestBatchStrategyVocabulariesAgree` 钉住——历史上两者各持一份不相容的列表，导致「能解析但规划即 Fatal」。

<!-- BEGIN GENERATED: batch-strategy -->
<!-- 本表由 internal/docgen 从 internal/dsl.BatchStrategies 生成，请勿手工编辑。 -->
| 策略 | steps 类型 | 语义 |
| --- | --- | --- |
| `percent` | percent_array | 按累计百分比划分，如 `steps: [1, 10, 50, 100]` |
| `fixed` | int[] | 按固定数量分组，leftover 进尾部批次，如 `steps: [2, 3]` |
| `serial` | 无需 steps | 全部目标同批，批内串行（**缺省值**） |
| `one-per-target` | 无需 steps | 每批一台目标机，批间严格串行（用于 DB 主库逐个切换） |
<!-- END GENERATED: batch-strategy -->

**已移除的策略**：早期版本的规范还列有 `count` / `by-tag` / `by-group`。解析器一度放行，但 `plan` 生成器从未实现，规划这类 workflow 会以 Fatal `LE034` 失败——即"规范写了、解析器放行、生成器拒绝"。现已从词表移除；若将来实现，须同时补 `plan.splitBatches` 的分支与本表生成器的 `batchSemantics`，并让一致性测试继续通过。

边界处理：

1. 批次内目标机并发执行，受全局并发上限约束（默认 100）。
2. 批次间串行，前批未完成不进下批。
3. 批次间默认插入 post_batch 门禁，门禁失败阻断后续批次（对应设计红线 R5）。
4. 单批失败不自动回滚已成功批次，由失败语义决定（见设计文档 4.4.9）。

代码示例：batches 字段

```leveelang
# 按百分比
batches {
  strategy: "percent"
  steps: [1, 10, 50, 100]
  gate post_batch {
    slo {
      query: "rate(mysql_errors_total[5m]) < 0.01"
      source: "prometheus"
    }
  }
}

# 按标签分组（历史示例：by-tag 策略已从词表移除，见 §4.3「已移除的策略」；现行词表只有 percent / fixed / serial）
batches {
  strategy: "by-tag"
  steps: [
    { tags: [canary], name: "canary-batch" },
    { tags: [primary], name: "primary-batch" },
    { tags: [edge], name: "edge-batch" }
  ]
}

# 每台串行
batches {
  strategy: "one-per-target"
  gate post_batch {
    cmd {
      run: "mysqladmin ping -h {{target.host}}"
      expect_exit: 0
    }
  }
}
```

### 4.4 approval 字段

approval 字段声明审批要求，是 workflow 的可选块，缺省为 standard 级别。

表：approval 字段定义

| 字段 | 类型 | 必需 | 语义 | 约束 |
| --- | --- | --- | --- | --- |
| level | approval_level | 是 | 审批级别 | standard / high / emergency |
| min_approvers | int | 否 | 最少审批人数 | 缺省按 level 默认值 |
| exclude_initiator | bool | 否 | 是否排除发起人 | high 强制 true |
| timeout | duration | 否 | 审批超时 | 缺省按 level 默认值 |
| auto_approve | bool | 否 | 是否允许自动审批 | high / emergency 强制 false |

各级别默认值与强制约束：

表：审批级别默认值与强制约束

| 级别 | 默认 min_approvers | 默认 timeout | 强制约束 |
| --- | --- | --- | --- |
| standard | 1 | 24h | 无 |
| high | 2 | 4h | exclude_initiator 强制 true，auto_approve 强制 false |
| emergency | 1 | 15min | auto_approve 强制 false，需事后补审 |

代码示例：approval 字段

```leveelang
# 高危审批
approval {
  level: high
  min_approvers: 2
  exclude_initiator: true
  timeout: 4h
}

# 紧急审批
approval {
  level: emergency
  timeout: 15m
}

# 标准审批（可省略，缺省即 standard）
approval {
  level: standard
}
```

语义：

- 高危变更不允许 auto-approve，审批人不能是发起人（对应设计红线 R4）。
- 审批超时默认驳回，紧急审批超时升级告警 oncall（对应设计文档 4.4.3.2）。
- 驳回需填写理由，重提生成新 run-id，不复用旧 run（对应设计文档 4.4.3.3）。

### 4.5 step 块

step 块声明一个变更步骤，是 workflow 的必需块，可声明多个。step 之间按 DAG 编排（对应设计文档 4.5.2）：`depends_on` 会被消费为依赖顺序（稳定拓扑排序，`dsl.OrderStepsByDependsOn`），引用不存在的 step 报 LE104、依赖成环报 LE071；当前执行模型仍是步骤间串行，并行调度与 `{{step.x.output}}` 输出引用仍属 V1（见 `docs/mvp-tasks.md` N-18）。

表：step 字段定义

| 字段 | 类型 | 必需 | 语义 |
| --- | --- | --- | --- |
| action | action_ref | 是 | 引用动作模块 |
| args | 块 | 否 | 动作参数 |
| batch | string | 否 | 覆盖批次策略，仅本 step 用 |
| verify | 块 | 否 | 步骤级验证（post_step） |
| requires_reboot | bool | 否 | 是否需要目标机重启，缺省 false |
| irreversible | bool | 否 | 是否不可逆，缺省 false |
| idempotent | bool | 否 | 作者标注该步可安全重跑，缺省 false；**该前瞻步声明是 advisory：不进 plan 哈希**，也非运行期门禁判据（断点续跑的跳过看 executor 模块类型的幂等声明，见 `design-cluster-failover.md` §7.5 Q3）。注意区分：**`rollback {}` 内 undo step 上的 `idempotent` 才是 v2 治理字段**——它进 plan 哈希、批准后不可改写，并被回滚补偿门禁 `compensationRepeatable` 读取，在补偿无法定序且未声明时拒绝重跑（见 §4.5.5、`internal/plan/hash.go` canonicalRollbackStep） |
| depends_on | string[] | 否 | 显式依赖的前置 step |
| output | 块 | 否 | 输出声明，供后续 step 引用 |

#### 4.5.1 step 名称

step 名称在 step 关键字后声明，需在 workflow 内唯一：

```leveelang
step migrate { ... }
step verify_schema { ... }
step cleanup { ... }
```

命名规则：小写字母、数字、下划线，以字母起始，长度 1-64。

#### 4.5.2 action 引用

action 字段引用动作模块，格式 `module.name`，详见第 5 章。

#### 4.5.3 batch 覆盖

step 可声明 `batch` 字段覆盖 workflow 级批次策略，仅对本 step 生效：

```leveelang
step scan {
  action: "patch.scan"
  batch: "one-per-target"    # 本步逐台扫描，不受 workflow batches 约束
}
```

#### 4.5.4 verify 声明

step 内可声明 verify 块，作为步骤级验证（post_step 时机），与 gate 区别在于 verify 是 step 内联的，gate 是 workflow 级的：

```leveelang
step migrate {
  action: "mysql.pt-online-schema-change"
  args { ... }
  verify {
    cmd {
      run: "mysql -e 'DESCRIBE {{input.table}}' | grep status"
      expect_exit: 0
    }
  }
}
```

#### 4.5.5 rollback 声明

rollback 在 workflow 级声明，引用白名单逆操作，详见第 7 章。

#### 4.5.6 隐式依赖

step 引用前步 output 时自动建立依赖边，无需显式 depends_on：

```leveelang
step scan {
  action: "patch.scan"
  output {
    vulnerable_hosts: string[]    # 输出漏洞主机列表
  }
}

step patch {
  action: "pkg.upgrade"
  args {
    hosts: "{{step.scan.output.vulnerable_hosts}}"    # 引用前步输出，隐式依赖 scan
  }
}
```

引用 `{{step.scan.output.vulnerable_hosts}}` 自动建立 `patch depends_on scan` 的 DAG 边，编译期校验 scan 是否存在、output 是否声明该字段、类型是否匹配。

---

## 第5章 动作声明

### 5.1 action 引用格式

action 字段引用动作模块，格式为 `module.name`，点号分隔模块名与动作名。

- module：动作模块名，对应一类资产或一类操作。
- name：模块内的具体动作名。

命名规则：module 与 name 均为小写字母、数字、连字符，以字母起始。

代码示例：action 引用

```leveelang
action: "patch.scan"                    # patch 模块的 scan 动作
action: "pkg.upgrade"                   # pkg 模块的 upgrade 动作
action: "mysql.pt-online-schema-change" # mysql 模块的 pt-osc 动作
action: "db.schema-migrate"             # db 模块的 schema-migrate 动作
action: "file.copy"                     # file 模块的 copy 动作
action: "svc.restart"                   # svc 模块的 restart 动作
action: "net.acl-update"                # net 模块的 acl-update 动作
```

action 引用编译期校验：

1. 模块是否存在（在已加载模块清单内）。
2. 动作是否存在于该模块内。
3. args 是否满足该动作的参数契约。
4. 该动作是否在 workflow 的白名单内（不可逆动作需显式白名单）。

### 5.2 内置动作模块

MVP 阶段内置 5 个动作模块，覆盖主机运维基础操作。V1 起扩展数据库、网络、中间件模块。

表：MVP 内置动作模块

| 模块 | 动作 | 语义 | 参数 | 不可逆 |
| --- | --- | --- | --- | --- |
| shell | exec | 执行任意命令 | cmd: string, timeout: duration | 视命令而定 |
| file | copy | 复制文件到目标机 | src: string, dest: string, mode: string | 否 |
| file | template | 渲染模板并下发 | src: string, dest: string, vars: map | 否 |
| file | delete | 删除文件 | path: string | 是 |
| file | exists | 检查文件是否存在 | path: string | 否（只读） |
| pkg | install | 安装包 | name: string, version: string | 否 |
| pkg | upgrade | 升级包 | name: string, version: string | 否 |
| pkg | downgrade | 降级包 | name: string, version: string | 否 |
| pkg | remove | 卸载包 | name: string | 是 |
| svc | start | 启动服务 | name: string | 否 |
| svc | stop | 停止服务 | name: string | 否 |
| svc | restart | 重启服务 | name: string | 否 |
| svc | reload | 重载配置不重启进程 | name: string | 否 |
| svc | enable | 设置开机启动 | name: string | 否 |
| svc | disable | 取消开机启动 | name: string | 否 |
| user | create | 创建用户 | name: string, uid: int, groups: string[] | 否 |
| user | modify | 修改用户属性 | name: string, attrs: map | 否 |
| user | delete | 删除用户 | name: string | 是 |
| user | lock | 锁定用户 | name: string | 否 |

不可逆动作（delete、remove）在模块声明 `irreversible: true`，workflow 使用时强制要求白名单并升高审批级别（对应设计文档 4.4.6.1）。

V1 扩展模块（非 MVP）：

表：V1 扩展动作模块

| 模块 | 动作 | 语义 |
| --- | --- | --- |
| mysql | pt-online-schema-change | pt-osc 在线 schema 变更 |
| mysql | logical-backup | 逻辑备份 |
| mysql | switch-primary | 主从切换 |
| pg | schema-migrate | PostgreSQL schema 迁移 |
| patch | scan | 漏洞扫描 |
| net | acl-update | ACL 规则下发 |
| net | route-update | 路由策略变更 |
| net | bgp-neighbor | BGP 邻居配置 |
| net | config-backup | 配置备份 |
| net | config-commit | 配置提交 |
| net | config-restore | 配置恢复 |
| kafka | topic-create | topic 创建 |
| kafka | partition-expand | partition 扩容（不可逆） |
| nginx | config-update | 配置更新 + reload |

### 5.3 动作输入输出

step 间通过 output 传递数据，形成隐式依赖。output 在 step 内声明类型，运行期由动作模块填充。

代码示例：step 间数据传递

```leveelang
step scan {
  action: "patch.scan"
  args {
    host: "{{target.host}}"
  }
  output {
    vulnerable: bool              # 是否发现漏洞
    cve_list: string[]            # CVE 列表
    patch_url: string             # 补丁下载地址
  }
}

step patch {
  action: "pkg.upgrade"
  args {
    host: "{{target.host}}"
    url: "{{step.scan.output.patch_url}}"    # 引用 scan 输出
  }
  # 隐式依赖：patch depends_on scan
}

step verify {
  action: "shell.exec"
  args {
    cmd: "rpm -qa | grep -c {{step.scan.output.cve_list[0]}}"
  }
  # 隐式依赖：verify depends_on scan
}
```

编译期校验：

1. 被引用的 step 是否在当前 workflow 内声明。
2. 被引用的 output 字段是否在该 step 的 output 块内声明。
3. 引用类型是否与 args 期望类型匹配。
4. 引用是否构成循环依赖（DAG 校验，循环报错 LE071）。（2026-10-31 起 LE071 已重新登记：`depends_on` 的依赖顺序由 `dsl.OrderStepsByDependsOn` 消费；本节的 `{{step.x.output}}` 输出引用本身仍未实现，见第 13 章）

---

## 第6章 验证门禁声明

### 6.1 验证类型

LEVEELang 提供四类验证门禁原语，对应设计文档 4.4.5.1；此外引擎还接受扩展门禁类型 `plugin`（由已安装的 gate 插件执行，参数归插件自身解释）与 `k8spolicy`（Kubernetes 工作负载策略门禁，见 §6.1.5）。

表：四类验证门禁原语

| 门禁原语 | 检查内容 | 适用时机 | 失败动作 |
| --- | --- | --- | --- |
| cmd | 在目标机执行检查命令，期望 exit_code / stdout 匹配 | pre_apply / post_batch / post_apply / post_step | 阻断后续 |
| slo | 查询外部 SLO 指标，期望在阈值内 | post_batch / post_apply（grace_period） | 阻断后续 + 触发回滚 |
| probe | 调用外部探针端点（健康检查、readiness） | post_batch | 阻断后续 |
| human | 通知人工确认，等待通过 / 驳回 | post_batch（可选） | 超时按策略 |

#### 6.1.1 命令门禁 cmd

```leveelang
gate post_batch {
  cmd {
    run: "mysqladmin ping -h {{target.host}}"
    expect_exit: 0
    expect_stdout: "mysqld is alive"    # 可选，正则匹配
    timeout: 30s                        # 可选，缺省 60s
    retry: 3                            # 可选，缺省 3 次
    interval: 10s                       # 可选，重试间隔，缺省 10s
  }
}
```

#### 6.1.2 SLO 门禁 slo

```leveelang
gate post_batch {
  slo {
    query: "rate(mysql_errors_total[5m]) < 0.01"
    source: "prometheus"
    timeout: 60s
    retry: 3
  }
}
```

SLO 查询表达式语法遵循所选 source 的查询语言（Prometheus 用 PromQL），LEVEELang 不解析查询内容，只做字符串传递与 source 校验。

#### 6.1.3 探针门禁 probe

```leveelang
gate post_batch {
  probe {
    url: "http://{{target.host}}:8080/healthz"
    expect_status: 200
    expect_body: "ok"            # 可选，正则匹配响应体
    timeout: 10s
  }
}
```

#### 6.1.4 人工门禁 human

```leveelang
gate post_batch {
  human {
    message: "批次 {{batch.index}} 完成，请人工确认后继续"
    timeout: 30m
    notify: ["slack:#ops", "email:oncall@corp"]
  }
}
```

#### 6.1.5 Kubernetes 策略门禁 k8spolicy

`k8spolicy` 对声明中**内联携带**的 Kubernetes 工作负载清单做高危策略检查（privileged、hostPath、host 命名空间、root、未钉版镜像、缺资源限制等）。清单随声明传递，门禁不访问集群、也不需要 `GateRuntime` 配置，因此在任何部署形态下都可执行。

代码示例：k8spolicy 列表形态

```yaml
gates:
  - position: pre_apply
    k8spolicy:
      manifests:
        - |
          apiVersion: apps/v1
          kind: Deployment
          metadata:
            name: api
          spec:
            template:
              spec:
                containers:
                  - name: api
                    image: registry.example.com/api:1.2.3
                    securityContext:
                      privileged: false
```

代码示例：k8spolicy 单文档形态

```yaml
steps:
  - name: rollout
    action: shell.exec
    args:
      cmd: "kubectl apply -f manifest.yaml"
    verify:
      position: post_apply
      k8spolicy:
        manifest: |
          apiVersion: v1
          kind: Pod
          metadata:
            name: demo
          spec:
            containers:
              - name: demo
                image: demo:1
```

约束：

- `manifests`（字符串列表，每一项可包含多个 `---` 分隔的文档）与 `manifest`（单文档）至少提供其一；两者同时出现时 `manifests` 生效。
- `k8spolicy` 块内的声明字段压过 `params` 中的同名键；其余 `params` 原样传给门禁。
- 空块能通过解析，但在 plan 期被拒绝——没有清单可检查的门禁不能算通过；清单无法解析时门禁 fail-closed，`reason=manifest_unparsable`。
- `critical` 级发现阻断当前阶段，并给出字段定位与补救；`warning` 级只报告、不阻断。

策略集合与输出字段见 `docs/gates.md` 的 `k8spolicy` 节。

#### 6.1.6 内置验证谓词

除上述门禁类型外，LEVEELang 还提供一组内置验证谓词，可在 cmd / verify 内组合使用：

表：内置验证谓词

| 谓词 | 语义 | 参数 | 示例 |
| --- | --- | --- | --- |
| health.port(n) | 检查端口 n 是否监听 | port: int | `health.port(3306)` |
| process.exists(name) | 检查进程是否存在 | name: string | `process.exists("mysqld")` |
| cmd.run(command) | 执行命令并检查退出码 | command: string | `cmd.run("nginx -t")` |
| metric.qps | 查询 QPS 指标 | source, threshold | `metric.qps < 10000` |
| metric.error_rate | 查询错误率 | source, threshold | `metric.error_rate < 0.01` |
| slo.error_budget | 查询 SLO 错误预算剩余 | source, threshold | `slo.error_budget > 0.1` |

代码示例：内置验证谓词

```leveelang
gate post_batch {
  cmd {
    run: "levee-check health.port(3306) && levee-check process.exists(mysqld)"
    expect_exit: 0
  }
  slo {
    query: "metric.error_rate < 0.01 AND metric.qps > 1000"
    source: "prometheus"
  }
}
```

### 6.2 验证逻辑

#### 6.2.1 多验证 AND 逻辑

同一 gate 块内多个验证原语默认 AND 逻辑，全部通过才判定门禁通过：

```leveelang
gate post_batch {
  cmd { run: "...", expect_exit: 0 }    # 验证 1
  slo { query: "...", source: "..." }   # 验证 2
  probe { url: "...", expect_status: 200 }  # 验证 3
  # 三者全部通过才通过
}
```

#### 6.2.2 可配 OR 逻辑

需 OR 逻辑时用 `any` 块包裹，任一通过即判定通过：

```leveelang
gate post_batch {
  any {
    cmd { run: "check_local", expect_exit: 0 }
    probe { url: "http://{{target.host}}/healthz", expect_status: 200 }
  }
  # 任一通过即通过
}
```

`any` 块内可嵌套 `all` 块表达 AND-OR 组合，但不支持任意深度嵌套（最多 2 层，避免逻辑复杂化）：

```leveelang
gate post_batch {
  any {
    all {
      cmd { run: "check1", expect_exit: 0 }
      slo { query: "...", source: "..." }
    }
    probe { url: "...", expect_status: 200 }
  }
}
```

### 6.3 SLO 门禁

SLO 门禁分三段时序，覆盖变更前后全窗口（对应设计文档 4.4.5.2）。

表：SLO 门禁三段时序

| 时序 | 时机 | 语义 | 失败动作 |
| --- | --- | --- | --- |
| pre_apply | 变更前 | 查询 SLO 基线，确认变更前系统健康 | 不开始变更 |
| post_batch | 每批后 | 立即查询，确认本批未引入异常 | 阻断后续批次 + 触发回滚 |
| grace_period | 全部批次后 | 等待 grace period 后再查询，确认无延迟暴露异常 | 触发回滚 |

代码示例：SLO 门禁三段时序

```leveelang
# pre_apply：变更前基线
gate pre_apply {
  slo {
    query: "rate(mysql_errors_total[5m]) < 0.01"
    source: "prometheus"
  }
}

# post_batch：每批后
batches {
  strategy: "percent"
  steps: [1, 10, 50, 100]
  gate post_batch {
    slo {
      query: "rate(mysql_errors_total[5m]) < 0.01"
      source: "prometheus"
    }
  }
}

# post_apply + grace_period：全部变更后等待再查
gate post_apply {
  slo {
    query: "rate(mysql_errors_total[5m]) < 0.01"
    source: "prometheus"
    wait: 5m                # grace period，等待 5 分钟再查
  }
}
```

grace_period 配置：

- `wait` 字段声明 grace period 时长，缺省 5m。
- grace period 内不查询，仅等待，避免变更刚结束指标抖动误判。
- grace period 结束后查询，失败触发回滚。
- grace period 可由 workflow input 参数化：`wait: "{{input.grace_period}}"` 会在计划期被替换为具体时长（见 §2.1）。

重试与超时（对应设计文档 4.4.5.3）：

- 门禁失败可配置重试（默认 3 次，间隔 10s），避免瞬时抖动误判。
- 重试全失败才判定门禁失败。
- 门禁整体超时（默认 5min），超时判定失败。

---

## 第7章 回滚声明

### 7.1 回滚声明的两层归属

回滚声明分两层，语义严格区分（对应设计红线 R2：变更必须可回滚）。

表：回滚声明的两层归属

| 声明位置 | 定位 | 允许字段 | 执行路径 |
| --- | --- | --- | --- |
| `step` 内 `rollback` | **补偿契约**：这一步做完之后怎么撤销 | strategy / step / steps / snapshot_paths | rollback.Manager 按 (host, 前向步骤) 归因执行；snapshot 策略由 apply 前采集、回滚时恢复 |
| workflow 级 `rollback` | **运行态策略**：整次运行失败时怎么办 | on_failure / verify_after | 执行器在触发回滚前读取 plan 级策略 |

补偿契约必须声明在 step 内的原因：补偿账本按 `(host, 前向步骤)` 归属。workflow 级的撤销步骤无法归属到任何前向步骤——执行器只能要么对每个前向步骤重放整份全局撤销清单（同一效果被撤销多次），要么整份跳过（漏撤销）；workflow 级的 snapshot_paths 同样没有补偿基线可挂，逐 step 复制会在后续步骤改写之后再次采集，恢复出的不是 apply 前的原始基线。

编译期强制：workflow 级声明 strategy / step / steps / snapshot_paths 一律拒绝（错误码 LE097）。`dsl.Validator`（`levee compile` 路径）与 plan 生成（服务端 plan 路径）两处 fail-closed；规则落地前，这类声明会被解析、写入 plan、计入 plan_hash，却没有任何执行路径读取。

表：step 级 rollback 字段定义（补偿契约）

| 字段 | 类型 | 必需 | 语义 |
| --- | --- | --- | --- |
| strategy | string | 是 | 回滚策略：snapshot / undo-action / config-revert |
| step / steps | 块 | 否 | 撤销步骤声明（undo-action / config-revert 策略时必需） |
| idempotent（undo step 上） | bool | 否 | 声明该撤销步骤可安全重跑，缺省 false。**这是 v2 治理字段**：`rollback {}` 内每个 undo step 的 `idempotent` 进入 plan 哈希（`hash.go` canonicalRollbackStep，`omitempty` 故对未声明者哈希不变）、批准后不可改写；回滚补偿门禁 `compensationRepeatable`（`internal/rollback/manager.go`）读取它，在补偿证据无法定序、且并非每条已声明 undo step 都标 `idempotent: true` 时**拒绝重跑补偿**（有一条未声明即整份补偿视为不可重跑，避免半重复）。**与前瞻步上的同名 `idempotent` 区分**：后者只是 advisory、不进哈希、非门禁判据（见 §2.2 关键字清单与 §4.5 step 块） |
| snapshot_paths | list | 否 | snapshot 策略时要备份的目标机路径列表（apply 前采集，回滚时原样恢复） |

表：workflow 级 rollback 字段定义（运行态策略）

| 字段 | 类型 | 必需 | 语义 |
| --- | --- | --- | --- |
| on_failure | string | 否 | 失败触发策略：auto（缺省，失败即自动回滚）/ manual（抑制自动回滚，保留已应用批次，等待操作员手动回滚） |
| verify_after | bool | 否 | 回滚后是否验证，**缺省 false（opt-in）**：只有显式 `verify_after: true` 才在回滚完成后重跑验证，其余情形（未写 / `false`）不跑。装配已完成——`wiring` 为每次 run 注入 `rollback.PostRollbackVerifier`，且与执行本 plan 门禁的是同一个 `GateManager`，phase 模式（不指定门禁名）重跑的正是本 plan 声明的 post-apply 门禁。**为什么不是缺省 true**：本表从前写「缺省 true」而没有任何代码实现它（verifier 造好了却没人装配，该字段两种取值都不改变行为）；真按缺省 true 装配，会让所有在该能力之前写好的存量计划于升级后突然向目标机派发门禁命令，这是回滚路径上的新增副作用，与 `on_failure` 对遗留值一律保持历史行为的取舍相矛盾（理由见 `engine.postRollbackVerifyRequested`）。已知限制：由取消触发的回滚，其回滚后验证以 ctx 已取消告终而记为失败——该结果不进入 run 状态映射（`PostVerifyResult` 在 engine 之外无消费者），属咨询性记录，实现上有意不脱离 ctx 以免调用方已放弃后继续向目标机派发命令 |

回滚策略：

表：回滚策略清单

| 策略 | 语义 | 适用场景 |
| --- | --- | --- |
| snapshot | 按 apply 前快照恢复 | 文件配置、设备 running-config |
| undo-action | 执行逆操作动作 | schema 变更（pt-osc reverse）、包降级 |
| config-revert | 回退到上一版本配置 | Nginx 配置、防火墙规则 |

代码示例：step 级 snapshot 回滚（补偿契约）

```yaml
steps:
  - name: reload-nginx
    action: shell.exec
    args:
      cmd: "systemctl reload nginx"
    rollback:
      strategy: snapshot
      snapshot_paths: ["/etc/nginx/nginx.conf", "/etc/nginx/conf.d/"]
```

代码示例：step 级 undo-action 回滚

```yaml
steps:
  - name: migrate
    action: mysql.pt-online-schema-change
    args:
      table: "{{ input.table }}"
    rollback:
      strategy: undo-action
      step:
        name: undo_migrate
        action: mysql.pt-online-schema-change
        args:
          alter: "DROP COLUMN status"
```

代码示例：workflow 级运行态策略

```yaml
rollback:
  on_failure: "manual"    # 失败不自动回滚，等待人工决策
  verify_after: true
```

回滚执行策略（对应设计文档 4.4.6.3）：

1. 白名单：只有 step 声明了补偿契约的 workflow 才可自动回滚；workflow 级策略块本身不构成回滚计划。
2. 快照：按 apply 前创建的快照恢复。
3. 按批逆序：从最后一批向前逐批回滚，每批回滚后做回滚后验证。
4. 回滚不受窗口约束（对应设计文档 4.4.6.2）。
5. 运行态策略：`on_failure: manual` 时执行器不派发任何补偿指令，失败运行保留已应用批次并标记待人工回滚；其余取值（含缺省与历史遗留值）均为自动回滚。

### 7.2 run 级快照基线（独立原语）

§7.1 拒绝 workflow 级 `rollback.snapshot_paths`（LE097），理由是它没有补偿基线可挂。但"整次运行的前状态"是一个真实需求——比如一批 step 分别改了 `/etc/app.conf` 与 `/etc/app.d/`，step 级快照要为每一步各存一份前镜像，而运维真正想要的是**这次 run 开始前的那一份**。把它投影到每个 step 是语义错误（同一效果被撤销多次，且恢复出的是最后采集的那份，不是 run 的基线），所以本规范给它一个**独立原语**，而不是放宽 §7.1。

代码示例：run 级基线声明

```yaml
snapshot:
  scope: run
  paths:
    - /etc/app.conf
    - /etc/app.d/limits.conf
  type: file          # 可选，缺省 file
```

表：run 级 snapshot 字段定义

| 字段 | 类型 | 必需 | 语义 |
| --- | --- | --- | --- |
| scope | string | 是 | 只能是 `run`。`step` / `batch` 一律拒绝（LE098）——那正是 §7.1 拒绝的语义，放到下一层只会把同一个洞重新打开 |
| paths | list | 是 | 目标机上要采集的**绝对**路径；相对路径拒绝（LE101），因为相对路径在采集时与恢复时解析到的工作目录不同 |
| type | string | 否 | 采集语义：`file`（逐字节复制，缺省）/ `config`（按配置读取）；其他值拒绝（LE100） |

表：与 step 级 snapshot 的区别

| | step 级 `rollback.strategy: snapshot` | run 级 `snapshot` |
| --- | --- | --- |
| 采集时机 | 每个 (target, step) 执行前 | 首个 batch 之前，**整次 run 一次** |
| 记录数 | target × snapshot step | target（与 step 数、batch 数无关） |
| 恢复时机 | 补偿走到该 step 时 | 补偿全部完成之后一次 |
| 恢复顺序 | 按补偿逆序 | 最后写入，因此 run 的前状态对它覆盖的路径有最终发言权 |
| 缺采集器时 | no-op（未接线即不做） | **fail-closed**：拒绝本次 run（见下） |
| 与 `on_failure: manual` 同用 | 允许 | 允许：自动路径不做它不会执行的恢复，操作员触发回滚时由 `RollbackChange` 恢复（基线按 change id 存储） |

执行路径：`wiring` 在装配了 `--engine-snapshot-dir` 时把 `engine.RunSnapshotter` 注入执行器（与 step 级快照共用同一个 store 与通道缓存，一个配置项决定两者）；`engine` 在**所有锁已持有、任何目标尚未被改动**时采集一次，回滚路径在补偿走完之后恢复一次。

**为什么缺采集器时 fail-closed**：step 级快照没装就是 no-op，那是"未接线"的历史行为；而 run 级基线是**声明**——运维读到 `scope: run` 的语义就是"回滚会把这些路径还原"。若声明了却无处记录还照常执行，就会改掉一批从未留下前镜像的目标机，同时让运维相信回滚能还原。宁可拒绝这次 run。

**手动回滚路径**：`RollbackChange` / `levee rollback` 与闭包路径共用同一个快照 store 与同一个 `runRemoteSnapshotter`，因此在补偿走完之后同样恢复一次 run 基线；这正是 `on_failure: manual` 与本原语**可以同时声明**的原因（早期版本用 LE102 拒绝该组合，因为那时手动路径不恢复——采了没人用的基线比没有基线更糟）。恢复失败会被 `errors.Join` 合并进回滚结论，不会把"补偿成功"这一事实吞掉。

---

### 7.2 不可逆操作

部分动作天然不可逆（如 `DROP TABLE`、`DELETE FROM`、Kafka partition 增加），在模块声明 `irreversible: true`。

不可逆操作的处理：

1. workflow 使用不可逆动作时强制声明 `irreversible: true` 显式标记。
2. 强制进入白名单：显式允许该不可逆动作在该 workflow 使用。
3. 审批级别强制升高到 high（即使 workflow 声明 standard，编译期自动升高并告警 LE081）。（LE081 已撤回，见第 13 章）
4. **不可逆判定不决定回滚是否执行**：回滚 manager 不读该字段，wiring 使用 `WithWhitelistAll`。是否回滚、怎么回滚只取决于该 step 的 `rollback` 声明（§7.1）；没有声明就是 compensation gap，回滚 verdict 不得声称干净回滚。
5. **快照前像取决于声明与动作域**：`mysql.query` / `pg.query` 在 `strategy: snapshot` 时有内置的数据库前像采集（各自有边界）；其他动作只能靠 `snapshot_paths` 声明的文件。完整边界见 [`docs/recovery-capability-matrix.md`](recovery-capability-matrix.md)。

代码示例：不可逆操作标记

```leveelang
step drop_temp_table {
  action: "mysql.exec"
  args {
    host: "{{target.host}}"
    sql: "DROP TABLE temp_orders_2024"
  }
  irreversible: true    # 显式标记不可逆
  rollback {
    strategy: "snapshot"    # 不可逆操作强制 snapshot 回滚
    snapshot_paths: ["/var/lib/mysql/temp_orders_2024.ibd"]
  }
}

rollback {
  on_failure: "manual"    # 不可逆操作建议 manual 回滚（失败不自动回滚）
  verify_after: true
}
```

不可逆操作白名单在 workflow 头部声明（可选，缺省禁止不可逆动作）：

```leveelang
workflow cleanup-temp-tables {
  allow_irreversible: ["mysql.exec"]    # 白名单允许 mysql.exec 不可逆

  target { ... }
  step drop_temp_table {
    action: "mysql.exec"
    args { ... }
    irreversible: true
    rollback {
      strategy: "snapshot"
      snapshot_paths: ["/var/lib/mysql/temp_orders_2024.ibd"]
    }
  }
  rollback { on_failure: "manual" }    # 运行态策略：失败不自动回滚
}
```

---

## 第8章 编译期校验

### 8.1 校验规则

LEVEELang 编译为 IR（中间表示）时执行以下编译期校验，全部通过才进入 plan 阶段。校验失败产出错误码与精确位置，不进入运行期。

表：编译期校验规则

| 编号 | 校验项 | 校验内容 | 失败错误码 |
| --- | --- | --- | --- |
| V1 | 类型检查 | 所有字段值类型与声明类型匹配 | LE001 |
| V2 | 必需字段检查 | 必需字段是否声明 | LE002 |
| V3 | 枚举值检查 | 枚举字段取值在允许集合内 | LE003 |
| V4 | 标签表达式语法 | target query 语法合法、括号匹配、正则合法 | ~~LE010~~（代码已撤回） |
| V5 | 标签键名规范 | 标签键符合命名规范（小写字母数字下划线） | ~~LE011~~（代码已撤回） |
| V6 | 批次定义合法性 | 百分比数组递增、末尾 100、首批 ≤5% | LE031/LE032/LE033 |
| V7 | 批次策略一致性 | strategy 与 steps 类型匹配 | LE034 |
| V8 | step 引用前步输出 | 被引用 step 存在、output 字段存在、类型匹配 | ~~LE061~~（代码已撤回） |
| V9 | 依赖引用与无环 | `depends_on` 引用的 step 必须存在（LE104），依赖不构成循环（LE071）；顺序由 `dsl.OrderStepsByDependsOn` 稳定生成 | LE071 / LE104 |
| V10 | action 模块存在 | 引用的 module.name 在已加载清单内 | ~~LE041~~（代码已撤回） |
| V11 | action 参数契约 | args 满足动作声明的参数契约 | ~~LE042~~（代码已撤回） |
| V12 | verify 表达式语法 | cmd / slo / probe 表达式语法合法 | LE051 |
| V13 | rollback action 白名单 | rollback 引用的 action 在白名单内 | ~~LE081~~（代码已撤回） |
| V14 | 不可逆动作白名单 | 判定为不可逆的 action（显式 irreversible: true 或引擎固有词表命中）在 workflow 级 allow_irreversible 内；缺席的名单 = 什么都没授权 | LE082 |
| V15 | 不可逆动作审批级别 | 含不可逆动作的 workflow approval level ≥ high | ~~LE083~~（代码已撤回） |
| V16 | rollback 补偿声明 | 治理红线 R2：变更必须可回滚。当前实现不阻断编译——未声明补偿的 workflow 在 dry-run 预览中告警，强制落地见 docs/product-roadmap.md | ~~LE091~~（代码已撤回）（规划） |
| V17 | target 必需 | workflow 必须声明 target 块 | LE092 |
| V18 | step 必需 | workflow 至少声明一个 step | LE093 |
| V19 | window 时间合法 | start / end 均为合法 HH:MM 且 start != end；timezone 可解析；days 属于 Mon..Sun | LE020 / LE021 / LE003 |
| V20 | timezone 合法 | timezone 为合法 IANA 时区名 | LE021 |
| V21 | 资产类型白名单 | target.type 在资产类型白名单内 | ~~LE012~~（代码已撤回） |
| V22 | approval 约束 | high 级别 exclude_initiator 强制 true | ~~LE043~~（代码已撤回） |
| V23 | 命名唯一性 | step 名称、input 参数名在 workflow 内唯一 | LE002 |
| V24 | rollback 归属分层 | workflow 级 rollback 仅允许 on_failure / verify_after；strategy / step / steps / snapshot_paths 必须声明在被补偿的 step 内 | LE097 |

### 8.2 错误码定义

错误码格式 `LE###`，三位数字，按类别分段。

表：错误码定义

> **代码撤回（2026-10-12）**：下表带删除线的错误码**已从实现中撤回**——它们在实现里登记了，却没有任何代码产出它们（登记一个不能产出的错误码，比不登记更糟：它会让人以为编译器能报这个错）。被撤回的是**码**，不是**特性**：标签表达式、依赖引用（DAG）、step 输出引用、action/审批的编译期校验等特性在下文仍标注为「尚未实现」，等它的产出点落地时再登记错误码。
> 同一天 **LE102 反向落地**：`fixed step count` 非正一向由 `internal/dsl/validator.go` 报出，却不在表内——方向相反、同样是真的。守卫 `internal/errors/catalogue_producer_test.go` 现在双向钉住这件事：目录里的每个码都必须有产出方，任何产出方报的码都必须在目录里。
> **2026-10-28 撤回 LE004**：input 计划期解析（`dsl.ResolveInputs`）落地后，「声明/引用但无人解析」不再是一个真实条件——两类失败（未声明引用、必填/类型不符）改为 plan 期的具名错误（`dsl.ErrInput*`），不再是编译期 code。
> **2026-10-31 重新登记 LE071 + 新增 LE104**：`depends_on` 此前被解析、登上 AST/IR、被交付示例使用，却没有任何消费点——plan 按声明顺序执行，声明在前的依赖被静默违反。`dsl.OrderStepsByDependsOn` 现在按依赖稳定排序（对已按依赖书写的 workflow 逐字节不变），LE071（环）因此有了产出方而重新登记，并新增 LE104（引用了不存在的 step）。
> 注意：LE102 这个**编号被复用**。它最早用于 `on_failure: manual` 与快照的组合拒绝（见上文「手动回滚路径」），那条路学会恢复基线后该码被撤回；现在同一个编号给了 `fixed step count` 非正校验。两件事共用一个编号，不会同时存在，但引用旧文档时以撤回记录为准。

| 错误码 | 类别 | 含义 | 严重度 |
| --- | --- | --- | --- |
| LE001 | 类型 | 类型不匹配 | error |
| LE002 | 结构 | 必需字段缺失或命名重复 | error |
| LE003 | 类型 | 枚举值非法 | error |
| ~~LE004~~（代码已撤回） | 类型 | 声明/引用了 input 参数，但没有任何代码路径注入或替换取值（2026-10-28 撤回：input 计划期解析已落地，该条件不再存在） | — |
| ~~LE010~~（代码已撤回） | 标签 | 标签表达式语法错误 | error |
| ~~LE011~~（代码已撤回） | 标签 | 标签键名不符合命名规范 | error |
| ~~LE012~~（代码已撤回） | 标签 | 资产类型不在白名单 | error |
| LE020 | 窗口 | 时间格式非法或 start ≥ end | error |
| LE021 | 窗口 | timezone 非合法 IANA 名称 | error |
| LE031 | 批次 | 百分比数组非递增 | error |
| LE032 | 批次 | 百分比数组末尾非 100 | error |
| LE033 | 批次 | 首批超过 5%（金丝雀原则） | warning |
| LE034 | 批次 | strategy 与 steps 类型不匹配 | error |
| ~~LE041~~（代码已撤回） | 动作 | action 模块或动作不存在 | error |
| ~~LE042~~（代码已撤回） | 动作 | action 参数不满足契约 | error |
| ~~LE043~~（代码已撤回） | 审批 | high 级别未排除发起人 | error |
| LE044 | 审批 | 审批级别非法（非三类之一） | error |
| LE051 | 门禁 | verify / gate 表达式语法错误 | error |
| LE052 | 门禁 | batches 缺省 post_batch 门禁 | warning |
| ~~LE061~~（代码已撤回） | 引用 | 引用前步输出不存在或类型不匹配 | error |
| LE071 | 依赖 | step 依赖构成循环 | error |
| LE104 | 依赖 | step 的 `depends_on` 引用了不存在的 step | error |
| ~~LE081~~（代码已撤回） | 回滚 | rollback action 不在白名单 | error |
| LE082 | 回滚 | 不可逆动作不在 allow_irreversible | error |
| ~~LE083~~（代码已撤回） | 回滚 | 含不可逆动作但审批级别 < high | error |
| ~~LE091~~（代码已撤回） | 结构 | 缺少 rollback 块 | error |
| LE092 | 结构 | 缺少 target 块 | error |
| LE093 | 结构 | 缺少 step 块 | error |
| LE094 | 结构 | 缺少 approval 块（将用缺省 standard，仅 warning） | warning |
| LE095 | 结构 | 缺少 window 块（无窗口约束，仅 warning） | warning |
| LE096 | 结构 | 缺少 batches 块（单批全量，仅 warning） | warning |
| LE097 | 结构 | workflow 级 rollback 声明了无法归属的补偿内容（strategy / step / steps / snapshot_paths）——必须声明在被补偿的 step 内 | error |
| LE098 | 快照 | run 级 snapshot 的 scope 必须是 `run`（step / batch 级没有补偿基线，见 §7.2） | error |
| LE099 | 快照 | run 级 snapshot 未声明 paths（无可采集对象） | error |
| LE100 | 快照 | run 级 snapshot 的 type 非法（允许：file / config） | error |
| LE101 | 快照 | run 级 snapshot 的 path 必须是绝对路径 | error |
| LE102 | 批次 | fixed step 数量非正 | error |

严重度语义：

- error：编译失败，不进入 plan 阶段。
- warning：编译通过，但产出告警，建议修正。warning 不阻断流程，但会在 plan 报告中列出供审批人参考。

错误输出格式：

```
LE042: action 参数不满足契约（代码已撤回，2026-10-12：无产生方）
  file: workflows/db-migrate.leveelang
  line: 18, column: 5
  step: migrate
  action: mysql.pt-online-schema-change
  missing required param: alter
  expected: string, got: (unset)
```

---

## 第9章 完整示例

> **状态（2026-10-28）**：本章示例中的 `input` 声明与 `{{input.x}}` 引用**已实现**——取值在计划期从本次运行的参数袋解析（缺失则用声明默认值），替换后的值进计划哈希。

### 9.1 示例：补丁灰度

场景：对一批 Linux 主机执行 OS 补丁灰度升级，按 AZ 分批，首批 1 台金丝雀，批次间 SLO 与健康门禁，回滚用包降级。

代码示例：补丁灰度 workflow

```leveelang
workflow patch-rolling {
  # 输入参数：补丁包名与版本
  input {
    pkg_name: string              # 补丁包名，如 kernel
    pkg_version: string           # 目标版本，如 5.15.0-91
    grace_period: duration = 5m   # SLO 门禁 grace period
  }

  # 目标集：所有 az=a 的生产 Linux 主机
  target {
    type: "host"
    query: "os=linux AND env=prod AND az=a"
    min_count: 1
    max_count: 500
  }

  # 变更窗口：周末 02:00-06:00 上海时间
  window {
    start: "02:00"
    end:   "06:00"
    timezone: "Asia/Shanghai"
    days: ["Sat", "Sun"]
  }

  # 批次：1 台金丝雀 → 10% → 50% → 100%
  batches {
    strategy: "percent"
    steps: [1, 10, 50, 100]
    gate post_batch {
      # 命令门禁：检查关键服务存活
      cmd {
        run: "systemctl is-active sshd && systemctl is-active crond"
        expect_exit: 0
      }
      # SLO 门禁：错误率与延迟
      slo {
        query: "rate(node_load1[5m]) < 4 AND rate(node_network_drop_total[5m]) < 0.01"
        source: "prometheus"
      }
    }
  }

  # 审批：高危（补丁影响内核）
  approval {
    level: high
    min_approvers: 2
    exclude_initiator: true
    timeout: 4h
  }

  # 步骤 1：扫描漏洞
  step scan {
    action: "patch.scan"
    args {
      host: "{{target.host}}"
      pkg: "{{input.pkg_name}}"
    }
    output {
      vulnerable: bool
      current_version: string
    }
  }

  # 步骤 2：升级补丁（依赖 scan 输出）
  step upgrade {
    action: "pkg.upgrade"
    args {
      host: "{{target.host}}"
      name: "{{input.pkg_name}}"
      version: "{{input.pkg_version}}"
    }
    requires_reboot: true     # 内核补丁需重启
    depends_on: ["scan"]

    # 补偿契约：包降级到原版本（声明在被补偿的 step 内，见 §7.1）
    rollback {
      strategy: "undo-action"
      step downgrade {
        action: "pkg.downgrade"
        args {
          host: "{{target.host}}"
          name: "{{input.pkg_name}}"
          version: "{{step.scan.output.current_version}}"
        }
      }
    }
  }

  # 步骤 3：重启后健康检查
  step health_check {
    action: "shell.exec"
    args {
      host: "{{target.host}}"
      cmd: "uname -r && systemctl is-active sshd"
    }
    verify {
      cmd {
        run: "uname -r | grep -q {{input.pkg_version}}"
        expect_exit: 0
      }
    }
    depends_on: ["upgrade"]
  }

  # 回滚运行态策略：失败即自动回滚（补偿契约已声明在被补偿的 step 内，见 §7.1）
  rollback {
    on_failure: "auto"
    verify_after: true
  }

  # 变更后 grace period SLO 门禁
  gate post_apply {
    slo {
      query: "rate(node_load1[5m]) < 4"
      source: "prometheus"
      wait: "{{input.grace_period}}"
    }
  }
}
```

逐行注释要点：

- input 声明补丁包名、版本、grace period，类型化且 grace period 有默认值。
- target 用标签表达式圈选 az=a 的生产 Linux 主机，限 1-500 台。
- window 限定周末 02:00-06:00 上海时间窗口。
- batches 按 1/10/50/100 百分比分批，批次间插命令门禁（服务存活）与 SLO 门禁（负载、丢包）。
- approval 高危审批，2 人审批且排除发起人。
- step scan 扫描漏洞并输出当前版本，step upgrade 升级并声明需重启，step health_check 重启后验证内核版本。
- step 间通过 output 传递 current_version，回滚时降级到该版本。
- step upgrade 内的补偿契约用 undo-action 策略，执行 pkg.downgrade 降级；workflow 级 rollback 只声明运行态策略（on_failure），不含补偿内容（§7.1）。
- post_apply 门禁等待 grace period 后查 SLO。

### 9.2 示例：数据库 schema 变更

场景：对 MySQL 订单库执行 schema 变更，加列 status，按主库逐个切换，pt-osc 在线变更，回滚用 pt-osc reverse。

代码示例：数据库 schema 变更 workflow

```leveelang
workflow db-migrate-orders {
  input {
    table: string                # 待迁移表名
    alter_sql: string            # ALTER 语句
    grace_period: duration = 5m  # SLO 门禁 grace period
  }

  # 目标集：所有 orders-db 集群的 MySQL 主库
  target {
    type: "mysql"
    query: "role=primary AND cluster=orders-db"
    min_count: 1
  }

  # 变更窗口：凌晨 02:00-04:00
  window {
    start: "02:00"
    end:   "04:00"
    timezone: "Asia/Shanghai"
  }

  # 批次：每台主库逐个切换（避免多主库并发 DDL）
  batches {
    strategy: "one-per-target"
    gate post_batch {
      # SLO 门禁：错误率
      slo {
        query: "rate(mysql_errors_total[5m]) < 0.01"
        source: "prometheus"
      }
      # 命令门禁：主库存活
      cmd {
        run: "mysqladmin ping -h {{target.host}}"
        expect_exit: 0
        expect_stdout: "mysqld is alive"
      }
    }
  }

  # 审批：高危（schema 变更）
  approval {
    level: high
    min_approvers: 2
    exclude_initiator: true
    timeout: 4h
  }

  # 步骤：pt-osc 在线 schema 变更
  step migrate {
    action: "mysql.pt-online-schema-change"
    args {
      host: "{{target.host}}"
      table: "{{input.table}}"
      alter: "{{input.alter_sql}}"
    }
    requires_reboot: false
    irreversible: false

    # 补偿契约：pt-osc reverse（白名单逆操作，声明在被补偿的 step 内，见 §7.1）
    rollback {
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

  # 回滚运行态策略：失败即自动回滚（补偿契约已声明在被补偿的 step 内，见 §7.1）
  rollback {
    on_failure: "auto"
    verify_after: true
  }

  # 变更后 grace period SLO 门禁
  gate post_apply {
    slo {
      query: "rate(mysql_errors_total[5m]) < 0.01"
      source: "prometheus"
      wait: "{{input.grace_period}}"
    }
  }
}
```

逐行注释要点：

- input 声明表名、ALTER 语句、grace period，参数化便于复用。
- target 选所有 orders-db 集群的 MySQL 主库，至少 1 台。
- window 限定凌晨 02:00-04:00 低峰窗口。
- batches 用 one-per-target 策略，每台主库逐个切换，避免多主库并发 DDL。
- 批次间 SLO 门禁（错误率）与命令门禁（mysqladmin ping）。
- approval 高危审批，schema 变更属高危。
- step migrate 调用 pt-osc 在线变更，不可逆性 false。
- step migrate 内的补偿契约用 undo-action，执行 pt-osc reverse 删除新列；workflow 级 rollback 只声明运行态策略（§7.1）。
- post_apply 门禁等待 grace period 后查错误率。

### 9.3 示例：网络设备配置变更

场景：对一批防火墙下发 ACL 规则更新，先 canary 分组验证连通性，再全量，回滚用配置回退。

代码示例：网络设备配置变更 workflow

```leveelang
workflow firewall-acl-update {
  input {
    acl_rules: string            # ACL 规则配置文件路径
    canary_group: string = "canary"  # 金丝雀分组标签
  }

  # 目标集：所有生产防火墙
  target {
    type: "firewall"
    query: "env=prod AND vendor=fortinet"
    min_count: 1
  }

  # 变更窗口：工作日 23:00-02:00 维护窗口
  window {
    start: "23:00"
    end:   "02:00"
    timezone: "Asia/Shanghai"
    days: ["Mon", "Tue", "Wed", "Thu", "Fri"]
  }

  # 批次：先 canary 分组，后全量（历史示例：by-tag 策略已从词表移除，见 §4.3「已移除的策略」）
  batches {
    strategy: "by-tag"
    steps: [
      { tags: [canary], name: "canary-batch" },
      { tags: [primary], name: "primary-batch" }
    ]
    gate post_batch {
      # 探针门禁：业务连通性
      probe {
        url: "http://monitor.corp/api/connectivity?from=app&to=db"
        expect_status: 200
        expect_body: "\"ok\":true"
        timeout: 30s
      }
      # SLO 门禁：丢包率
      slo {
        query: "rate(node_network_drop_total[5m]) < 0.001"
        source: "prometheus"
      }
    }
  }

  # 审批：高危（防火墙全量变更）
  approval {
    level: high
    min_approvers: 2
    exclude_initiator: true
    timeout: 4h
  }

  # 步骤 1：备份当前配置
  step backup {
    action: "net.config-backup"
    args {
      host: "{{target.host}}"
      dest: "/backup/firewall/{{target.host}}-{{run.id}}.cfg"
    }
    output {
      backup_path: string
    }
  }

  # 步骤 2：下发新 ACL
  step update_acl {
    action: "net.acl-update"
    args {
      host: "{{target.host}}"
      rules: "{{input.acl_rules}}"
    }
    depends_on: ["backup"]
  }

  # 步骤 3：提交配置
  step commit {
    action: "net.config-commit"
    args {
      host: "{{target.host}}"
    }
    depends_on: ["update_acl"]

    # 补偿契约：回退到备份配置（声明在被补偿的 step 内，见 §7.1）
    rollback {
      strategy: "config-revert"
      step revert {
        action: "net.config-restore"
        args {
          host: "{{target.host}}"
          from: "{{step.backup.output.backup_path}}"
        }
      }
    }
  }

  # 回滚运行态策略：失败即自动回滚（补偿契约已声明在被补偿的 step 内，见 §7.1）
  rollback {
    on_failure: "auto"
    verify_after: true
  }

  # 变更后探针门禁
  gate post_apply {
    probe {
      url: "http://monitor.corp/api/connectivity?from=app&to=db"
      expect_status: 200
      timeout: 30s
    }
  }
}
```

逐行注释要点：

- input 声明 ACL 规则文件路径与 canary 分组标签。
- target 选所有生产 Fortinet 防火墙。
- window 限定工作日夜间维护窗口。
- batches 用 by-tag 策略（历史口径：该策略已从词表移除，见 §4.3「已移除的策略」），先 canary 分组后 primary 分组。
- 批次间探针门禁（业务连通性）与 SLO 门禁（丢包率）。
- approval 高危审批，防火墙全量变更属高危。
- step backup 备份当前配置并输出备份路径，step update_acl 下发新 ACL，step commit 提交配置。
- step 间通过 output 传递 backup_path，回滚时从该路径恢复。
- step commit 内的补偿契约用 config-revert 策略，执行 net.config-restore 从备份恢复；workflow 级 rollback 只声明运行态策略（§7.1）。
- post_apply 探针门禁验证业务连通性。

### 9.4 示例：批量文件分发

场景：向一批 Web 服务器分发新配置文件，按上游分组分批，分发后验证文件校验和，回滚用旧文件恢复。

代码示例：批量文件分发 workflow

```leveelang
workflow distribute-config {
  input {
    src_file: string             # 源文件路径（控制端）
    dest_path: string            # 目标路径
    checksum: string             # 期望校验和（sha256）
    file_mode: string = "0644"   # 文件权限，默认 0644
  }

  # 目标集：所有生产 Web 服务器
  target {
    type: "host"
    query: "role=web AND env=prod"
    min_count: 1
    max_count: 200
  }

  # 变更窗口：任意时刻（低风险配置分发）
  window {
    start: "00:00"
    end:   "23:59"
    timezone: "Asia/Shanghai"
  }

  # 批次：按上游分组分批
  batches {
    strategy: "by-group"
    steps: [
      { group: upstream-a, name: "upstream-a-batch" },
      { group: upstream-b, name: "upstream-b-batch" },
      { group: upstream-c, name: "upstream-c-batch" }
    ]
    gate post_batch {
      # 命令门禁：校验和匹配
      cmd {
        run: "sha256sum {{input.dest_path}} | awk '{print $1}'"
        expect_stdout: "{{input.checksum}}"
        expect_exit: 0
      }
      # 探针门禁：Nginx 配置语法检查
      probe {
        url: "http://{{target.host}}:8080/nginx-status"
        expect_status: 200
        timeout: 10s
      }
    }
  }

  # 审批：标准（配置文件分发，低风险）
  approval {
    level: standard
    min_approvers: 1
    timeout: 24h
  }

  # 步骤 1：备份现有文件
  step backup {
    action: "file.copy"
    args {
      src: "{{input.dest_path}}"
      dest: "{{input.dest_path}}.bak.{{run.id}}"
      host: "{{target.host}}"
    }
    output {
      backup_path: string
    }
  }

  # 步骤 2：分发新文件
  step distribute {
    action: "file.copy"
    args {
      src: "{{input.src_file}}"
      dest: "{{input.dest_path}}"
      mode: "{{input.file_mode}}"
      host: "{{target.host}}"
    }
    depends_on: ["backup"]

    # 补偿契约：恢复备份文件后 reload 使恢复的配置生效（两个回滚步骤
    # 属于同一个补偿单元，声明在被补偿的 step 内，见 §7.1）
    rollback {
      strategy: "undo-action"
      step restore {
        action: "file.copy"
        args {
          src: "{{step.backup.output.backup_path}}"
          dest: "{{input.dest_path}}"
          host: "{{target.host}}"
        }
      }
      step reload_after_rollback {
        action: "svc.reload"
        args {
          name: "nginx"
          host: "{{target.host}}"
        }
      }
    }
  }

  # 步骤 3：reload 服务使配置生效
  step reload {
    action: "svc.reload"
    args {
      name: "nginx"
      host: "{{target.host}}"
    }
    verify {
      cmd {
        run: "nginx -t"
        expect_exit: 0
      }
    }
    depends_on: ["distribute"]
  }

  # 回滚运行态策略：失败即自动回滚（补偿契约已声明在被补偿的 step 内，见 §7.1）
  rollback {
    on_failure: "auto"
    verify_after: true
  }
}
```

逐行注释要点：

- input 声明源文件、目标路径、期望校验和、文件权限，权限有默认值 0644。
- target 选所有生产 Web 服务器，限 1-200 台。
- window 全天窗口（配置分发低风险，但仍声明窗口便于审计）。
- batches 用 by-group 策略，按上游分组分三批。
- 批次间命令门禁（校验和匹配）与探针门禁（Nginx 状态）。
- approval 标准审批，配置文件分发属低风险。
- step backup 备份现有文件并输出备份路径，step distribute 分发新文件，step reload reload Nginx 并内联 verify 检查配置语法。
- step distribute 内的补偿契约用 undo-action 策略，恢复备份文件后 reload，含两个回滚步骤。
- workflow 级 rollback 只声明运行态策略：失败即自动回滚（on_failure: auto）。verify_after: true 表示回滚后应验证（回滚后验证器已实现，生产装配接管后生效，见 §7.1）。

---

## 第10章 MVP 阶段限制

### 10.1 MVP 用 YAML 子集

MVP 阶段（3 个月）不实现完整 LEVEELang 语法与编译器，而是用 YAML 子集表达 workflow，由 MVP 解析器做基础校验后执行。完整 LEVEELang 编译期类型检查在 V1（6 个月）引入。

原因：

1. MVP 优先保证"第一天能干活"，单二进制零依赖，不引入编译器复杂度。
2. YAML 子集兼容现有运维心智，降低迁移门槛。
3. 兼容层可导入现有 Ansible playbook，作为过渡。
4. 完整类型系统与 IR 编译器工程量大，放 V1 交付。

### 10.2 V1 引入完整语法

V1 阶段引入完整 LEVEELang：

- 完整语法解析器（本文档定义的全部关键字与类型）。
- 编译期类型检查（第 8 章 V1-V24 全部校验项）。
- IR（中间表示）与 plan 哈希锁定。
- 错误码 LE001-LE099 全部实现。
- IDE 插件（语法高亮、补全、错误提示）。

### 10.3 MVP 支持的 YAML 子集字段

MVP 阶段 YAML 子集支持以下字段，对应本文档的目标语义但语法为 YAML：

表：MVP YAML 子集字段

| YAML 字段 | 对应 LEVEELang 字段 | MVP 支持 | 限制 |
| --- | --- | --- | --- |
| name | workflow name | 是 |  |
| target.type | target.type | 是 | 仅 host / mysql；mysql target 的动作模块（`mysql.query` / `mysql.pt_osc` / `mysql.replica_switch`）已实现并通过 CI（见 `internal/executor/modules/mysql`），§5.2 的模块表把 mysql 归入 V1 扩展是历史口径 |
| target.query | target.query | 是 | 仅 key=value 简单表达式 |
| target.hosts | target（静态） | 是 | 静态主机列表 |
| window.start | window.start | 是 |  |
| window.end | window.end | 是 |  |
| window.timezone | window.timezone | 是 | 缺省 UTC |
| batches.strategy | batches.strategy | 是 | percent / fixed / serial / one-per-target（见 4.x 批次策略清单） |
| batches.steps | batches.steps | 是 | 仅百分比数组 |
| approval.level | approval.level | 是 | standard / high / emergency |
| approval.min_approvers | approval.min_approvers | 是 |  |
| approval.timeout | approval.timeout | 是 |  |
| steps[].name | step name | 是 |  |
| steps[].action | step.action | 是 | 仅 MVP 内置模块 |
| steps[].args | step.args | 是 |  |
| steps[].verify | step.verify | 是 | 仅 cmd 门禁 |
| gates[].position | gate position | 是 | 仅 post_batch / post_apply |
| gates[].cmd | gate.cmd | 是 |  |
| gates[].slo | gate.slo | 是 | 仅 PromQL 查询 |
| steps[].rollback.strategy | step 级 rollback.strategy | 是（被补偿的 step） | snapshot / undo-action |
| steps[].rollback.step | step 级撤销步骤 | 是（undo-action / config-revert 时） |  |
| steps[].rollback.snapshot_paths | snapshot 采集路径 | 否 | snapshot 策略时 |
| rollback.on_failure | workflow 级运行态策略 | 否 | auto / manual（缺省 auto） |

MVP 不支持（V1 引入）：

- 完整标签表达式（key!=value、key in []、key matches regex）。
- by-tag / by-group 批次策略。
- probe / human 门禁。
- 内置验证谓词（health.port、process.exists 等）。
- step output 与隐式依赖。
- 不可逆动作标记与白名单。
- undo-action / config-revert 回滚策略。
- 编译期类型检查与 IR。
- 完整错误码（仅基础错误，无类型错误）。

MVP 阶段 workflow 示例（YAML 子集）：

```yaml
name: patch-rolling-mvp
target:
  type: host
  query: "os=linux AND env=prod"
  min_count: 1
  max_count: 100
window:
  start: "02:00"
  end: "06:00"
  timezone: "Asia/Shanghai"
batches:
  strategy: percent
  steps: [1, 10, 50, 100]
approval:
  level: high
  min_approvers: 2
  timeout: 4h
steps:
  - name: upgrade
    action: pkg.upgrade
    args:
      name: kernel
      version: 5.15.0-91
gates:
  - position: post_batch
    cmd:
      run: "systemctl is-active sshd"
      expect_exit: 0
  - position: post_apply
    slo:
      query: "rate(node_load1[5m]) < 4"
      source: prometheus
rollback:
  strategy: snapshot
  on_failure: auto
```

该 YAML 子集在 MVP 阶段由解析器做基础校验（必需字段、枚举值、批次合法性），不做完整类型检查。V1 阶段同一 workflow 可改写为 LEVEELang 语法获得完整编译期校验。

---

## 附录 A 关键字速查

表：LEVEELang 关键字速查表

| 关键字 | 类别 | 出现位置 | 简述 |
| --- | --- | --- | --- |
| workflow | 声明 | 顶层 | 声明工作流 |
| input | 声明 | workflow 内 | 声明输入参数（计划期解析取值） |
| target | 声明 | workflow 内 | 声明目标集 |
| window | 声明 | workflow 内 | 声明变更窗口 |
| batches | 声明 | workflow 内 | 声明批次策略 |
| approval | 声明 | workflow 内 | 声明审批要求 |
| step | 声明 | workflow 内 | 声明步骤 |
| gate | 声明 | workflow / batches 内 | 声明验证门禁 |
| rollback | 声明 | workflow 内 | 声明回滚计划 |
| action | 字段 | step 内 | 引用动作模块 |
| args | 声明 | step 内 | 声明动作参数 |
| output | 声明 | step 内 | 声明步骤输出 |
| verify | 声明 | step 内 | 声明步骤级验证 |
| batch | 字段 | step 内 | 覆盖批次策略 |
| depends_on | 字段 | step 内 | 显式依赖声明 |
| slo | 块 | gate 内 | SLO 门禁 |
| cmd | 块 | gate / verify 内 | 命令门禁 |
| probe | 块 | gate 内 | 探针门禁 |
| human | 块 | gate 内 | 人工门禁 |
| all | 块 | gate 内 | AND 逻辑组合 |
| any | 块 | gate 内 | OR 逻辑组合 |
| pre_apply | 修饰 | gate 位置 | 变更前 |
| post_batch | 修饰 | gate 位置 | 每批后 |
| post_apply | 修饰 | gate 位置 | 全部变更后 |
| rest | 修饰 | 批次声明 | 剩余全部 |
| auto | 修饰 | on_failure | 自动触发 |
| manual | 修饰 | on_failure | 人工触发 |
| allow_irreversible | 字段 | workflow 内 | 不可逆动作白名单 |

---

## 附录 B 类型速查

表：LEVEELang 类型速查表

| 类型 | 字面量示例 | 用途 |
| --- | --- | --- |
| string | `"mysql"` | 名称、命令、路径 |
| int | `42` | 数量、退出码 |
| float | `0.01` | 阈值、比率 |
| bool | `true` / `false` | 开关、标记 |
| duration | `5m` / `4h` / `30s` | 超时、grace period |
| percent | `10%` | 批次百分比 |
| label_expr | `role=primary AND az=a` | target query |
| percent_array | `[1, 10, 50, 100]` | batches 划分 |
| approval_level | `standard` / `high` / `emergency` | approval level |
| action_ref | `mysql.pt-online-schema-change` | step action |
| target_ref | `{{target.host}}` | 引用目标属性 |
| input_ref | `{{input.table}}` | 引用输入参数（计划期替换为具体值） |
| output_ref | `{{step.migrate.output}}` | 引用前步输出（尚未实现；LE061 已撤回） |

---

## 附录 C 错误码速查

表：错误码速查表

| 错误码 | 严重度 | 含义 |
| --- | --- | --- |
| LE001 | error | 类型不匹配 |
| LE002 | error | 必需字段缺失或命名重复 |
| LE003 | error | 枚举值非法 |
| ~~LE004~~（代码已撤回） | — | input 参数被声明/引用但无人解析（2026-10-28 撤回：计划期解析已落地） |
| ~~LE010~~（代码已撤回） | error | 标签表达式语法错误 |
| ~~LE011~~（代码已撤回） | error | 标签键名不符合命名规范 |
| ~~LE012~~（代码已撤回） | error | 资产类型不在白名单 |
| LE020 | error | 时间格式非法或 start ≥ end |
| LE021 | error | timezone 非合法 IANA 名称 |
| LE031 | error | 百分比数组非递增 |
| LE032 | error | 百分比数组末尾非 100 |
| LE033 | warning | 首批超过 5% |
| LE034 | error | strategy 与 steps 类型不匹配 |
| ~~LE041~~（代码已撤回） | error | action 模块或动作不存在 |
| ~~LE042~~（代码已撤回） | error | action 参数不满足契约 |
| ~~LE043~~（代码已撤回） | error | high 级别未排除发起人 |
| LE044 | error | 审批级别非法 |
| LE051 | error | verify / gate 表达式语法错误 |
| LE052 | warning | batches 缺省 post_batch 门禁 |
| ~~LE061~~（代码已撤回） | error | 引用前步输出不存在或类型不匹配 |
| ~~LE071~~（代码已撤回） | error | DAG 存在循环 |
| ~~LE081~~（代码已撤回） | error | rollback action 不在白名单 |
| LE082 | error | 不可逆动作不在 allow_irreversible |
| ~~LE083~~（代码已撤回） | error | 含不可逆动作但审批级别 < high |
| ~~LE091~~（代码已撤回） | error | 缺少 rollback 块 |
| LE092 | error | 缺少 target 块 |
| LE093 | error | 缺少 step 块 |
| LE094 | warning | 缺少 approval 块 |
| LE095 | warning | 缺少 window 块 |
| LE096 | warning | 缺少 batches 块 |
| LE097 | error | workflow 级 rollback 声明了无法归属的补偿内容（须声明在 step 内） |
| LE098 | error | run 级 snapshot 的 scope 必须是 run |
| LE099 | error | run 级 snapshot 未声明 paths |
| LE100 | error | run 级 snapshot 的 type 非法 |
| LE101 | error | run 级 snapshot 的 path 必须是绝对路径 |
| LE102 | error | fixed step 数量非正 |
