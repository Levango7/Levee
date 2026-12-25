# LEVEE 生产部署与升级手册

本手册面向生产环境，覆盖 LEVEE 的部署拓扑、安全加固、系统服务化、监控接入、数据备份与版本升级。所有旗标与配置键均与当前代码实现核对，未包含未实现的能力。

> 适用版本：v1.12.0 及以后。命令行细节以 `levee <cmd> --help` 与 [cli-reference.md](cli-reference.md) 为准。

## 1. 部署拓扑

LEVEE 是单二进制程序，按角色拆分为三类常驻进程，可按需组合：

| 进程 | 命令 | 职责 | 默认端口 |
|------|------|------|----------|
| API 服务 | `levee serve` | gRPC 服务 + REST 网关（`/api/v1/`）+ `/healthz` + `/metrics` | gRPC `:9090`、HTTP `:8080` |
| Web UI | `levee web` | 服务内嵌 Vue 3 SPA，并可把 `/api/*` 代理到 API 服务 | `:8081` |
| 告警网关 | `levee alert serve` | 接收 Prometheus / 自定义 webhook 告警，去重/聚合/静默 | `:9095` |

- **单机部署**：一个 `levee serve`（SQLite 存储）+ 一个 `levee web` 即可满足大多数场景；需要告警接入时再加 `levee alert serve`。
- **集群部署**：多个 `levee serve` 节点共享一个 PostgreSQL 存储后端（`--cluster`）。集群协同分四层，均已接线：
  - **持久化成员注册**：节点心跳写入 PG `cluster_nodes` 表（含 stale 检测），**不是进程内状态**（`internal/cluster/pg_registry.go`）。
  - **leader 选举 + 租约式分布式锁**：选举规则为「优先 `role=master` 且 `status=active` 的最小 ID，否则回退到最小 ID 的 active worker」（`internal/cluster/node.go` 的 `ElectLeader`）；锁带租约、过期可抢占。
  - **执行围栏与故障接管**：运行中的变更持执行租约（`--cluster-exec-lease-ttl`），执行节点崩溃后由 leader 接管循环（`--cluster-takeover-interval`）把其运行中变更收敛到 `interrupted` 终态，**不重跑副作用**（审计留痕，需再驱动用 `RetryChange`）。
  - **跨节点调度**：leader 把已批准 run 分派给空闲 worker 节点（`--cluster-dispatch-interval` / `--cluster-dispatch-capacity` / `--cluster-dispatch-claim-timeout`），worker 节点在本机执行。
  后两层是 **leader-only 循环且需要 `--engine-enabled`**；把对应间隔设为 `<= 0` 可单独关闭该循环（关闭接管循环时**执行围栏仍然生效**）。`--cluster` 启动时会在日志中打印一行协同能力摘要（`cluster coordination: shared storage, membership, locking; ...`）。

分布式执行 Agent（`levee agent start`）为独立常驻进程，注册到 master 节点承担任务执行，见 [cli-reference.md 第20章](cli-reference.md)。

> **告警摄入有两条路径，不要混用。** `levee serve` 内部也注册了 gRPC `AlertService`，但它以
> **nil gateway** 构造（`cmd_serve.go` 的 `grpc.NewAlertService(nil, ...)`）：`ReceiveAlert` 仍会接受告警，
> 但只写入**内存 ring** 并广播给订阅者——**不落库、不套用静默规则、进程重启即丢**。
> 需要持久化、去重、聚合与静默，请部署 `levee alert serve`（`:9095`），它构造的是完整的 `AlertGateway`。

## 2. 前置要求

- 操作系统：Linux（推荐）/ macOS / Windows。Linux 下插件沙箱可启用 cgroup v2 硬限制（需 `/sys/fs/cgroup` 可写）；Windows 下插件沙箱启用 Job Object 硬限制（作业内存、活动进程数、CPU 速率上限 100%，关闭时清理进程树）。两者不可用或设置失败时自动降级为墙钟超时并输出 WARN。
- 存储：单机默认 SQLite（内嵌，无外部依赖）；集群需一个可达的 PostgreSQL 实例。
- 网络：API 节点之间、CLI/Web 到 API 节点的连通性；SSH/WinRM 到目标机的连通性。
- 凭据主密码：`LEVEE_MASTER_PASSWORD` 环境变量，运行时注入，**不落盘**。

## 3. 获取二进制

```bash
# 源码构建（需 Go 工具链；前端已预构建并 go:embed，无需 node）
make build

# 跨平台编译
make cross-build
```

构建产物为单一可执行文件 `levee`。生产部署只需分发该二进制 + 配置文件，无需运行时依赖。

> 若修改了 `web/` 前端源码，需先 `make web` 重新构建并更新 `internal/web/dist`，再 `make build`，否则内嵌 UI 仍是旧版。

**发行版与镜像**：

- Release 页提供六平台归档（`levee_<版本>_{linux,darwin,windows}_{amd64,arm64}`）；
- 每个 `v*` tag 同时构建多架构容器镜像 `ghcr.io/levango7/levee:<版本>`（默认私有，拉取需凭据）；
- 仓库自带交付物见 [deploy/README.md](../deploy/README.md)：裸金属一键安装脚本（`deploy/baremetal/install.sh`，幂等）、可直接安装的 systemd 单元（`deploy/systemd/levee.service`）、Helm chart（`deploy/helm/levee`，见 §14）。

**前端依赖源（构建期，可配）**：

- `web/package-lock.json` 里的 `resolved` 指向第三方镜像（npmmirror）——这是某次前端工具链升级时顺手带进来的，从没被当成一条依赖链审过；2026-11-11 该镜像的库损坏（`ER_NO_SUCH_TABLE` → HTTP 500），**每次镜像构建与 CI 的 frontend 腿都死在拉依赖上**，主线变红、5 个 dependabot PR 被卡住。
- 现在**安装时改写主机名**：`npm config replace-registry-host=always` ＋ `registry=<所选源>`，锁文件里的 214 个镜像 URL 会被改写到所选源。解析出的包集合不变，因此 `internal/web/dist` 产物逐字节不变（CI 的 dist 新鲜度门不受影响）。
- 默认源＝`https://registry.npmjs.org`（权威源，全球可用）。**镜像从此是优化项而非硬依赖**：
  - CI：设仓库/组织级变量 `NPM_REGISTRY` 即可切到别的源（如 `https://registry.npmmirror.com`），不改 workflow；
  - 本地镜像构建：`docker build --build-arg NPM_REGISTRY=https://registry.npmmirror.com .`；
  - 本地 `web/` 开发：锁文件不变，默认仍走锁文件里的镜像地址（国内更快）；需要时 `npm config set replace-registry-host always` ＋ `npm config set registry <源>`。

## 4. 配置

配置文件查找顺序：

1. `--config` / `-c` 显式指定的路径（必须存在，否则启动失败）
2. 默认位置 `~/.levee/config.yaml`

未找到配置文件时全部使用内置默认值 + 环境变量。完整键位参考 [`config.example.yaml`](../config.example.yaml)（与 `internal/config/config.go` 一一对应）。

**单个配置键的生效优先级**（高 → 低）：

```
环境变量 LEVEE_<SECTION>_<KEY>  >  配置文件值  >  内置默认值
例：LEVEE_DATABASE_PATH=/var/levee/levee.db 覆盖 database.path
    LEVEE_LOG_LEVEL=debug                   覆盖 log.level
```

> **日志三键的口径**：`log.level` / `log.format` / `log.output` **真的生效**——进程启动时 logger 就按
> 这三项配置（级别 / 格式 / 输出位置）。`server.log_level` / `server.log_format` 是旧别名，仅在对应的
> `log.*` **未显式设置**时生效；两者都设置且不一致时以 `log.*` 为准。

生产建议：

- `server.data_dir` 指向独立数据盘（如 `/var/lib/levee/data`），SQLite 库自动落在 `<data_dir>/levee.db`。
- `log.format: json`（或旧别名 `server.log_format: json`）+ `log.output: /var/log/levee/levee.log`，便于日志采集。日志文件按**追加**模式写入，**不做轮转**——请配 logrotate 或平台采集器。
- `channel.ssh.strict_host_check: true` 保持开启（默认即 true），防中间人。
- 需要提权时再用 `channel.ssh.become_method: sudo` + 专用账号，且目标机已配置免密 sudo；默认不提权。

## 5. 安全加固

### 5.1 鉴权（必须）

`levee serve` 设有**启动门禁**：未配置任何 token 且未显式 `--insecure` 时拒绝启动，避免生产环境意外暴露无鉴权 API。

三种注入 token 的方式：

```bash
# 方式一：命令行单令牌
levee serve --token <secret>

# 方式二：环境变量单令牌
LEVEE_TOKEN=<secret> levee serve

# 方式三：命名多令牌（可重复，name 成为认证主体）
levee serve --token <secret> --auth-token alice=<tok-a> --auth-token ci-bot=<tok-ci>
```

- 设置任一 token 后，gRPC 与 REST 网关均要求客户端携带匹配的 `Authorization: Bearer <token>`。
- **命名多令牌**：每个 `--auth-token name=secret` 映射到一个主体（subject）。命名令牌认证后，其主体注入请求上下文并**优先于**客户端自报的 `X-Acting-As`，使审计归属为“被证明的身份”而非“断言”。`--token` 单令牌行为完全向后兼容（不注入主体）。
- 生产环境**不要**使用 `--insecure`。

### 5.2 TLS

```bash
levee serve --addr :9090 --tls-cert /etc/levee/tls/server.crt --tls-key /etc/levee/tls/server.key --token <secret>
```

省略 `--tls-cert` / `--tls-key` 时为明文传输；若由上游负载均衡/反向代理终结 TLS，可让代理到 LEVEE 的内网链路保持明文，但须确保该链路隔离。

### 5.3 `/metrics` 端点鉴权

启用任一 token 后，运维端点 `/metrics` **默认同样要求 Bearer 鉴权**。无法携带凭据的采集器（如某些 Prometheus 部署）可用 `--metrics-public` 显式放开：

```bash
levee serve --token <secret> --metrics-public
```

建议优先让 Prometheus 携带 token 抓取（见第 9 节），而非放开匿名访问。

### 5.4 CORS 与限流

- CORS 默认拒绝所有跨域请求；同源不受影响。确需跨域时用 `--cors-origin` 白名单，避免 `*`。
- REST 网关与 gRPC 原生端口共用同一套全局限流口径：默认 200 req/s（令牌桶，突发 400）；触发时 REST 返回 429 + `Retry-After`，gRPC 返回 `ResourceExhausted "rate limit exceeded"`。按容量用 `--rate-limit` / `--rate-burst` 调整（负数关闭限流）。直连 :9090 不再绕过限流，但生产仍不应把 gRPC 端口直接暴露到不可信网络。

### 5.5 凭据主密码

`LEVEE_MASTER_PASSWORD` 用于凭据加密（AES-256-GCM + argon2id），仅在运行时通过环境变量注入，**绝不写入配置文件或镜像层**。

### 5.6 审计哈希链密钥（新部署建议必配；存量部署见下方注意事项）

设置 `LEVEE_AUDIT_HMAC_KEY`（≥16 字节口令）后，审计校验和与哈希链摘要由无密钥 SHA-256 升级为 **HMAC-SHA256**：只有持有密钥的一方能够构造出可验证的链，从而提供来源真实性（防"知情者重建整条链销毁篡改痕迹"）。未设置时回退无密钥 SHA-256 并在启动时输出 WARN；短于 16 字节视为无效口令，同样回退并 WARN。

注意事项：
- 与主密码同级管理（环境变量注入、不落盘）；所有读写同一审计库的进程必须配置**相同**的密钥，否则验链失败。
- 密钥一经启用不可随意更换：更换密钥会使存量记录的摘要无法复算，等效于断开历史链。确需轮换时先归档旧审计库，再以新密钥开新链。
- **在存量部署上"第一次启用"与"更换密钥"是同一件事**（2026-11-17 实测）：摘要口径是**部署级**的（一个环境变量、一个 `digest()` 出口），而链记录里**没有摘要模式标记**（`trace`/`audit` 表只有 `prev_hash`/`curr_hash`）。于是一条 unkeyed 建出来的链，在加了口令之后**每一条存量记录都算不出原摘要**：实测 4 条 trace 的链，unkeyed 时 `Verify` 返回 `count=4 err=nil`，加口令后返回 `ErrHashMismatch`（首条即失败），只读校验器 `VerifyTraces` 同样 `valid=false`（4 条失败）。**验链器分不清「运维换了 key」与「有人重写了链」**——两者都报「链断了」。
- **没有受支持的"就地换 key"命令**：`AuditChainBuilder.Rebuild` 有意不暴露为操作命令（`internal/audit/auditchain.go` 的 DECISION：篡改只报不静默重链）。因此存量部署要上 keyed，**唯一受支持的路就是上面那条归档重开链**——不要在上线窗口临时加口令。
- 密钥仅参与摘要计算，不进入审计记录内容，不会出现在 trace/detail 中。
- **2026-11-23 订正（key epoch）**：此后**新写入**的 keyed 摘要自带 8-hex key 指纹前缀（`k<8hex>:` / `hmac-sm3:k<8hex>:`）。因此"新部署配好 key 后轮换"的场景，验链器能把旧行判为 `key_epoch_mismatch`（换 key）而非 `hash_mismatch`（篡改）——两者在 `GET /audit/verify` 的失败类型里明确区分，`GET /audit/chain-mode` 还报当前 `key_epoch`。**但这不改变上面 §5.6 的结论对存量数据**：上面 2026-11-17 的实测针对的是**无 epoch 标记的旧行**（unkeyed 建链 + 事后加 key），它们仍只能报"链断了"，归档重开链仍是唯一受支持路径。要点：**新部署开局即配 key**，才能让后续轮换可区分。

### 5.7 SQLite 持久级别（`state.sqlite_synchronous`）

默认 `normal`：WAL 检查点时批量 fsync，数据库不会损坏，但操作系统整机崩溃时可能丢失最近几秒的 WAL 写入。审计强持久场景（合规要求"已确认记录的审计事件不得因断电丢失"）设 `full`：每事务提交即 fsync，写放大约 1-2%。非法值拒绝启动。环境变量 `LEVEE_STATE_SQLITE_SYNCHRONOUS` 同步可用；集群模式（PostgreSQL）不受此项影响。

## 6. 以系统服务运行（systemd 示例）

`/etc/systemd/system/levee.service`：

```ini
[Unit]
Description=LEVEE API server
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
User=levee
Group=levee
EnvironmentFile=/etc/levee/levee.env
ExecStart=/usr/local/bin/levee serve \
  --config /etc/levee/config.yaml \
  --addr :9090 --http-addr :8080 \
  --tls-cert /etc/levee/tls/server.crt --tls-key /etc/levee/tls/server.key
Restart=on-failure
RestartSec=3
NoNewPrivileges=true
ProtectSystem=full
ProtectHome=read-only

[Install]
WantedBy=multi-user.target
```

`/etc/levee/levee.env`（权限 600，属主 levee）：

```ini
LEVEE_TOKEN=<api-token>
LEVEE_MASTER_PASSWORD=<master-password>
# 命名多令牌示例（按需追加）：
# LEVEE 暂以命令行 --auth-token 传入；如需环境变量管理，可改写 ExecStart 追加 --auth-token 参数
```

Web UI 单独成服务（`levee-web.service`），`ExecStart=/usr/local/bin/levee web --addr :8081 --api http://127.0.0.1:8080`，或由反向代理统一入口。

启用：

```bash
systemctl daemon-reload
systemctl enable --now levee levee-web
systemctl status levee levee-web
```

**仓库自带可直接使用的版本**：`deploy/systemd/levee.service` + `deploy/systemd/levee-web.service`（含最小权限加固：`ProtectSystem=strict`、`ReadWritePaths` 限定数据目录、`$LEVEE_SERVE_EXTRA` 展开集群参数）与 `deploy/baremetal/install.sh`——幂等安装（建用户/装二进制/渲染单元/生成 0600 凭据模板），容器实测可直接重复执行。用法：

```bash
sudo ./deploy/baremetal/install.sh --binary ./levee --start
```

## 7. Web UI

`levee web` 服务内嵌 SPA，并可把 `/api/*` 代理到 API 服务：

```bash
# 与 API 同机，代理到本机网关
levee web --addr :8081 --api http://127.0.0.1:8080
```

生产通常用 Nginx / 反向代理把 `/`（UI）与 `/api/`（网关）收敛到同一域名与 TLS 证书下，避免跨域。

## 8. 健康检查

- `GET /healthz`（位于 `--http-addr`）：服务注册完成后返回 200；未就绪返回 503 `{"status":"unavailable"}`。用于负载均衡健康探测与启动探针。
- 命令行自检：`levee -c /etc/levee/config.yaml system doctor`（config / database / permission_matrix 三项；按实际配置文件路径调整）。

## 9. 监控接入（Prometheus）

`/metrics` 以 Prometheus text 0.0.4 格式暴露多组指标（变更生命周期、批处理耗时、门禁、审批、通道获取、锁、回滚、备份、告警、接管/派发计数、TLS 证书到期，以及**审计封链 / 全链校验耗时**直方图 `levee_audit_seal_duration_seconds`、`levee_audit_verify_duration_seconds`）。

**携带 token 抓取（推荐）**：

```yaml
scrape_configs:
  - job_name: levee
    metrics_path: /metrics
    static_configs:
      - targets: ["levee-1:8080"]
    bearer_token: "<api-token>"
    # 若 API 启用 TLS：
    # scheme: https
    # tls_config: { insecure_skip_verify: false }
```

若采集器无法携带凭据，才在 `levee serve` 上加 `--metrics-public`，并建议用网络策略限制该端口的访问来源。

**Helm 部署**可选用 `monitoring.serviceMonitor.enabled=true`（为该 Service 创建 ServiceMonitor，抓取 `http` 端口的 `/metrics`）与 `monitoring.prometheusRule.enabled=true`（内置 `LeveeAuditSealSlow` / `LeveeAuditSealFailures` / `LeveeTakeoverSettled` / `LeveeDispatchUnplaceable` / `LeveeTLSCertExpirySoon` 五条基础告警）。两者默认关闭、需要集群已有 Prometheus Operator CRD；它们**不会**改变 `/metrics` 的鉴权状态——启用 ServiceMonitor 时，请在 Prometheus 侧为该目标配置 bearer token，或显式接受 `gateway.metricsPublic=true` 的后果。

链路追踪：`serve` 启动时初始化 OpenTelemetry（`tracing` 配置段：`enabled` / `exporter` / `endpoint`，默认关闭），失败时优雅降级为 noop。注意 `endpoint` 为未来 OTLP 导出器预留，当前被忽略——设置它不产生任何效果。

## 10. 数据备份与恢复

使用内置 `levee backup` / `levee restore`（详见 [cli-reference.md 第28章](cli-reference.md)）：

```bash
# SQLite 备份（VACUUM INTO，守护进程运行时亦安全），附带 .sha256 校验和
levee backup --output /backup/levee-$(date +%F).db

# PostgreSQL 备份（纯 Go SQL dump，无需 pg_dump）
levee backup --pg-dsn "$LEVEE_PG_DSN" --output /backup/levee-$(date +%F).sql

# 定期校验已有备份
levee backup --output /backup/levee-2026-08-28.db --verify-only
```

> `levee backup` 只覆盖数据库本身，**不是**整个部署的备份；结果文档会带 `scope: database-only` 明示这一点。以下文件型状态都不在数据库备份内，需与数据库备份一起单独归档并异地留存：
>
> - 模板库：默认 `~/.levee/templates/*.json`（`<dataDir>` 的父目录下）。恢复到新目录后若模板库缺失，`template list` 为空、`levee new <name>` 会报 template not found；
> - serve 的审计归档 `<dataDir>/audit-archive/audit-archive.jsonl`（归档语义与容量/异地策略见 §10.1 与 [ADR-013](adr/ADR-013-audit-archive-lifecycle-policy.md)，配置见 `config.example.yaml` 的 `audit.retention_*`）；
> - `<dataDir>` 下的策略/角色/权限 YAML、`drift/` 基线与快照、`plugins/` 与插件注册库、`push.json` / `push_devices.json`、`feedback.json` 等。
>
> `push.json` 等文件可能含凭据，归档需按密钥同等保护。

建议用 cron 周期备份并把产物异地留存。恢复见第 11 节升级流程与 cli-reference。

### 10.1 审计归档的容量、生命周期与异地留存（策略见 [ADR-013](adr/ADR-013-audit-archive-lifecycle-policy.md)）

机制一句话：`retention_days`（默认 180）超龄的审计行由 serve 侧清扫追加导出到 `<dataDir>/audit-archive/audit-archive.jsonl`；**活表行永不删除**（WORM + 哈希链），归档文件本身同时是幂等去重账本（重启时按文件内容续种）。

- **不轮转/不切割**：对活跃 JSONL 做 rename/truncate/按月切割，会在下次 serve 重启后把仍在库内的超龄行重复导出。文件保持追加式永续；如需回收空间属产品级改动（需先给清扫器加持久化水位），不要在线上手切。
- **容量估算**：每行 0.5–2 KiB；`日均审计条数 × 1.5 KiB × 天数`。参考：1 万条/天 ≈ 5.5 GB/年。给数据卷配 80% 使用率告警（§9）。
- **每日异地快照（运维执行，LEVEE 不内置上传）**：

  ```bash
  # 每日快照 + 校验和，推到对象存储并启用 WORM/合规保留（≥180 天，建议 1 年）
  sha256sum /var/lib/levee/data/audit-archive/audit-archive.jsonl > /backup/audit-archive.jsonl.sha256
  rclone copy /var/lib/levee/data/audit-archive/ remote:levee-audit/$(date +%F)/ --checksum
  ```

  WORM 落点：S3 Object Lock（compliance mode）、OSS 合规保留策略、MinIO object retention 均可；保留期 ≥180 天（M-02 底线），建议 1 年。
- **恢复演练**：每年至少一次——从对象存储取回副本、`sha256sum -c` 校验、抽行与 `levee audit list` 比对；纳入 §15 交付检查单年检项。

> PostgreSQL 恢复语义（v1.13+）：恢复到**空库**是主路径——恢复前自动重放迁移建齐 schema，再按外键依赖拓扑序回放，旧版本备份同样可用；目标库**仍有数据**时恢复会被拒绝并列出持数表，仅灾难恢复场景可加 `--allow-destructive-restore`（单事务内临时挂起 WORM 触发器、提交前校验恢复）。CI 对 PG 备份/恢复做全链路演练门禁（建库→造数→dump→恢复→逐表指纹对比）。

## 11. 升级流程

LEVEE 为单二进制，升级即“备份 → 替换 → 验证”。推荐流程：

1. **冻结变更**（可选但建议）：升级窗口内避免发起新变更，或用 `levee pause-all --reason "升级"` 全局暂停。
2. **备份当前数据**：
   ```bash
   levee backup --output /backup/pre-upgrade-$(date +%F).db
   ```
3. **记录当前版本**：`levee version`。
4. **替换二进制**：将新版 `levee` 覆盖 `/usr/local/bin/levee`（或先放到旁路路径并原子 `mv`）。
5. **重启服务**：`systemctl restart levee`（及 `levee-web` / `levee alert serve` 等相关服务）。
6. **健康验证**：
   - `curl -fsS http://127.0.0.1:8080/healthz` 返回 200；
   - `levee system doctor` 全部 OK；
   - `levee version` 显示目标版本；
   - 抽查一条变更 `levee list --limit 1` 与审计 `levee audit verify <run-id>`。
7. **恢复服务**：若第 1 步执行了全局暂停，`levee resume-all --reason "升级完成"`。

**库结构（schema）自动迁移**：第 5 步重启时，`levee serve` 会把库结构前推到当前版本，无需人工执行 SQL。机制与边界：

- 版本号记在 `schema_version` 表里，SQLite 与 PostgreSQL **各自独立递增**（两条梯子可以不同长，因为有的步骤是方言专属的）；
- **只前进、不后退**：新二进制会把库迁到更高版本；从含本守卫的版本起，二进制遇到更高版本的库会**拒绝打开**（`database schema is newer than this binary supports`），不再静默运行在陌生 schema 上（更早的已发布二进制没有这条检查）。因此回退必须先恢复升级前第 2 步的备份，再换回旧二进制（SQLite / PostgreSQL 的具体路径见下方「回滚」）；
- **多节点共享 PostgreSQL**：迁移发生在第一个新版本节点启动、打开共享库时（`NewPGStore` 调用 `pgMigrate`，advisory lock 串行化），不存在「替换完再单独执行迁移」的步骤。安全顺序是：**停掉所有旧节点 → 原地替换二进制 → 启动**；不要保留旧进程继续服务。守卫只在节点重新打开库时生效，不会清退运行中的旧进程；从更早的已发布版本升级时，旧二进制也没有这条检查。混合版本窗口必须避免，不能依赖守卫兜底；
- 每个迁移步骤跑在**自己的事务**里，失败即整体回滚且**不写版本号**，下次启动重试同一版本；
- PostgreSQL 侧先取一把 advisory lock，多个节点同时升级不会互相踩 DDL；
- 例：v7（PostgreSQL）把 `cluster_nodes` 收敛到统一 DDL——去掉早期 state 侧建表遗留的 `UNIQUE (address)`（节点身份是 `id`，同一监听地址换新 `id` 重注册是接管动作的正常形状，留着它会让接管失败于 `SQLSTATE 23505`），并给早期 cluster 侧建表补上 `capabilities` 列。两条语句都幂等。

**回滚**：若新版本异常，用升级前备份恢复后回退二进制。SQLite 与 PostgreSQL 的恢复路径不同：

SQLite（单机/文件库）：

```bash
systemctl stop levee
levee restore --input /backup/pre-upgrade-<date>.db --yes
# 将旧版二进制 mv 回 /usr/local/bin/levee
systemctl start levee
```

PostgreSQL（集群/共享库）：

1. 停掉所有节点；
2. 用**旧版本二进制**把升级前备份恢复到**新建空库**：`levee restore --input /backup/pre-upgrade-<date>.sql --pg-dsn <new-dsn> --yes`。不要恢复到已升级的库：restore 会先在目标库重放迁移，目标版本更高时会 fail closed；PG dump 会写出 `schema_version` 表及其行，但 `levee restore` 明确不回放这些行；恢复后的版本始终由目标二进制迁移器决定，手工用 `psql` 回放 dump 时也必须自行排除 `schema_version`；
3. 把配置 `database.dsn` / `--pg-dsn` 指向新库，启动旧版本二进制；确认后再下线旧库。

> SQLite 恢复会自动先写 `<db>.pre-restore` 安全快照，误恢复可据此再次回退；恢复前会校验 SHA-256 与 `integrity_check`，校验失败不做任何替换。SQLite restore 还会在替换前读取备份的 `schema_version`，高于本二进制支持版本时拒绝替换。

**跨版本注意事项**：升级前阅读 [CHANGELOG.md](../CHANGELOG.md) 对应版本的 “变更/安全” 段落，确认是否有旗标默认值或行为变化（例如本版本 `/metrics` 默认鉴权、REST 方法校验收紧）。

## 12. 集群模式（如实说明）

```bash
levee serve --cluster \
  --pg-dsn "postgres://user:pass@pg:5432/levee" \
  --node-id node-1 --node-addr 10.0.0.11:9090 --node-role master \
  --token <secret>
```

当前能力边界：

- **节点能力申报（可选）**：`--node-capabilities shell,pkg` 把"这个节点声明自己能执行哪些模块"写进 `cluster_nodes.capabilities`（启动日志打印规范化结果）。每次 join 都会刷新该列：声明属于此刻说话的这个节点，重启时不再声明即清空（与 `agents` 表同一条契约）。可查：`GET /system/cluster-status?capability=<name>`；K8s 侧由 `cluster.nodeCapabilities` 注入，master 与 worker Deployment 都吃这一个值（同一镜像＝同一批模块），留空则两个 Deployment 的 args 与加这个值之前逐字一致。**模块名不参与派发**——`internal/dispatch` 按负载挑最闲的**合格** worker，模块名不进入"合格"的判定，声明改变的是运维能否回答"这批节点里谁装了 pkg"，不改变工作落在谁身上。**跨机房放置是唯一例外**：`--node-regions dc-north,dc-south` 声明本节点能到达哪些机房（写成保留 token `region=<名>`，同一列），再把目标机在 inventory 里打上 `region: dc-north` 标签，派发就只把该 run 交给声明覆盖了该 run 全部所需机房的节点。判据：全部目标都不带标签＝与引入前逐字节相同；部分带标签（含目标行已从 inventory 删除）＝拒绝派发并报 `region_unresolved`；跨两个机房而**没有任何节点同时声明这两者**＝报 `no_single_node_spans_regions`（一次变更整条交给一个节点，不拆分）；plan 本身不可解码＝报 `plan_unreadable` 拒绝派发。某个机房无人声明等没有合格节点时报 `no_eligible_node`，run 留在 `approved`、`levee_dispatched_runs_total{result="unplaceable"}` 计数、`levee cluster status` 的 `Unplaceable Approved Runs` 段列出每条卡住的 run 与原因。reclaim（超时回收重派）走同一判据——只约束首次分配会让回收路径漏掉机房覆盖。**机房名的两侧同语法**：节点旗标与 inventory 标签的值都按机房名校验（首尾空白去掉，中间空白/逗号拒绝），导入时值不合法即点名 `label "region"`，已存在的行可用 `levee target label set <address> region=<名>` 改——两侧存下的都是同一个规范值，因为派发是按字符串逐字节比较的。
- **已具备**：
  - 共享 PostgreSQL 存储带来的数据一致性；
  - 持久化成员注册：节点写入 `cluster_nodes` 表并周期心跳（默认 10s 一次，30s 未心跳被对端标记 offline），各节点本地视图从共享表收敛，leader 按确定性策略（active master 最小 ID，缺则 active worker 最小 ID）在各节点独立收敛；
  - 租约式分布式锁（`cluster_locks` 表）：锁带租约过期时间，持有者需周期续租；持有者崩溃或失联后租约到期，其他节点可自动抢占接管，无需人工干预。每次获取/抢占携带单调递增的 fence token，供未来的接管工作做隔离校验。
  - 跨节点任务调度：leader 的 dispatch 循环把已批准且尚无属主的 run 派给负载最低的活跃 worker（容量上限 `--cluster-dispatch-capacity`），worker 循环领取并执行；`run_assignment` 带单调 epoch，超时未领取的 pending 派发会被 leader 回收重派并围栏旧属主（`--cluster-dispatch-claim-timeout`）。两个循环都只在 `--engine-enabled` 且 `--cluster-dispatch-interval > 0` 时启动，单机模式下刻意不启动（sweep 是 leader-only 的，没有成员就无人可派）。
- **仍在边界内**：在途变更**不会由他端续跑**。执行者崩溃后，takeover 循环把它的 run 结算为 `interrupted` 并留一条接管事件（控制台"集群状态"页的时间线可读，`GET /system/takeover-events`），恢复执行需要人重新批准或重试——这是设计取舍（半执行的变更不该被另一台机器当作可续的账），不是缺件。节点角色（`--node-role master|worker`）决定谁跑 leader-only 的循环，成员身份与派发资格并不按能力过滤。

因此多节点部署应视为“共享存储 + 共享成员/锁 + 多接入点”，可用性提升依赖外部负载均衡与健康检查（`/healthz`）摘除故障节点，而非内置的在途工作自动切换。`serve --cluster` 的启动日志（`cluster coordination: …`）会把这条边界再说一遍，请在容量与 SLO 评估中纳入。

**变更日历（冻结期）与"哪个数据库"的唯一口径**：`levee serve --cluster --pg-dsn …` 会在**它自己那个 PostgreSQL 库**上建 `calendar_windows`（PostgreSQL 形状：`TIMESTAMPTZ` 列 + `$n` 占位符）并据此强制冻结期——plan 与 apply 执行前各判一次，命中即 `FailedPrecondition` 且不留计划产物，回滚豁免（口径见 `leveelang-spec.md` §4.2b）。冻结期要拦得住，写它的进程和读它的进程必须落在同一个库，而这件事现在由**配置文件一处决定**：`database.driver` 取 `sqlite`（默认，`database.path` 那个文件）或 `postgres`（此时 `database.dsn` 必填）。所有 CLI 命令、未加 `--cluster` 的 `serve`、`system status`/`doctor` 的探活、以及 `levee calendar` 都走同一个决策函数（`cmd/levee/helpers.go` 的 `openStoreFromConfig`），不存在"这条命令连本机、那条连服务端"。因此集群部署的推荐做法是把服务端那份 `configs/config.yaml`（`driver: postgres` + `dsn`）交给运维侧使用；`calendar create --frozen` 成功后仍会在 stderr 打印它写到哪个库，`driver: sqlite` 时额外警告"这是本地文件、服务端读不到"。

三条启动期硬约束，都是为了避免"看起来配置好了其实各连各的"：

- `serve` 只给 `--pg-dsn` 而不给 `--cluster`：启动失败。该旗标是集群共享存储的入口，未启用协调（无成员、无租约、无 fencing）的进程连上集群库，比它退回本机文件更危险；真要单节点 PostgreSQL，请用 `database.driver: postgres`。
- `--cluster` 时 `--pg-dsn` 与 `database.dsn` 同时出现且指向不同：启动失败，并打印两者的**脱敏端点**。同一部署里两个答案等于没有答案。
- 多租户（`tenant.enabled: true`）下服务端持有的 store 是 `tenant.TenantStore` 装饰器；日历按底层真实库判定方言（`state.Underlying`），因此开启隔离不会让冻结门禁失效。
- 用 `database.driver: postgres` 让 CLI 直连共享库时，**每条命令打开连接都会走一遍与 serve 相同的迁移路径**（`state.NewPGStore` 在建池后应用 `pgMigrations`，与 `internal/backup` 共用同一把 advisory lock）。这是"读同一个库"的必要条件，但意味着服务账号需要 DDL 权限；若只想让服务端读写共享库、CLI 不碰，请让 CLI 侧配置继续指向本机 SQLite——`calendar create --frozen` 会明确告诉你那一行落在哪个库，而 `serve` 在它的日历表为空时会 WARN 提示可能是两边 `--config` 不一致。

DSN 里含凭据，所以它不会出现在任何输出面上：`system status`、`system config get database.dsn`、启动日志与错误串一律打印 `postgres@host:port/db`（`internal/state.RedactDSN`，非 URL 形态的连接串整体 withheld 而不回显），`levee backup` 的结果文档同此口径。

## 13. 常见问题

- **服务拒绝启动，提示缺少 token**：这是启动门禁生效。配置 `--token` / `LEVEE_TOKEN` / `--auth-token` 之一；仅本地开发可用 `--insecure`。
- **`/metrics` 返回 401**：启用鉴权后该端点默认需要 Bearer token。让采集器携带 token，或显式 `--metrics-public`。
- **REST 接口返回 405 method not allowed**：本版本起变更类操作强制 POST、`logs`/`trace` 强制 GET；请校正客户端请求方法。
- **Web UI 打开但无数据**：确认 `levee web --api` 指向的网关地址可达，且浏览器请求携带了有效 token（同源代理时由网关鉴权）。
- **SSH 目标机连接失败**：检查 `channel.ssh` 配置（端口/密钥/known_hosts）；`strict_host_check` 开启时首次连接需先建立 known_hosts 记录。

## 14. Kubernetes（Helm）部署

客户有 K8s 时用仓库自带的 chart（`deploy/helm/levee`），现场只需填 `values.yaml`：

```bash
helm lint deploy/helm/levee                                   # 先校验
helm install levee deploy/helm/levee -f your-values.yaml      # 单机（SQLite+PVC）
helm install levee deploy/helm/levee -f your-values.yaml \
  --set mode=cluster --set postgres.dsn='postgres://...?sslmode=require'   # 集群
helm test levee                                               # 校验 /healthz
```

- 两种形态：`mode=single`（SQLite + PVC）与 `mode=cluster`（master 1 副本 + worker N 副本，共享 PG；`--node-id/--node-addr/--node-role` 由 Downward API 注入）。
- 认证、主密码、PG DSN 全部走 Secret（`auth.existingSecret` 可完全接管）；API 探针用网关 `/healthz`（就绪）与 TCP（存活）。同 Pod 另有 `levee web` sidecar（`service.webPort: 8081`），Service 暴露该端口，UI 的就绪/存活探针都请求 `/`，不再只验证 API。
- 边界如实写在模板注释里：**Service 只指向 master 副本**——`WatchChange` 事件总线是进程内的，多副本前置会让订阅者漏事件；内嵌 PG 仅供演示（单副本无 HA），生产用客户既有 PG/RDS；集群 worker 的快照目录默认 emptyDir，需要跨 Pod 重建保留就配 `cluster.snapshotClaimName` 指向共享 RWX 卷。
- 镜像：`ghcr.io/levango7/levee:<版本>`（多架构；默认私有，配 `imagePullSecrets` 或同步到客户镜像库）。

## 15. 交付检查单（上线前逐项核对）

| # | 检查项 | 判据 |
| --- | --- | --- |
| 1 | 认证为**命名令牌或 OIDC**（非单令牌） | 审计报告里每个审批/执行都有可证明的主体；单令牌模式仅限试用（`docs/security-audit.md` 生产准入清单） |
| 2 | gRPC 端口（默认 9090）**不直接暴露** | 网络策略/防火墙只放行 REST（:8080）或全部置于内网；gRPC 原生端口虽已内置限流，但直连仍绕过网关的认证面与可观测层 |
| 3 | `LEVEE_MASTER_PASSWORD` 经 secret 注入 | 环境文件/Secret 0600、不落盘、不进镜像；`install.sh`/Helm 默认即如此 |
| 4 | `levee -c /etc/levee/config.yaml system doctor` 全绿 | config / database / permission_matrix 三项均 OK |
| 5 | 试点演练完成（见 `docs/scenario-cross-region-ops.md` §5） | 逐台切换演练、故意失败走收敛、窗外 plan 被拒、杀 worker 走接管、审计报告可离线阅读 |
| 6 | 备份/恢复演练跑过一次 | `levee backup` → 空库恢复（PG 主路径；破坏性恢复需显式 opt-in）——见 §10 |
| 7 | 升级路径确认 | §11 的滚动升级步骤在测试环境走过一遍；回滚到上一版本已验证 |
| 8 | 审计链校验通过 | `levee audit verify` 全绿（audit 全局链 + 每 run 的 trace 链） |
| 9 | Web UI 可达 | `curl -fsS http://127.0.0.1:8081/` 返回控制台 HTML；`curl -fsS http://127.0.0.1:8080/healthz` 返回 200，不能只验证后端进程存在 |
| 10 | 审计链摘要口令 | **新部署：必须配 `LEVEE_AUDIT_HMAC_KEY`（≥16 字节，secret 注入）**——unkeyed 链只防意外损坏，不防有意改写（任何能写库的人都能重算整条链，见 §5.6）；**存量部署（此前 unkeyed）：不得临时加**——启用即断历史链（存量记录算不出原摘要，验链器还会把它读成"被篡改"），须先按 §5.6 走归档重开链流程 |
| 11 | **授权矩阵已配置**（`permissions.yaml`），或明确接受「仅认证」的受控部署 | `levee authz status` 显示策略生效；未配置时启动 WARN 明说「任何已认证调用者可 apply / 改库存 / 读审计」（pentest F-0，见 `docs/pentest-deep-2026-11.md`） |
| 12 | **TLS 终止**（直连 `--tls-cert/--tls-key`，或前置 ingress/sidecar 终结） | 无 TLS 时 bearer token 明文传输（启动 WARN 点名）；`--insecure` 仅用于隔离实验 |

## 附录：本地覆盖率联合口径（state sqlite+PG）

`internal/state` 的质量门以 **sqlite+PG 联合口径 ≥75%** 计。两条 `-coverprofile` 分别来自两种后端，需按"同一代码块取 max 命中数"合并——用仓内工具 `scripts/merge-cover.ps1`，否则联合口径不可复现。完整命令序列：

```powershell
# 1. 起与 CI 同参数的 PostgreSQL（或复用 CI 环境）
docker run -d --name levee-ci-pg -e POSTGRES_USER=levee -e POSTGRES_PASSWORD=levee-ci `
  -e POSTGRES_DB=levee_test -p 5432:5432 postgres:16-alpine

# 2. sqlite 口径（不设 DSN，PG 用例自动 skip）
go test ./internal/state/... -count=1 -coverprofile=cover_sqlite.out

# 3. PG 口径（同一二进制内 sqlite 用例照常执行）
$env:LEVEE_PG_TEST_DSN = 'postgres://levee:levee-ci@localhost:5432/levee_test?sslmode=disable'
go test ./internal/state/... ./internal/cluster/... -count=1 -coverprofile=cover_pg.out

# 4. 合并出 state 的联合口径并查看总数
powershell -NoProfile -ExecutionPolicy Bypass -Command `
  "& .\scripts\merge-cover.ps1 -ProfilePaths cover_sqlite.out,cover_pg.out `
   -OutFile cover_merged.out -Filter github.com/nexus/levee/internal/state"
go tool cover -func=cover_merged.out | Select-Object -Last 1
```

注意：state 与 cluster 的测试二进制在该库上**并发**执行（`go test` 多包并行是默认行为），state 侧测试助手只截断自己拥有的表，不要截断 `cluster_nodes`/`cluster_locks`。

## 参考

- [cli-reference.md](cli-reference.md) — 全部命令与旗标
- [config.example.yaml](../config.example.yaml) — 完整配置键
- [security-audit.md](security-audit.md) — 安全审计结论
- [CHANGELOG.md](../CHANGELOG.md) — 版本变更记录
