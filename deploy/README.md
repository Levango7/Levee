# deploy —— LEVEE 交付物（裸金属 / 容器）

三条交付路径，按客户环境选一条：

| 路径 | 适用 | 入口 |
| --- | --- | --- |
| **裸金属 / VM（推荐主线）** | 物理机房、无 K8s、等保要求最小依赖 | `deploy/baremetal/install.sh` + `deploy/systemd/levee.service` + [deployment.md](../docs/deployment.md) |
| **Kubernetes（Helm）** | 有 K8s 的客户，一配置即部署 | `deploy/helm/levee/`（`helm install levee ./levee -f your-values.yaml`） |
| **容器（无 K8s）** | docker/podman 直接跑 | `docker run ghcr.io/levango7/levee:<版本> serve ...`（仓库根 Dockerfile 构建） |
| **实验室（试点/验证）** | 在 4~5 台 VM 小集群上跑通试点演练、产出案例证据 | [lab/](lab/README.md)（`bootstrap.sh` 一键安装 + 三条 CI 守护的演练工作流） |

## 镜像来源

- 每个 `v*` tag 的 Release 会构建并推送多架构镜像到 **GHCR**：
  `ghcr.io/levango7/levee:<版本>` 与 `:latest`（linux/amd64 + linux/arm64）。
- GHCR 包默认**私有**：客户现场拉取需要把镜像同步到客户镜像库，或配置
  `imagePullSecrets`（Helm 的 `imagePullSecrets` / 裸金属的 `docker login`）。
- 离线/气隙现场：`docker save` 导出后 `docker load`，或直接用二进制包
  （Release 的 `levee_<版本>_linux_<arch>.tar.gz`）。
  注意二进制内已 `go:embed` 前端产物，**不需要**单独发前端文件。

## 模板与真实旗标的一致性

Helm 模板里的每个参数都对应 `levee serve --help` 的真实旗标。**这条一致性现在有两道机器门禁，改模板不必再靠人核对**：

```bash
# 1) 每个旗标对着活的 cobra 树解析（含 systemd 单元的 ExecStart）
go test ./cmd/levee/ -run TestDeliveryArtifactsPassRegisteredServeFlags

# 2) 渲染 + lint + 打包：模板语法、.Values 路径、<no value> 落进 args
bash scripts/validate_delivery.sh
```

两者都在 CI 的 `test` 与 `delivery` job 里跑。为什么需要两道：第 1 道能发现"旗标名不存在"，但它只读模板文本，看不见模板渲染失败；第 2 道能发现渲染问题，但 helm 不知道 `levee` 有哪些旗标。

历史上这里只写了"改模板前手工核对 `levee serve --help`"，而 chart 带着一个不存在的 `--cluster-dispatch-worker-capacity` 发了版——每次 `helm install --set mode=cluster` 起来的 Pod 都以 "unknown flag" 退出。手册式核对在无人复述流程时等于没有核对。

同族但上面两道检查都覆盖不到的一层是**镜像引用本身**：旗标名与模板渲染都能过，而 `image.tag` 指向一个 registry 里不存在的 tag，`helm install` 照样起不来（ImagePullBackOff）。真实事故：`release.yml` 推的镜像 tag 就是 git tag 名（带 `v`），而 chart 里写的是不带 `v` 的版本号，v1.18.0 起如此——`values.image.tag` 与 `Chart.appVersion` 相等、git tag 也存在，所以旧的版本门禁一路判绿。现在 `scripts/check_release_versions.py` 规则②要求 `image.tag` **逐字**出现在 tag 集合里，渲染出的那串字符才是被校验的对象。**从旧 tag 部署时的自救**：`helm install … --set image.tag=vX.Y.Z`（X.Y.Z 是你实际要跑的那个发布，v1.19.0 的镜像是 `ghcr.io/levango7/levee:v1.19.0`）。

留作备查的手工动作（例如临时排查某个旗标是否存在）：

```bash
levee serve --help
```

模板的验证方式（仓库维护者）：

```bash
helm lint deploy/helm/levee
helm template levee deploy/helm/levee                                    # 单机
helm template levee deploy/helm/levee --set mode=cluster \
  --set postgres.enabled=true --set ingress.enabled=true \
  --set auth.namedTokens[0].name=alice --set "auth.namedTokens[0].secret=x"
```

## 数据库后端：两条门，不要混

| 形态 | 怎么选 | DSN 从哪来 | 为什么不是另一条 |
| --- | --- | --- | --- |
| **单节点 + SQLite**（默认） | 什么都不设 | `persistence` 卷里的 `database.path` | — |
| **单节点 + PostgreSQL**（#47 起合法） | `postgres.dsn` / `postgres.externalSecretName` / `postgres.enabled=true` | Secret → `LEVEE_DATABASE_DSN` → 配置项 `database.dsn` | serve 在没有 `--cluster` 时**拒绝** `--pg-dsn`，那条旗标不是单节点的入口 |
| **集群（mode=cluster）** | `mode=cluster` | Secret → `LEVEE_PG_DSN` → `--pg-dsn` 旗标 | 配置里的 `database.dsn` 若同时存在，必须与该旗标相等，否则 serve 启动失败（#47 的同一库约束） |

要点：

- **凭据永不进 ConfigMap**。`database.dsn` 已登记进 `internal/config` 的 `LEVEE_*` 环境绑定表，所以 Chart 只把驱动写进 `config.yaml`、DSN 留在 Secret 里注入。改这条之前先想清楚：ConfigMap 是 `kubectl get cm -o yaml` 谁都能读的对象。
- **没写驱动时，Chart 按"你有没有要求 PostgreSQL"补 `database.driver`**；显式写了 `driver: sqlite` 又启用 PostgreSQL 是一份自相矛盾，Chart **不改写**它，交给 `config.Validate` 大声拒绝启动（`database.dsn is only used when database.driver = postgres`）。
- 同时写了 `externalSecretName` 与 `postgres.dsn` 时，**外部 Secret 完全优先**：Chart 既不渲染同名 Secret（覆盖现场拥有的对象比少一个对象更糟），也不把 values 里的 DSN 写到任何地方。
- 每个 Pod 都带注解 `levee.qoder/database-backend: sqlite|postgres`——"我到底连的是哪种库"应当在工作对象上一眼可见，而不是要人去比对 ConfigMap 与 Secret。
- 试用/演示可用内嵌单副本 `postgres.enabled=true`（无 HA、无备份）。生产请用既有 PG / 云 RDS。

```bash
# 单节点 PostgreSQL（外部实例）：Secret 由现场维护，键名必须是 dsn
helm install levee ./deploy/helm/levee \
  --set postgres.externalSecretName=my-levee-pg-secret
# database.driver 会被补成 postgres；Chart 不会去创建名为 levee-pg 的 Secret

# 渲染出来核对（CI 里跑的是同一批断言）
bash scripts/validate_delivery.sh
```

## 部署前必读（安全约束，来自 docs/security-audit.md 的生产准入清单）

1. **认证必须用命名令牌或 OIDC**——单令牌模式无法在审计里证明"谁做的"；
2. **gRPC 端口（9090）不要直接暴露**：gRPC 原生端口已内置与网关同口径
   的令牌桶限流（`--rate-limit` / `--rate-burst`），但直连仍绕过网关
   的认证面与可观测层；gRPC 端口置于内网/VPN/网络策略之后；
3. `LEVEE_MASTER_PASSWORD` 走 secret 注入，不落盘、不进镜像；
4. `levee -c /etc/levee/config.yaml system doctor` 通过后再接入生产目标机；先在测试机群跑通一次完整
   计划 → 审批 → 执行 → 回滚演练。

## 离线安装 / 升级验收（CI drill）

入口：`.github/workflows/offline-baremetal-drill.yml` + `scripts/offline-baremetal-drill.sh`。
改动 `deploy/baremetal/install.sh`、`deploy/systemd/*`、`deploy/baremetal/Dockerfile.acceptance`
或 drill 本身时 PR 自动触发；也可在 Actions 里 `workflow_dispatch` 指定 `old_tag` / `new_tag`
手动验收任意一对已发布版本。无生产主机、无云资源、不发布端口。

它在 `docker run --network none` 的 systemd 容器里完成整条链路，任何一步失败都会上传证据
（安装日志、systemd 状态、journal、版本输出、配置/凭据哈希）：

1. 先断言容器内**外网不可达**，安装与升级因此不可能偷偷联网补依赖；
2. 用旧 release 的二进制 + **该 release 自己的配置模板**安装，重跑一次验证幂等且不覆盖既有配置；
3. 起 `levee.service` / `levee-web.service`，断言 `healthz`、Web UI、`system doctor`、凭据写入；
4. 用新 release 二进制升级，再次验证幂等、配置与 `levee.env` 哈希不变、版本输出确实从旧到新。

最近一次结果：**2026-12-25，`v1.26.1` → `v1.27.0-rc.5`，`acceptance=PASS`**
（run [51798783391](https://github.com/Levango7/Levee/actions/runs/51798783391)。
摘要：`old-installed-version=1.26.1`、`new-installed-version=1.27.0-rc.5`；旧版安装重跑与新版的 `doctor=ok`、`healthz-ok,ui-ok`；`old-rerun-config-preserved` 与 `upgrade-config-preserved` 同为 `04ac7a1a…`；`persistent-sentinel=offline-acceptance-sentinel`）。
上一轮 `v1.26.1` → `v1.27.0-rc.4` 的 `acceptance=PASS` 为 run [51606890919](https://github.com/Levango7/Levee/actions/runs/51606890919)；更早 `v1.27.0-rc.3` 为 run [50693405660](https://github.com/Levango7/Levee/actions/runs/50693405660)、`v1.27.0-rc.1` 为 run [50275002934](https://github.com/Levango7/Levee/actions/runs/50275002934)。
这条 drill 在落地过程中抓到并已修复两个真实安装器缺陷：`config.yaml` 以 `0640 root:root`
落盘导致服务用户读不到配置；样例 `data_dir: ~/.levee/data` 按服务账号 HOME 展开到安装器从未创建的
目录，sqlite 打不开库。两者都会让"照文档装完"的服务反复重启。

边界：这是**容器化的发行版验收**，不是物理裸机或信创硬件证据；真机、ARM、国产 OS 仍需单独演练。
