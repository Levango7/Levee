# LEVEE GA 准入门（GA entry gate）

状态：**未通过**（截至 2026-12-27，最新 tag `v1.27.0-rc.6` 是预发布，外部证据未闭合——实跑仅剩 2 个 blocker）。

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
  这些以一份 `--evidence` JSON 声明，每项 `closed`、证据指针必须**指向真实存在的仓库
  路径（或 URL）**、`closed_at` 为 ISO 日期，并且必须带一份**离线 Ed25519 私钥签名**
  （默认 `<evidence>.sig`，对文件原始字节签名，用仓库里提交的公钥
  `docs/ga-evidence-pubkey.ed25519` 验证；该公钥 2026-12-27 已随密钥轮换撤回，
  2026-12-28 负责人已用带口令 keygen 重新生成并提交新公钥）；**缺声明/缺签名/验签失败/指针不存在都失败**
  ——机器拒绝替人决定外部事实，也拒绝接受共享 GitHub token 下的自证 JSON。

## 运行

```bash
python scripts/ga_evidence_signing.py verify --pubkey docs/ga-evidence-pubkey.ed25519 \
    --evidence <ga-evidence.json> --sig <ga-evidence.json.sig>   # 可先单独验签
python scripts/check_ga_gate.py --evidence <ga-evidence.json>    # 默认读 <evidence>.sig
# 可选：--evidence-sig PATH / --pubkey PATH 覆盖默认位置
```

退出码：`0` = 仓库侧全绿且外部证据全部 closed；`1` = 有 blocker（输出逐条列出）；
`2` = 输入不可读。

`scripts/check_ga_gate.py` 当前对本仓输出（诚实红）：

```
::error::GitHub Release for v1.27.0-rc.6 is a prerelease — GA must flip prerelease=false
::error::external evidence declaration missing (pass --evidence; a GA call is a human decision,
         the machine refuses to decide external facts)
GA GATE FAILED: 2 blocker(s) — v1.27.0-rc.6 is not GA-ready
```

rc.5 是加供应链制品（SBOM / Sigstore 签名 / chart 包）之前的发布，当时资产项会缺三样；
rc.6 起 `release.yml` 已自动补齐 15 件资产（6 平台包 + `checksums.txt` +
`checksums.txt.sigstore.json` + `levee-chart_1.27.0-rc.6.tgz` + 6 份 `*.sbom.json`），
资产按名核全部通过，只剩「仍是 prerelease」与「外部证据未声明」这 2 个诚实的 blocker。
验签与验 SBOM：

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
    {"id": "A-4",  "status": "closed", "evidence": "docs/platform-support-matrix.md §1",     "closed_at": "2026-12-26"},
    {"id": "A-5",  "status": "closed", "evidence": "docs/ha-capability-matrix.md §4",        "closed_at": "2026-12-26"},
    {"id": "D-2",  "status": "closed", "evidence": "deploy/lab/DEMOS.md",                    "closed_at": "2026-12-26"},
    {"id": "PILOT","status": "closed", "evidence": "docs/pilot/db-change-package-2026-12.md","closed_at": "2026-12-26"}
  ]
}
```

必需项：`A-4`、`A-5`、`D-2`、`PILOT`。任一项 `status != closed`、缺证据指针、指针指
向不存在的仓库路径（`docs/soak-report.md` 这类「未来文件」会被拒）、`closed_at` 不是
`YYYY-MM-DD` 都失败。证据指针可以是 `docs/...` 相对路径（可带 `§` 节号、可带 glob）或
`https://` URL。

### 签名（脱离共享 token 的人签）

「谁签的」不能只写一个字符串：所有 agent 共用同一个 GitHub token，任何能改 JSON 的
进程都能自己把四项写成 `closed`。所以门禁要求一份**对 evidence 文件原始字节的
Ed25519 离线签名**，公钥提交在 `docs/ga-evidence-pubkey.ed25519`（base64 的 32 字节
原始公钥），私钥只由 GA 决策负责人离线保管、**永不进仓库**：

> **2026-12-27 密钥轮换**：rc.6 收尾曾入库一枚公钥（`eX+DjZDo…`），但其对应私钥是以
> **无口令明文**形式写在 `C:\Users\winge\.levee-ga\`——本机 agent 可读、可自签。因尚未
> 用它签过任何 GA 证据，已删除本机私钥并**撤回该公钥**（仓库现无
> `docs/ga-evidence-pubkey.ed25519`）。`keygen` 现在**强制要求 `GA_EVIDENCE_KEY_PASSWORD`**
> （无口令直接 exit 2，不再写明文私钥），`sign` 也**拒绝未加密的 `BEGIN PRIVATE KEY`**。
> 负责人须在自己终端用带口令的 keygen 重新生成并把新公钥提交为
> `docs/ga-evidence-pubkey.ed25519`；在此之前带 `--evidence` 运行会报
> `GA evidence public key missing`（fail-closed）。
>
> **2026-12-28 完成**：负责人已在自己终端用带口令 keygen 重新生成密钥对
> （私钥留在本机 `~/.levee-ga/`，加密形态），新公钥已随本提交入库，
> `GA evidence public key missing` 不再出现。

```bash
# 1) 负责人一次性在自己的终端生成「带口令加密」的密钥对（拒绝覆盖已有密钥；
#    无 GA_EVIDENCE_KEY_PASSWORD 会 exit 2，不写明文私钥）
GA_EVIDENCE_KEY_PASSWORD='<口令>' python scripts/ga_evidence_signing.py keygen --out ~/.levee-ga
cp ~/.levee-ga/ga-evidence-pubkey.ed25519 docs/ga-evidence-pubkey.ed25519   # 只提交公钥

# 2) 关闭证据时：编辑 JSON，然后对它的精确字节签名（每次手输口令，别常驻 shell profile）
GA_EVIDENCE_KEY_PASSWORD='<口令>' python scripts/ga_evidence_signing.py sign \
    --key ~/.levee-ga/ga-evidence-ed25519.key --evidence ga-evidence.json
# 产出 ga-evidence.json.sig（base64 一行）

# 3) 门禁或独立 verify 子命令用公钥验签
```

任何一处被改动（JSON 重新序列化、改一个字、换一把密钥）都会使验签失败。门禁在公钥
缺失、签名缺失、公钥/签名格式错误、验签不过时全部 fail-closed 并列出原因。口令加密
保护的是「落在磁盘上的私钥」：同账户进程在 `sign` 运行期间仍可能读到解密的进程内存，
所以更稳的做法是在与 agent 隔离的会话/机器上签名，或把签名做成一次独立的人工步骤。

## 边界（不宣称）

- 本门禁**不是** GA 决定本身：`0` 只表示「仓库侧 + 已签署的外部证据」齐备，最终
  拍板仍是负责人的人为决定。
- 它不验证外部证据内容的真实性（那是证据指针指向的文件/记录的事），只验证声明
  存在、闭合、指针指向仓库内真实路径（或 URL）且签名可由已提交公钥验证。
- 公钥是信任锚：能改仓库的人也能换公钥；但换公钥是一次可审计的提交，正常的维护
  PR 不会碰它。私钥必须由负责人离线保管——**不要把它交给 agent**（agent 手里的
  签名就回到共享 token 的自证了）。
- 它不替代 `scripts/check_release_versions.py`（交付物版本同源）与 release-gate
  的 CI 门；GA 切版前两者必须各自为绿。
- 当前 `v1.27.0-rc.4` 因 MySQL pilot 抓到的回滚误判**不是**可交付候选（见
  `docs/release-notes/v1.27.0-rc.4.md`）；rc.5 起该回归已修复并复验。
