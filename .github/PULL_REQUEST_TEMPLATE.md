## 变更说明

<!-- 改了什么、为什么、如何验证。数据库楔子（MySQL/PG）之外的改动请先看下面的范围冻结。 -->

## 范围冻结（ADR-011）

检查器：`python3 scripts/check_scope_freeze.py --base origin/master` · 规则：[docs/scope-freeze.md](../docs/scope-freeze.md)

- [ ] 本 PR 不涉及 ADR-011 §2.4 的冻结面（AI 治理 / 跨资产通道 / 集群·多租户·插件平台化 / drift·calendar·ChatOps·移动端新交互 / 控制台大改版）
- [ ] 涉及冻结面，属于**维护 / 安全 / 硬化修复**，已由产品负责人确认并打上 `scope-freeze-approved` 标签
- [ ] 涉及冻结面且包含**新功能**：PR 描述里已写明产品负责人书面例外及它如何服务数据库楔子试点

> 给 PR 加 `scope-freeze-approved` 标签后若 CI 没有重跑，用 `gh workflow run ci.yml --ref <branch>` 或空提交触发一次。

## 验证

<!-- 跑过的命令与结果；没有跑的项写明「未跑」及原因。 -->
