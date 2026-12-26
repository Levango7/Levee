# 范围冻结落地清单（Scope Freeze）

| 元信息项 | 内容 |
| --- | --- |
| 文档标题 | 范围冻结落地清单（Scope Freeze） |
| 文档类型 | 治理（执行 ADR-011 §2.4） |
| 日期 | 2026-12-20 |
| 上游 | [`ADR-011`](adr/ADR-011-execution-control-plane-positioning.md) §2.4、`docs/product-roadmap.md` 顶部冻结说明 |
| 检查器 | `scripts/check_scope_freeze.py`（测试：`scripts/test_scope_freeze.py`） |

> ADR-011 决定：**首销楔子只打 MySQL / PostgreSQL 核心库高危变更**；从 2026-12-12 起，
> 下列非楔子面**不再新增功能**，只做维护、安全与硬化修复；例外必须有产品负责人书面批准，
> 并说明它如何服务数据库楔子试点。本页把这条决定变成**可查、可执行的清单**。

## 1. 冻结面 → 代码路径

路径是**索引，不是全部**：真正的新功能可能藏在别的目录（例如塞进 `internal/grpc` 的新 RPC）。
检查器只是提醒 reviewer 的第一道减速带；是否属于冻结面仍由 reviewer 按 ADR-011 §2.4 判断。

| id | 冻结面（ADR-011 §2.4 原话） | 本仓代表路径 |
| --- | --- | --- |
| `ai-governance` | 新的 AI 治理功能 | `internal/agent/`、`internal/agentboard/`、`internal/conversation/` |
| `cross-asset` | 新的跨资产通道 | `internal/channel/`、`internal/executor/modules/file/`、`pkg/`、`shell/`、`svc/`、`user/`（均在 `internal/executor/modules/` 下） |
| `platformization` | 集群 / 多租户 / 插件的进一步平台化 | `internal/cluster/`、`internal/dispatch/`、`internal/takeover/`、`internal/tenant/`、`internal/plugin/` |
| `frozen-interactions` | drift / calendar / ChatOps / 移动端的新交互 | `internal/drift/`、`internal/calendar/`、`internal/chatops/`、`internal/push/`、`internal/notify/` |
| `console-redesign` | 大而全的控制台改版 | `web/`、`internal/web/`（含其内嵌 `dist/`） |

**不在冻结面（仍优先投入）**：数据库楔子闭环——
`internal/sqlreview/`、`internal/dbschema/`、`internal/dbchange/`、`internal/executor/modules/mysql/`、
`internal/executor/modules/pg/`、`internal/dsl/`、`internal/plan/`、`internal/approval/`、`internal/audit/`、
`internal/rollback/`、`internal/state/`、`internal/verify/`、`internal/engine/`、`internal/wiring/` 等。
`docs/`、测试与 `CHANGELOG.md` 任意位置的文档/测试改动不受冻结限制。

## 2. 什么算「允许的改动」

对冻结面**路径**的改动不会自动被拒绝，但默认需要显式确认（见 §3）：

- **不需要额外批准**：测验/文档；不改行为的依赖升级；`gofmt`/重命名级别的维护。
- **维护、安全、硬化修复**（ADR-011 §2.4 允许）：例如安全补丁、正确性修复、性能回归修复。
  PR 说明里写清是哪类修复即可，仍要由产品负责人/维护者给标签确认。
- **新功能 / 新交互 / 平台化**：**不允许**顺手带上；需要产品负责人书面例外，并在 PR 中写明
  「它如何服务数据库楔子试点」。PR 里的「顺手加了 X」不会因为 CI 通过而获得批准。

## 3. 机器检查

```bash
# 查看冻结面与路径
python3 scripts/check_scope_freeze.py --list

# 相对某个基线检查（默认 origin/master…HEAD）
python3 scripts/check_scope_freeze.py --base origin/master

# 用一份改动文件列表检查（离线/CI 调试）
python3 scripts/check_scope_freeze.py --files-from changed.txt

# 已获批准：给 PR 打标签 scope-freeze-approved（或直接传 --labels）
python3 scripts/check_scope_freeze.py --base origin/master --labels "scope-freeze-approved"
```

- 若 PR 的改动路径命中任何冻结面且**没有** `scope-freeze-approved` 标签 → 打印每个面的文件数/示例并 **退出 1**。
- `--advisory` 只报告不失败（本地预检用）。CI 的 `delivery` job 在 `pull_request` 上跑**强制**检查，
  标签来自事件载荷；给 PR 加标签后如果没有新的一轮 CI，用现有的 `workflow_dispatch` 兜底触发
  （`gh workflow run ci.yml --ref <branch>`），或推一个空提交（`git commit --allow-empty`）。
- 标签 `scope-freeze-approved` 只表示**产品负责人已确认「允许碰这个冻结面」**（维护/修复/已批准的例外），
  不自动批准新功能；例外的理由仍应写在 PR 描述或 issue 里。

检查器的已知边界：它是**按路径**的黑名单，读不出改动语义；把新功能写进未冻结目录、或通过
`internal/grpc` 新增服务都在它的视野之外。它不是替代 review 的闸门，而是把「默认悄悄扩展」
的成本提高一档。

**测试/夹具豁免（2026-12-27 与 §2「测验/文档不需要额外批准」对齐）**：`console-redesign` 的
`web/` 前缀下有五类路径本身不是控制台产品面，机器检查不再要求标签：
`web/src/test/`（jsdom mount 助手与负对照）、`web/**/*.spec.ts|test.ts`（以及 `.js/.mjs` 变体）、
`web/visual-baseline/`（像素基线 PNG+manifest）、`web/scripts/`（browser-check、mock gateway、
visual-baseline 等测试工具）、`web/.browser-shots/`（运行截图）。这些路径的改动仍走 review，
但不再消耗 `scope-freeze-approved` 标签——标签只留给真正碰 `web/src` 产品代码 / 内嵌
`internal/web/dist` / `package.json` 的改动。判定在 `scripts/check_scope_freeze.py` 的
`AREA_EXEMPT_PATTERNS`。

**已登记的未留痕提交（2026-12-26 复核）**：2026-12-12 之后有若干提交落在本表路径索引或跨面
（如 Resolution 持久 outbox 的 `internal/grpc`/`internal/state` 侧 #578、TLS 热加载），**没有**
对应的 `scope-freeze-approved` 记录。检查器未报红只说明它们不在路径黑名单里，**不等于已批准**；
是否属于 ADR-011 §2.4 允许的维护/安全/硬化或已批准例外，需 reviewer 事后逐条确认并留痕。

## 4. PR 提交者的动作

1. 本地跑一次 `python3 scripts/check_scope_freeze.py --base origin/master`（或看 CI 的 scope freeze 步骤）。
2. 命中了冻结面 → 在 PR 标题/正文说明是维护/安全/硬化修复还是书面批准的新功能例外；
   请产品负责人确认后加 `scope-freeze-approved` 标签（或在 `--labels` 里显式传入）。
3. 没有命中 → 无需任何操作。

模板见 `.github/PULL_REQUEST_TEMPLATE.md` 的「范围冻结」小节。

## 5. 与其它文档的关系

- [`ADR-011`](adr/ADR-011-execution-control-plane-positioning.md)：决策本身（2.4 冻结清单、2.6 止损判据）。
- [`product-roadmap.md`](product-roadmap.md)：路线图顶部的冻结说明。
- [`product-positioning.md`](product-positioning.md)：第一身份与首销楔子。
- 本页不改写 ADR-011；如果二者不一致，以 ADR-011 的决策为准并更新本页。
