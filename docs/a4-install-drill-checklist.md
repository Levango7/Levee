# A-4 最小安装演练前置检查表（Install Drill Checklist）

状态：Proposed（演练准备材料；随首轮演练回读订正；2026-12-26 订正：镜像 tag 跟随当前候选 `v1.27.0-rc.5`，A-4 仍未执行）

`docs/release-candidate-v1.27.0.md` §7 GA 就绪裁决留了一个外部缺口：**A-4 四环境安装演练**——现有信创证据是 VM/WSL2 用户态，不是云/裸机干净安装。本文件是演练的**前置检查表**：把"在可用环境完成一次 A-4 最小安装演练"拆成可勾选的步骤。它不替代演练本身，也不构成 A-4 证据；证据以演练记录（本表勾选 + 命令输出留档）为准。

chart 事实全部引自 `deploy/helm/levee/`（values.yaml / templates/）与 `docs/cli-reference.md` §28，键名逐字对齐。

## 0. 前置条件

| 项 | 要求 | 说明 |
| --- | --- | --- |
| Kubernetes | ≥1.28 单节点（k3s/kind 均可） | 最小演练不要求多节点；A-5 租约锁浸泡才需要真实多节点 |
| helm | ≥3.14（本地 `helm lint`/`template` 已验证可用） | chart 本身过 CI 的 helm-lint |
| 镜像 tag | `v1.27.0-rc.5` | **必须是已发布的 git tag 名**——`scripts/check_release_versions.py` 门禁拒绝未发布 tag：release.yml 按 git tag 名发 ghcr 镜像，`helm install` 才拉得到 |
| 网络 | 能拉 `ghcr.io/levango7/levee` | 私有环境需预先 mirror（见 §2 陷阱） |
| 磁盘 | ≥10Gi 可用 | PVC 5Gi + 镜像 + 日志 |

## 1. values 必改项盘点

`helm show values` 的默认值面向本地试验；演练按此表逐项确认：

| 键 | 默认 | 演练建议 | 依据 |
| --- | --- | --- | --- |
| `image.tag` | （chart 默认） | `v1.27.0-rc.5` | release-versions 门禁：tag 必须已发布 |
| `persistence.size` / `storageClass` | `5Gi` / `""` | 裸机/云环境**必须显式 storageClass**（空串吃集群默认，默认不存在则 Pending） | values.yaml `storage` 段 |
| `auth.mode` | `single` | 保持 `single`；`auth.token` 或 `existingSecret` 二选一 | values.yaml 头注：mode=single + auth.token（或 existingSecret）+ 可选 ingress |
| `chatops` 两处 `secret` | 占位 | 换随机长串（或留空禁用 chatops） | values.yaml `# secret: "<随机长串>"` |
| `database.driver` | sqlite（文件型） | 最小演练保持 sqlite；验外部 PostgreSQL 需 `externalSecretName` 或 `dsn` 并把 driver 补成 `postgres` | values.yaml `# 外部 PostgreSQL（生产推荐）` 段 |
| `ingress.enabled` | `false` | 演练保持 false（端口转发够用），除非验 ingress 路径 | values.yaml `ingress` 段 |
| `resources` | requests 200m/256Mi, limits cpu 2 | 单节点小环境可保持；limits memory 按宿主实况调 | values.yaml `resources` 段 |
| worker 快照共享卷 | 留空用本地卷 | 单节点演练留空；**多节点才需要 RWX PVC**（NFS/CephFS） | values.yaml worker 段注释 |

## 2. 渲染自检（零集群）

安装前在本地把渲染问题全部出清：

```sh
helm lint deploy/helm/levee -f drill-values.yaml
helm template levee deploy/helm/levee -f drill-values.yaml \
  --set image.tag=v1.27.0-rc.5 > rendered.yaml
grep -c "image: ghcr.io/levango7/levee" rendered.yaml   # 确认 tag 落位
```

**陷阱**：
- `helm template` 不校验镜像存在性——tag 写错只有 `helm install` 后 ImagePullBackOff 才暴露；先 `docker manifest inspect ghcr.io/levango7/levee:v1.27.0-rc.5` 确认镜像在仓库里。
- `storageClass: ""` 在某些云上是合法值（用默认 StorageClass），在裸机 k3s 上是"未设置"——渲染后 grep `storageClassName` 确认落了什么。
- `existingSecret` 引用的 Secret 必须在安装**前** `kubectl apply`（chart 不会替你建外部 Secret）。

## 3. 安装与冒烟

```sh
kubectl create namespace levee-drill
helm install levee deploy/helm/levee -n levee-drill -f drill-values.yaml
kubectl wait --for=condition=available deploy/levee -n levee-drill --timeout=300s
helm test levee -n levee-drill        # templates/tests/test-healthz.yaml 健康探针
```

冒烟清单（对照 cli-reference 章节）：

1. `kubectl port-forward` 后 `levee status`（§1 变更管理）能连上。
2. 建一个 demo run 并 `levee audit list <run-id>`（§7）看到 audit 行——证明 WORM 链在写。
3. `levee audit verify <run-id>` 退出码 0——链验证通。
4. （若验外部 PG）`levee doctor` 数据库腿绿。

## 4. 证据留存

演练记录按此清单归档（与 `docs/pilot-metrics.md` §5 的 evidence 目录约定对齐）：

- `drill-values.yaml`（脱敏后：token/secret 替换为 `<redacted>`）与渲染产物 `rendered.yaml`
- 安装/冒烟每条命令的输出（含退出码）
- `levee audit report` 快照
- `levee backup` 产物（注意 §28.1 边界：**不含** `templates/`、`audit-archive/` 与 `<dataDir>` 文件型状态，单独拷贝）
- 环境快照：`kubectl get nodes -o wide`、`kubectl get all -n levee-drill`、宿主 `uname -a`

**A-4 的边界提醒**（GA 裁决 §5/§7 原文）：WSL2/VM 用户态证据**不算**裸机安装证据；本检查表跑在云主机/物理机上的那一次，才计入 A-4。跑在 WSL2 里只算"检查表本身的可执行性验证"。

## 5. GA 证据对齐（2026-12-26 增，对齐 `docs/ga-gate.md`；2026-12-28 订正：对齐 `90812303` 签署强化）

GA 入口门禁已把 A-4 列为四项必需外部证据之一（`A-4`/`A-5`/`D-2`/`PILOT`），由
`scripts/check_ga_gate.py` 验收。演练闭合后额外做四件事，否则演练记录无法进入
GA 证据链：

1. **报告落点**：演练报告写入 `docs/platform-support-matrix.md §1`（`docs/ga-gate.md`
   证据声明示例中 A-4 的指针位），含环境规格/安装步骤/结果/日期。**指针必须指向
   仓库内真实存在的文件**——门禁做 pointer existence check，指向不存在路径直接失败。
2. **条目素材**：从演练记录抽出 GA 证据条目素材（schema `levee-ga-evidence/v1`）：
   `{"id":"A-4","status":"closed","evidence":"<上述指针>","closed_at":"<完成日>"}`。
3. **Ed25519 签署**（`90812303` 起，仅 JSON 不再够）：用
   `scripts/ga_evidence_signing.py` 对 evidence 文件字节做 detached 签名
   （默认 `<evidence>.sig`），公钥 `docs/ga-evidence-pubkey.ed25519` 入库、
   **私钥绝不进仓**。验收命令：`python scripts/check_ga_gate.py --evidence PATH
   --evidence-sig PATH --pubkey PATH`；缺钥/坏签名 **fail-closed**。
4. **内容真实性**：门禁只验声明存在、闭合、指针与签名，**内容真实性由指针指向的
   演练记录负责**（`docs/ga-gate.md`「边界（不宣称）」），所以第 1 步的报告必须经得
   起独立复查。
