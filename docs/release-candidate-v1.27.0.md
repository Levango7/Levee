# LEVEE v1.27.0-rc 发布候选就绪清单

**状态：当前发布候选为 v1.27.0-rc.6（2026-12-27 发布，预发布，非 GA），取代 v1.27.0-rc.5（2026-12-25）与其前 v1.27.0-rc.4（2026-12-23）、v1.27.0-rc.3（2026-12-21）及有已知 keyed 审计升级缺陷的 v1.27.0-rc.2（2026-12-20）；v1.27.0-rc.1（2026-12-05）为历史候选。** 下列 §1/§2 的基线、提交数与开放 PR 数是**写 rc.1 清单时（打 tag 前）的快照**，不是当前 master 的读数；发布后回读见 §1a/§1b/§1c/§1d/§1e。
本文件把“代码门禁已绿”和“可以对外交付”分开记账；它不替代 release notes，也不把未验证的外部环境写成已完成。

- 候选代码基线（打 tag 前）：`origin/master` = `899fe2a8`（`fix(plugin): inherit host env in restart test`）
- 上一发布：`v1.26.1`（2026-11-17）
- `v1.26.1..899fe2a8`：**117 个提交**
- 写清单时开放 PR：8 个（快照，不在此维护当前值；其中包含功能、修复与 Dependabot，不全是本候选的阻塞项）

### §1a 2026-12-05 发布后回读

远端 tag `v1.27.0-rc.1` 已存在：tag 对象 `2aacec52c` → 提交 `cbb3c812`（单父）；`release.yml` run `47402415922` 三段 success；GitHub Release `isDraft=false`、`isPrerelease=true`、资产 **7** 个；GHCR `manifests/v1.27.0-rc.1` 返回 **200**（`linux/amd64` + `linux/arm64`）。逐条证据见 `docs/release-notes/v1.27.0-rc.1.md`。

### §1b 2026-12-21 追加：v1.27.0-rc.2 与 v1.27.0-rc.3 回读

- `v1.27.0-rc.2`（2026-12-20 05:16:06 +08:00）：tag 对象 `1280c3822a05` → 提交 `4d5b8d90`；`release.yml` run `50534205230` 三段 success；资产 7 个；GHCR `manifests/v1.27.0-rc.2` 200（amd64+arm64）。**已知缺陷**：带 `LEVEE_AUDIT_HMAC_KEY` 的 v1.26.1 旧库升级后，新审计写入无法封链（pre-epoch keyed 裸 HMAC 历史行被新前缀公式误判为篡改）；已由 rc.3 修复（PR #632）。rc.2 未升 Helm 默认值。
- `v1.27.0-rc.3`（2026-12-21 03:58:40 +08:00）：tag 对象 `12471dc56db1` → 提交 `cae9a3cb`（单父，代码基线 `fac1daa8`）；`release.yml` run `50667541993` 三段 success；tag CI run `50667542023` success；资产 7 个；GHCR `manifests/v1.27.0-rc.3` **200**（`linux/amd64` + `linux/arm64`，对照组 `v1.27.99` 404）；Helm `appVersion`/`values.image.tag` 已升到 `1.27.0-rc.3`/`v1.27.0-rc.3`。
- rc.3 真实升级演练（发布 tarball，keyed mode）：SQLite v1.26.1 schema v10→v17，旧 4 条裸 HMAC 行逐字未变，新审计带 epoch 且 0 未封；PostgreSQL v10→v16 同样旧行保留、0 未封；逐条证据见 `docs/release-notes/v1.27.0-rc.3.md` 与 `docs/xinchuang-vm-drill.md` §17。
- rc.3 交付面验收（2026-12-21）：官方 `offline-baremetal-drill` run `50693405660` **success**（`v1.26.1` → `v1.27.0-rc.3`，`acceptance=PASS`：旧版/升级后 doctor=ok、healthz/UI=ok、配置与 `levee.env` hash 不变、sentinel 保留）；`deploy/pilot-mysql` 用 rc.3 发布 tarball 跑通 `run-a010505a82accf8b`（apply 后 `rollout_batch_columns=1 rows=2`、rollback 后 `0/2`、`rolled_back`、audit `Valid: true`、`PILOT_MYSQL_DEMO_PASS`；本机 3306 被其他容器占用，演练用临时 compose override 映到 13306，fixture 未改）。

### §1c 2026-12-24 追加：v1.27.0-rc.4 回读

- `v1.27.0-rc.4`（2026-12-24 01:20:20 +08:00 发布）：tag 对象 `8be58a131f…` → 提交 `3dd8b30e`（单父，代码基线 `7321277c` + README 指针提交）；tag push CI run `51366192096` 第 3 次 attempt **success**（`test (macos-latest)` 前两次被 GitHub hosted runner 容量取消，非代码失败）；`release.yml` run `51366192139` 三段 **success**；GitHub Release `isDraft=false`、`isPrerelease=true`、资产 **7** 个；GHCR `manifests/v1.27.0-rc.4` `docker manifest inspect` 可见 `linux/amd64` + `linux/arm64`（对照 tag `v1.27.0-rc.99` `manifest unknown`）；Helm `appVersion`/`values.image.tag` 已升到 `1.27.0-rc.4`/`v1.27.0-rc.4`。
- rc.4 真实升级演练（发布 tarball，keyed mode）：SQLite v1.26.1 schema v10→v17、PostgreSQL v10→v16，两库旧 3 条裸 HMAC 行逐字未变、新 3 条带 epoch 且 0 未封，新 run（SQLite `run-38c99076d239d0bc` / PG `run-fca4463b788cede0`）均 `rolled_back`、audit `Valid: true`；逐条见 `docs/release-notes/v1.27.0-rc.4.md` 与 `docs/xinchuang-vm-drill.md` §19。
- rc.4 交付面验收（2026-12-24）：官方 `offline-baremetal-drill` run `51606890919` **success / `acceptance=PASS`**（`v1.26.1` → `v1.27.0-rc.4`）。**rc.4 的 MySQL pilot demo 真实失败**：`run-1cda1f96af5e9c06` apply 成功但手动回滚 `rollback_incomplete`——D-7 自动注入的只读 preflight 步骤被 D-2 v2 证据计数误判为补偿缺口；修复随 `v1.27.0-rc.5` 发布并重跑 pilot 验证（见 `docs/xinchuang-vm-drill.md` §19）。**rc.4 因此不满足「回滚干净」的交付面判据，不是可交付候选。**

### §1d 2026-12-25 追加：v1.27.0-rc.5 回读

- `v1.27.0-rc.5`（2026-12-25 22:09:32 +08:00 发布）：tag 对象 `597d485c6a47…` → 提交 `f2447c6b`（单父，代码基线 `68cabbb4` + README 指针提交；release notes prep 为 PR #664）；tag push CI run `51789610224` 第 3 次 attempt **success**（`test (macos-latest)` 前两次被 GitHub hosted runner 容量取消，非代码失败）；`release.yml` run `51789610139` 三段 **success**（首轮 ci-gate 在 CI 首 attempt 判红后失败，CI 重跑成功后重放整条 run）；GitHub Release `isDraft=false`、`isPrerelease=true`、资产 **7** 个；GHCR `manifests/v1.27.0-rc.5` `docker manifest inspect` 可见 `linux/amd64` + `linux/arm64`（对照 tag `v1.27.0-rc.99` `manifest unknown`）；Helm `appVersion`/`values.image.tag` 已升到 `1.27.0-rc.5`/`v1.27.0-rc.5`。
- rc.5 真实升级演练（发布 tarball，keyed mode）：SQLite v1.26.1 schema v10→v17、PostgreSQL v10→v16，两库旧 3 条裸 HMAC 行逐字未变、新 3 条带 epoch 且 0 未封，新 run（SQLite `run-3d8d775d80a34642` / PG `run-0465e75d432f3bca`）均 `completed → rolled_back`、audit `Valid: true`；逐条见 `docs/release-notes/v1.27.0-rc.5.md` 与 `docs/xinchuang-vm-drill.md` §20。
- rc.5 交付面验收（2026-12-25）：官方 `offline-baremetal-drill` run `51798783391` **success / `acceptance=PASS`**（`v1.26.1` → `v1.27.0-rc.5`）；`deploy/pilot-mysql` 用 rc.5 发布 tarball 跑通 `run-56cfc71e2f1bd5b0`（apply 后 `rollout_batch_columns=1 rows=2`、rollback 后 `0/2`、`rolled_back`、audit `Valid: true`、`PILOT_MYSQL_DEMO_PASS`）——即 rc.4 抓到的回滚误判回归已修复并经发布二进制复验。

### §1e 2026-12-27 追加：v1.27.0-rc.6 回读

- `v1.27.0-rc.6`（2026-12-27 02:58:24 UTC 发布，GitHub Release 创建于 02:15:11Z）：tag 对象 `8ed57bd625b8…` → 提交 `234924cb`（单父，父 `3a57ea10` 为 prep 合并提交；代码基线 `74055836`，`v1.27.0-rc.5..74055836` 共 34 提交 + prep #686：CHANGELOG 折入 + release notes + schema v18/v17 迁移修复）；tag push CI run `52043106719` 一次 **success**；master push CI run `52043106771` attempt 1 因 `browser-check (chrome on windows-latest)` 的 Vite HMR WebSocket `ERR_NO_BUFFER_SPACE` 偶发失败、attempt 2 **success**；`release.yml` run `52043106700` attempt 3 四段 **success**（ci-gate / goreleaser / chart / container image；attempt 1 在 tag CI 完成前失败，attempt 2 拾到 master push CI 的失败 attempt）；goreleaser 首跑成功并经 environment `release` 审批门（deployment `8873642040`，2026-12-27T02:52:39Z 批准）；GitHub Release `isDraft=false`、`isPrerelease=true`、资产 **15**（6 平台包 + `checksums.txt` + `checksums.txt.sigstore.json` + `levee-chart_1.27.0-rc.6.tgz` + 6 份 `*.sbom.json`）；`cosign verify-blob --bundle checksums.txt.sigstore.json`（identity-regexp `https://github.com/Levango7/Levee/`、issuer `https://token.actions.githubusercontent.com`）实测 **Verified OK**；SBOM 抽检 `levee_1.27.0-rc.6_linux_amd64.tar.gz.sbom.json` 为 SPDX-2.3（94 包）；linux_amd64 tarball 对 `checksums.txt` 校验 **OK**，其内二进制 `levee version` = `1.27.0-rc.6` / commit `234924cb8462` / go1.26.12；GHCR `manifests/v1.27.0-rc.6` 返回 **200**（`linux/amd64` `sha256:9f152185…`、`linux/arm64` `sha256:ae8207b4…`，另 2 条 unknown/unknown attestation）。
- **chart 制品说明**：`release.yml` 的 chart job 在 tag 提交上打包，当时 `Chart.yaml`/`values.image.tag` 仍指 rc.5（升档在 tag 之后）；收尾提交升档后从 master 重建 `levee-chart_1.27.0-rc.6.tgz` 并 `gh release upload --clobber` 覆盖（内容 `appVersion: 1.27.0-rc.6` / `image.tag: v1.27.0-rc.6`）。
- rc.6 GA 门实跑（收尾升档后）：`python scripts/check_ga_gate.py` 仅剩 **2** 个 blocker——`v1.27.0-rc.6` 仍是 prerelease、外部证据声明缺失；15 项资产按名核全过（6 平台包 + checksums + sigstore bundle + chart + 6 SBOM）。
- rc.6 未重跑升级演练/离线 drill/MySQL pilot（schema 仅加触发器迁移步骤，由 `internal/state` 单测覆盖；v17/v16 已在 rc.5 实测）；72h soak 仍在跑（12-27 00:07 CST 起，预计 12-30 00:07 CST 完成并归档），不作为 A-5 证据。
- Helm `appVersion`/`values.image.tag` 已升到 `1.27.0-rc.6`/`v1.27.0-rc.6`；`docs/ga-evidence-pubkey.ed25519`（GA 证据 Ed25519 公钥）随收尾提交入库。**后续轮换（2026-12-27）**：该公钥对应的私钥以无口令明文落在 agent 可读的本机用户目录（尚未签过任何证据），已删除本机私钥、从仓库撤回该公钥，并把 `keygen` 改为强制 `GA_EVIDENCE_KEY_PASSWORD`、`sign` 拒绝未加密私钥（见 CHANGELOG「门禁加固（GA 证据签名密钥轮换…）」）；待负责人用带口令 keygen 重新生成并提交新公钥。

## 1. 已经具备的代码门禁证据

| 门禁 | 结果 | 证据 |
| --- | --- | --- |
| 主线聚合计 `check (all jobs passed)` | **success** | main push run `47311027705`（`899fe2a8`） |
| 测试矩阵 | ubuntu / macos / windows 三腿 success | 同上 |
| 构建矩阵 | linux/macos/windows × amd64/arm64 六腿 success | 同上 |
| 集成与真实 PostgreSQL | success | 同上 |
| 四腿 browser-check | chrome/firefox × ubuntu/windows success | 同上 |
| gosec / govulncheck / trivy / CodeQL | success | 同上；CodeQL 为同 head 的另一条 workflow |
| lint / vet / proto / docs / delivery | success | 同上 |
| 发布版本一致性 | **PASS** | `python scripts/check_release_versions.py`（chart=1.27.0-rc.1、tag=v1.27.0-rc.1、notes_checked=19） |
| 本地构建 | `go build ./...` RC=0 | 本机 Go `1.26.11` |
| Repro Probe（5 轮 browser + calendar） | **success**，browser `failed_runs=none` | run `47051109636`，基线 `59015d76`；其后为 AI 提案接收、文档与依赖提交，`scripts/browser-check-probe.sh` / `browser-check.mjs` / `mock-gateway.mjs` 未被改动 |
| 收口批 PR 门禁 | 三批各自 required checks 全绿后 rebase 合并 | PR #480 / #481 / #482（main 合并提交 `6db29a5c`） |
| Windows 测试载体假失败 | 修复后 Windows 腿 success、聚合 success | PR #493；`TestSandboxRestartReplacesJobObject` 改用 `AppendHostEnv` + 20s |
| Kylin V10 WSL2 复跑 | **success**（WSL2 用户态，非裸机） | 二进制 sha256 `a21bacb796b31a7c6f50f8d7167019fdb27361e13c116aae168707586c6aaec3`；`run-996874e2f558e0ea` `approved→completed→rolled_back`；`audit valid=true entriesVerified=3` |
| 发布资产验收（v1.27.0-rc.1） | **success**（WSL2 用户态，非裸机） | `checksums.txt` 校验 OK；发布 tarball 在 Kylin WSL2 跑通 `run-64495cacf972aed6`（`v1→v2→v1`、`audit valid`）；发布二进制 sha256 `5f221399b41bed2388ed5c6a0bf40721b65e8bfb1e986465d1c699df5df742a6` |
| 升级验证 v1.26.1→rc.1（SQLite） | **success**（WSL2 用户态，非裸机） | v1.26.1 库 v10→v13，旧 runs/audit 计数不变且 `audit valid`；RC 同库继续跑通 `run-fca060e0fd2b30dd`（`v1→v2→v1`，entriesVerified=6）；**仅 SQLite；PG 见下一行** |
| 跳版升级 v1.23.0/v1.25.0→rc.1（SQLite） | **success**（WSL2 用户态，非裸机） | v1.23 库 **v9**→v13、v1.25 库 v10→v13，旧数据/审计不变；两库 RC 分别续写 `run-d3d3d1268f6937a0` / `run-e2ee9baf979a35cd`，entriesVerified=6 valid；**仅 SQLite** |
| PG 升级 v1.26.1→rc.1 | **success**（postgres:16.16 单容器，非 HA） | PG v10→v13（14→17 表，含 `calendar_windows`/`change_idempotency`/`ai_proposal_acceptances`）；旧 runs/audit 不变、审计 `valid`；RC 续写 `run-c4d9c9b8d8880ed3`，entriesVerified=6 |
| 备份/恢复演练（SQLite） | **数据库链路 success；文件型状态边界已显式化** | v1.26.1 v10 库（`run-7f6be7b538ad111b`）备份 `6c405f64…` → rc.1 恢复为 v13（16 表），runs/audit 计数不变且 `audit valid`；rc.1 再备份 `e0ba5e6a…` → 恢复到新目录二次通过。**恢复不含模板库**：新目录 `template list` 为空、`new baremetal-drill` 报 template not found；本批把该边界写进 `levee backup` 结果与文档，并新增前向 schema 守卫（此后二进制不再静默接受更新库；已发布的旧二进制无法回溯修补） |
| 前向 schema 守卫（SQLite，本分支构建，未随 rc.1 发布） | **success**（真实二进制） | 把库 `schema_version` 置为 15 后，`levee list` 退出 1、`doctor` 的 database 项 FAIL，错误为 `sqlite v15 > supported v14`；`restore` 回 v14 备份后 `list` 退出 0、版本回到 14。另用 v15 备份执行 `restore`：退出 1、目标库 sha256 前后不变、随后 `list` 正常。PostgreSQL 侧由 `TestPGMigrate_RefusesSchemaNewerThanBinary` 与 `TestNewPGStore_RefusesSchemaNewerThanBinary` 覆盖（`LEVEE_PG_TEST_DSN` 存在时执行） |

注：Repro Probe 的基线早于上述收口批，但三批与 #493 均未改动 `scripts/browser-check-probe.sh` / `browser-check.mjs` / `mock-gateway.mjs`；Kylin 复跑是 WSL2 用户态证据，不是 A-4 裸机安装。备份/恢复演练只证明数据库链路：`templates/`、`audit-archive/` 与 `<dataDir>` 文件型状态不在 `levee backup` 内，必须单独留存（见 cli-reference §28.1）。

## 2. 本候选可宣称的范围

只按 `CHANGELOG.md` 的 `[Unreleased]` 与已合并 PR 宣称；release notes 在打 tag 后按实际 tag 对象、提交、Release run、镜像 manifest 补齐，**不提前写死 SHA**。

- AI 变更治理：`ai-change/v1` ChangeProposal 契约与接收链、Resolution 回传、跨产品边界。
- 数据库变更恢复：MySQL schema restore、PostgreSQL schema/full-row 恢复切片及其诚实边界（分区、混合 DDL+DML、生产 HA 不宣称）。
- MySQL GTID 副本改指向安全链。
- Repro Probe 自身状态泄漏修复（每轮隔离 mock gateway，分类收窄）。
- 安全与并发收口（#480/#481/#482）：Windows 插件沙箱 Job Object 硬限额（内存/进程数/CPU 速率、kill-on-close）；gRPC 原生端口与 REST 网关共享同一令牌桶（认证失败不消耗令牌，健康检查仍受限流保护）；租户列表查询 SQL 下推（capability + 内存回退）。
- 文档/版本门禁、依赖升级与前端/契约同步。

具体逐条以 `CHANGELOG.md` 和后续 release notes 为准；本文件不复制一份会漂移的条目表。

## 3. 仍未闭合的交付阻塞

以下不是“代码写不出来”，而是“还没有外部证据”。在它们完成前，只能做**受控试点/POC**，不能宣称通用商业交付。

| 项 | 缺什么 | 对候选的影响 |
| --- | --- | --- |
| A-1 ChatOps 真机 | Slack/钉钉/飞书 secret | 不影响核心变更链；影响审批通知的现场验收 |
| A-2 SSO/OIDC 真机 | 真实 IdP / GitHub OAuth App | 影响企业身份接入的现场验收 |
| A-3 移动端推送 | APNs/FCM 凭据 + 原生 App 取 token | 代码已就绪；无真机证据 |
| A-4 四环境安装演练 | 云账号或信创硬件 | **发布前至少补一个真实环境**；现有信创证据是 VM/WSL，不是裸机 |
| A-5 租约锁生产浸泡 | 真实多节点部署 4–6 周 | C-1（Raft/租约方案）的输入；不能由单机替代 |
| A-6 第三方渗透/安全测评 | 有资质机构采购与授权（现仅研发侧自测，不可用于投标） | 不影响 CI 门禁；影响受监管客户的采购与投标表述 |
| A-7 生产 HA 验收窗口 | 真实生产 HA PostgreSQL + 凭据 + 变更窗口 | 在此前不承诺生产 HA 能力（实验室级官方 runbook 已备） |
| A-8 国产库 preflight 取证镜像 | 金仓/DM8/openGauss 镜像 tar 或 registry | 国产库预检取证缺证据（代码路径已备） |
| A-9 设计伙伴试点（0 家） | 2–3 家真实非生产环境 + 审批/审计角色 | `docs/ga-gate.md` 的 `PILOT` 必需项；GA 前必须闭合 |
| A-10 信创密评/资质 | HSM/TLCP/SM2 等测评与采购 | 信创/等保类采购表述受限于缺项清单 |
| D-2 运营层资产 | 真人录制/设计 | 签单最大缺口；脚本已交付，录像/品牌资产仍缺 |

> **单一活账本**：上表与 `docs/blocked-items.md` 的 A 节（A-1…A-10）保持同源；新增/关闭阻塞项改 `blocked-items.md` 并同步此表；`docs/ga-gate.md` 的必需项为 `A-4`/`A-5`/`D-2`/`PILOT`。

## 4. 打 tag 前必须完成的动作（历史清单）

**2026-12-05 回读**：1/2/6 已完成；3 的 tag/SHA/资产/镜像回读见 §1a 与 release notes；4 已落（`Chart.yaml` 的 `appVersion` 与 `values.yaml` 的 `image.tag` 均为 `v1.27.0-rc.1`）；5 仍只有 Kylin WSL2 用户态与发布 tarball 证据，A-4 的云/信创裸机干净安装未做。

1. 冻结 master，确认目标提交单父、`check (all jobs passed)` success。
2. 打 `v1.27.0-rc.1`（或 owner 裁定的版本），由 `release.yml` 跑 CI gate → goreleaser → image。
3. Release 发布后回读并写进 release notes：
   - tag 对象 SHA 与 peel 到的提交 SHA；
   - Release run ID、资产数（应为 7）；
   - GHCR `manifests/v1.27.0-rc.1` 的 HTTP 状态与平台列表；
   - 不存在的相邻 tag（如 `v1.27.99`）应为 404，证明探针有分辨力。
4. **tag 之后**再升 Helm `appVersion` / `values.image.tag`，否则 `check_release_versions.py` 规则②会失败。
5. 跑一次干净安装（至少一个云/信创环境）与一条审批→执行→回滚→审计链；记录 doctor/healthz/审计 `valid=true`。
6. 更新 `CHANGELOG.md`：把 `[Unreleased]` 折成 `[v1.27.0-rc.1]` 或在发布说明中明确标注“预发布”，保留空 `[Unreleased]`。

## 5. 当前不建议做的事

- 不把 `v1.26.1` 的 Helm 默认值提前升到未存在的 tag。
- 不在没有 A-4/A-5 证据时把候选写成“生产就绪”。
- 不把 `v1.27.0-rc` 的宣传材料写成 GA；试点验收指标（MTTR、采纳率、回滚成功率、证据完整性）通过后再评估 GA。
- 不为候选新增功能；当前边际收益低于补 A-4/A-5/D-2。

## 6. 结论

**可以做的下一步：**用当前 master 做受控试点/POC，并在一个可用环境完成 A-4 的最小安装演练；代码侧不需要为了“能发版”再扩大功能面。

**还不能做的：**直接宣布 v1.27.0 GA、把 Helm 默认值指向未存在的 tag、或用 CI 绿替代真实环境验收。

## 7. GA 就绪裁决（2026-12-24，opencode 线；被 §7b 取代）

对 `v1.27.0-rc.4`（tag `8be58a13` → master tip `3dd8b30e`）做发布就绪验证，结论是**代码与门禁侧已具备 GA 条件**；GA 的发布动作（打 GA tag、翻转 prerelease、写 GA release notes / CHANGELOG）归发布线（zcode），本线不越线代做。

| 项 | 结果 | 证据 |
| --- | --- | --- |
| master tip = rc.4 tag | 一致 | `3dd8b30e` = tag `8be58a13` peel；`release.yml` CI success（`51366191215`，23m20s）、CodeQL success |
| 本地全套文档门禁 | 全绿 | anchors 34/43、links OK、declarations 35 literal+12 count、roadmap OK、changelog OK、release-versions PASS（chart=1.27.0-rc.3、tags=22、notes_checked=22）、delivery web OK、compat matrix OK |
| 构建/测试 | CI 绿 | 测试/构建/lint/vet/proto/integration/browser/gosec/govulncheck/trivy 全 success（rc.4 push run） |
| GitHub Release rc.4 | 已发布为预发布 | `draft=false`、`prerelease=true`、资产 7、published `2026-12-23T17:20:20Z` |
| 开放 PR | 0 | 无在飞评审阻塞 |
| Repro Probe | 连续 7 天绿 | 12-15～12-21 每日一轮 success；A/C 崩溃无复发 |

**原裁决（针对 rc.4，已撤回）：可以打 `v1.27.0` GA tag。** 前置动作（发布线）：① 把 `docs/release-notes/v1.27.0.md` GA 说明补齐后打 `v1.27.0`；② GitHub Release 置 `prerelease=false`；③ `CHANGELOG.md` 的 `[Unreleased]` 折成 `[v1.27.0]`（这三步归 zcode，本线不动）。**撤回理由见 §7b：rc.4 不是可交付候选。**

**仍不变的外部边界（按 §5）：** GA 是代码/门禁就绪，**不是**生产环境就绪。A-4/A-5 的信创/云裸机干净安装、D-2 等外部证据未补齐前，不对外宣称“通用商业交付”；试点验收指标通过后再评估。

### §7b 2026-12-26 复签：以 v1.27.0-rc.5 为准

- **§7 的 rc.4 裁决已撤回**：rc.4 发布后的 MySQL pilot demo 抓到回滚误判（`rollback_incomplete`，见 §1c 与 `docs/release-notes/v1.27.0-rc.4.md`），**rc.4 不是可交付候选**；基于它作出的「可以打 GA tag」不成立。rc.5 已修复并经发布二进制复验（§1d）。
- **rc.5 代码/门禁侧结论与 §7 相同**：tag push CI `51789610224` success、`release.yml` run `51789610139` 三段 success、post-merge master CI `51811691981`（`84da9c7d`，26/26）success、SQLite/PG 升级演练与 offline drill `51798783391` + MySQL pilot `run-56cfc71e2f1bd5b0` 均通过——**代码与门禁侧具备 GA 条件**；GA 发布动作归发布线。
- **GA 入口已是可执行命令**：`scripts/check_ga_gate.py` + `docs/ga-gate.md`（PR #667 合入）。它把「仓库侧前置（最新 tag、release notes、CHANGELOG 切版、Helm/README 指向、Release 非 prerelease、7 资产）」与「人签外部证据（A-4/A-5/D-2/PILOT 全部 closed 且带指针与日期）」分开判；当前对本仓**诚实红**（prerelease + 缺外部证据声明）。
- **外部证据未闭合前不宣称 GA/通用商业交付**：A-4 云/信创裸机干净安装、A-5 多节点 4–6 周浸泡、D-2 运营层资产、设计伙伴试点指标（当前 0 家）——按 `docs/ga-gate.md` 的必需项逐条闭合后，GA 决策才由负责人签署。GA 是代码/门禁就绪，不是生产环境就绪。

### §1f 2026-12-30 追加：v1.27.0 GA 发布回读

- **v1.27.0（GA）已发布**：tag `v1.27.0`（tag 对象 `05cecf9b1e…` → 提交 `d1fdf481`，单父）；`release.yml` run `52618786552` 四段 success（environment `release` 审批 deployment `8943777265`）；GitHub Release `isDraft=false`、`isPrerelease=false`、资产 **15**、published 2026-12-29T22:29:42Z；GHCR `manifests/v1.27.0` **200**（linux/amd64 + linux/arm64）；`cosign verify-blob` **Verified OK**；chart 包内 `appVersion: 1.27.0` / `image.tag: v1.27.0`（`package_release_chart.py` 在 tag 时刻改写，首次实跑生效）。
- **外部证据口径 = 工程级 / 实验室级**（[`docs/ga-evidence-2026-12.md`](ga-evidence-2026-12.md)）：负责人选定并签名的清单见 `docs/ga-evidence.json` + `.sig`（A-4 虚机五环境、A-5 72h 单节点 soak + 多节点 Docker HA 实验室、D-2 脚本 + 容器靶场、PILOT 试点包 + 指标口径）；**严格档缺口列为 GA 后补课**。
- **`check_ga_gate.py --evidence docs/ga-evidence.json` 全绿**：`GA GATE PASSED: repo-side preconditions green for v1.27.0; external evidence A-4, A-5, D-2, PILOT closed and signed by Levango7`。
- §7b 的「外部证据未闭合前不宣称 GA」按**工程级口径**解除：GA 的依据是已落库、可复检的工程级证据，**生产级外部验收（裸机、4–6 周多节点、设计伙伴试点、运营资产视频）仍是 GA 后补课项**，对外不写「生产验证完成」。
