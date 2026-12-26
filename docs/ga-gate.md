# LEVEE GA 准入门（GA entry gate）

状态：**未通过**（截至 2026-12-25，最新 tag `v1.27.0-rc.5` 是预发布，外部证据未闭合）。

本文件把「可以打 `v1.27.0` GA」从一次人工判断变成一条**可重复执行**的命令，
并把机器能判的与必须由人签的分开：

- **仓库侧前置条件**（机器可判，硬失败）：最新 tag 存在、release notes 存在、
  CHANGELOG 已切版（不再标「未切版」）、Helm `appVersion`/`values.image.tag` 与
  README「当前版本」都指向该 tag、GitHub Release 存在且 **不是 draft、不是
  prerelease**、资产齐套（6 个平台包 + `checksums.txt` + `checksums.txt.sigstore.json`
  + `levee-chart_<version>.tgz` + 每个平台包一份 `*.sbom.json`）。
  资产按**名字**核（不再数个数）：供应链制品每加一类个数就变，名字集合才是判据。
- **外部证据**（机器不判，人签）：A-4 真实环境干净安装、A-5 多节点租约锁 4–6 周
  浸泡、D-2 运营层资产、设计伙伴试点指标（MTTR / 采纳率 / 回滚成功率 / 证据完整性）。
  这些以一份 `--evidence` JSON 声明，每项 `closed` 且带证据指针与日期；**缺声明即
  失败**——机器拒绝替人决定外部事实。

## 运行

```bash
python scripts/check_ga_gate.py --evidence <signed-ga-evidence.json>
```

退出码：`0` = 仓库侧全绿且外部证据全部 closed；`1` = 有 blocker（输出逐条列出）；
`2` = 输入不可读。

`scripts/check_ga_gate.py` 当前对本仓输出（诚实红）：

```
::error::GitHub Release for v1.27.0-rc.5 is a prerelease — GA must flip prerelease=false
::error::GitHub Release for v1.27.0-rc.5 missing asset checksums.txt.sigstore.json
::error::GitHub Release for v1.27.0-rc.5 missing asset levee-chart_1.27.0-rc.5.tgz
::error::GitHub Release for v1.27.0-rc.5 carries 0 SBOM file(s), expected at least 6 (*.sbom.json)
::error::external evidence declaration missing (pass --evidence; a GA call is a human decision,
         the machine refuses to decide external facts)
GA GATE FAILED: 5 blocker(s) — v1.27.0-rc.5 is not GA-ready
```

rc.5 是加供应链制品（SBOM / Sigstore 签名 / chart 包）之前的发布，所以资产名字面
确实缺三样——这不是误报；下一个 tag 起 `release.yml` 会自动补齐。验签与验 SBOM：

```bash
cosign verify-blob --bundle checksums.txt.sigstore.json \
  --certificate-identity-regexp 'https://github.com/Levango7/Levee/' \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com \
  checksums.txt
```

## 证据声明形态

```json
{
  "schema": "levee-ga-evidence/v1",
  "ga_decision_owner": "<人名>",
  "items": [
    {"id": "A-4",  "status": "closed", "evidence": "docs/platform-support-matrix.md §1", "closed_at": "2026-12-26"},
    {"id": "A-5",  "status": "closed", "evidence": "docs/soak-report.md",              "closed_at": "2026-12-26"},
    {"id": "D-2",  "status": "closed", "evidence": "deploy/lab/DEMOS.md",              "closed_at": "2026-12-26"},
    {"id": "PILOT","status": "closed", "evidence": "docs/pilot/scorecards/",           "closed_at": "2026-12-26"}
  ]
}
```

必需项：`A-4`、`A-5`、`D-2`、`PILOT`。任一项 `status != closed`、缺证据指针或缺日期
都失败。声明由 GA 决策负责人签署后随发布记录一起留存。

## 边界（不宣称）

- 本门禁**不是** GA 决定本身：`0` 只表示「仓库侧 + 已签署的外部证据」齐备，最终
  拍板仍是负责人的人为决定。
- 它不验证外部证据内容的真实性（那是证据指针指向的文件/记录的事），只验证声明
  存在、闭合且署名。
- 它不替代 `scripts/check_release_versions.py`（交付物版本同源）与 release-gate
  的 CI 门；GA 切版前两者必须各自为绿。
- 当前 `v1.27.0-rc.4` 因 MySQL pilot 抓到的回滚误判**不是**可交付候选（见
  `docs/release-notes/v1.27.0-rc.4.md`）；rc.5 起该回归已修复并复验。
