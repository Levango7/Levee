# AI 提案投递 mTLS 证书签发与轮换 Runbook

适用范围：OpsMesh 向 LEVEE 投递 AI 提案（`POST /api/v1/ai-change/proposals`）时使用的
服务身份证书。目标读者是平台/安全运维人员，不是 LEVEE 的最终用户。

> 本文只覆盖 AI proposal intake。LEVEE 的非 intake REST 与 gRPC 仍需 Bearer token；
> 客户端证书是**补充身份**，不是免 token 部署的替代。`--insecure` 下的 cert-only
> 形态只允许在隔离实验环境使用。

## 1. 身份契约

- 客户端证书必须包含**恰好一条** URI SAN：
  `spiffe://<trust-domain>/tenant/<tenant-id>/service/opsmesh`
- `<trust-domain>` 必须与 LEVEE 的 `--http-client-trust-domain` 完全一致（默认 `levee`）。
- `<tenant-id>` 语法与租户注册表一致：`^[a-z0-9][a-z0-9-]{1,62}[a-z0-9]$`。
- 租户以证书 claim 为准；请求头 `X-Tenant-ID` 只做一致性校验，不一致返回 403。
- 单租户模式（`tenant.enabled=false`）下，证书租户必须是 `default`，否则 403。
- 无证书、坏 claim、跨信任域、多租户、非法租户、错误 service 一律 403，不会回落到
  Bearer/demo 路径。
- 服务名固定为 `opsmesh`。不要给同一张证书签多个 service 或多个 tenant。

## 2. 材料清单

| 材料 | 持有方 | 用途 |
|---|---|---|
| `levee-server.pem` / `levee-server.key` | LEVEE | REST gateway 的 HTTPS 服务端证书 |
| `client-ca.pem`（可含多张根/中间证书） | LEVEE | `--http-client-ca`，校验 OpsMesh 客户端证书 |
| `opsmesh-client.pem` / `opsmesh-client.key` | OpsMesh | `--aiops-levee-tls-cert/key` |
| `server-ca.pem` | OpsMesh | `--aiops-levee-tls-ca`，校验 LEVEE 服务端证书；空=系统根 |

生产环境建议客户端 CA 与服务端 CA 分离。实验室可以共用一张 CA，但不要把实验室
私钥或证书带进生产。

私钥要求：`0600`、按环境/租户隔离、不进镜像/仓库/日志；密钥只从文件或密钥服务
读取。证书建议有效期 ≤ 90 天，使用 ECDSA P-256 或 RSA ≥ 3072。

## 3. 生产签发

由组织 PKI 签发。CSR 必须把 SAN 写进请求，不能只在 CN 里写租户：

```bash
TENANT=default
TRUST_DOMAIN=levee

openssl req -new -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes \
  -keyout opsmesh-client.key -out opsmesh-client.csr \
  -subj "/CN=opsmesh-${TENANT}" \
  -addext "subjectAltName=URI:spiffe://${TRUST_DOMAIN}/tenant/${TENANT}/service/opsmesh" \
  -addext "extendedKeyUsage=clientAuth" \
  -addext "keyUsage=critical,digitalSignature"
```

PKI 签回证书时必须保留 CSR 的 SAN 与 EKU。若用 `openssl x509 -req`，加
`-copy_extensions copy`（OpenSSL 3）或显式 extfile；签完用第 5 节命令复核 SAN。
不要把 CA 私钥放在 LEVEE 或 OpsMesh 主机上。

服务端证书使用独立 CSR，SAN 至少包含客户端实际连接的 DNS 名（或 IP），EKU 为
`serverAuth`；不要把客户端证书复用为服务端证书。

生产建议使用两级 CA：root 私钥离线保存，由 online intermediate 签发叶证书。
LEVEE 的 `--http-client-ca` 只放 root，不放 intermediate；服务端 `--tls-cert` 文件
必须是 `leaf + intermediate` 的完整链，OpsMesh 客户端证书文件同理。这样轮换
intermediate 时不需要改 LEVEE 的信任锚，root 轮换才走 bundle 重叠窗口（见第 6 节）。

## 4. 配置

LEVEE：

```bash
levee serve \
  --http-addr 0.0.0.0:8443 \
  --tls-cert /etc/levee/tls/levee-server.pem \
  --tls-key  /etc/levee/tls/levee-server.key \
  --http-client-ca /etc/levee/tls/client-ca.pem \
  --http-client-trust-domain levee
```

启动日志应出现 `REST gateway listening ... scheme=https`。若只配了 `--tls-cert`
而没有 `--http-client-ca`，gateway 仍是明文，启动会 WARN。

OpsMesh：

```bash
opsmesh serve \
  --aiops-levee-endpoint https://levee.example:8443 \
  --aiops-levee-tls-cert /etc/opsmesh/levee/opsmesh-client.pem \
  --aiops-levee-tls-key  /etc/opsmesh/levee/opsmesh-client.key \
  --aiops-levee-tls-ca   /etc/opsmesh/levee/server-ca.pem
```

对应环境变量：`OPSMESH_AIOPS_LEVEE_TLS_CERT` / `OPSMESH_AIOPS_LEVEE_TLS_KEY` /
`OPSMESH_AIOPS_LEVEE_TLS_CA`。证书模式可不再设置
`OPSMESH_AIOPS_LEVEE_API_TOKEN`；生产环境配置 token 或证书时，endpoint 必须是
`https://`。证书与私钥必须成对出现，否则启动失败。

## 5. 联调验证

```bash
# SAN / EKU / 有效期
openssl x509 -in opsmesh-client.pem -noout -dates -text \
  | grep -A2 "Subject Alternative Name"

# 证书链
openssl verify -CAfile client-ca.pem opsmesh-client.pem

# 真实 TLS 握手（不发送业务请求）
openssl s_client -connect levee.example:8443 -servername levee.example \
  -cert opsmesh-client.pem -key opsmesh-client.key \
  -CAfile server-ca.pem </dev/null
# 期望: Verify return code: 0 (ok)

# intake 请求（payload 按实际 Proposal；不要回显 token）
curl -sS --cert opsmesh-client.pem --key opsmesh-client.key \
  --cacert server-ca.pem \
  -H 'Content-Type: application/json' \
  -H "X-Tenant-ID: ${TENANT}" \
  --data @proposal.json \
  https://levee.example:8443/api/v1/ai-change/proposals
```

启动预检：LEVEE 在加载服务端证书、OpsMesh 在加载客户端证书时会解析 leaf；已过期
直接启动失败，剩余有效期不足 30 天会 WARN（含 `not_after` 与剩余天数）。服务端证书
可通过 `--tls-reload-interval` 热加载；未开启时按第 6 节轮换并重启。客户端证书仍需
重启 OpsMesh。LEVEE 同时在 `/metrics` 暴露
`levee_tls_cert_expiry_timestamp_seconds`（当前服务端证书的 NotAfter Unix 秒，0=未加载
TLS），用于到期告警。

负例验收：

- 同证书 + `X-Tenant-ID: other` → 403；
- 不带证书且不带 Bearer → 401/403；带 Bearer 时仍可按 Bearer 路径通过（证书只是补充身份）；
- 换一张 trust domain 不同的证书 → 403；
- 单租户模式下用非 `default` 租户证书 → 403。

## 6. 轮换

服务端证书可在 `--tls-reload-interval > 0` 时热加载（原子替换，加载失败保留旧证书）；
客户端证书与客户端 CA 仍需要重启对应进程。按以下顺序做，避免中断：

### 6.1 客户端证书（OpsMesh）

1. 用同一 SAN 签发新证书/私钥（不要改 tenant 或 service）。
2. 把新文件部署到 OpsMesh 主机，`0600`，更新配置并重启 OpsMesh。
3. 验证一次真实 Proposal 投递 / acceptance 读取。
4. 观察 outbox 无连续失败后，删除旧私钥；旧证书可保留到过期以便回滚。
5. LEVEE 不需要改配置：同一客户端 CA 仍信任新证书。

### 6.2 服务端证书（LEVEE）

1. 用同一 DNS SAN 签发新服务端证书。
2. 若 `--tls-reload-interval > 0`：把新证书/私钥原子替换到 `--tls-cert/--tls-key`
   路径，等待一个轮询周期，确认 `levee_tls_cert_expiry_timestamp_seconds` 已变为
   新证书的 NotAfter；不需要重启 LEVEE。加载失败会保留旧证书并打 WARN。
3. 若签发新证书的 CA 变了：先让 OpsMesh 的 `--aiops-levee-tls-ca` 信任新旧
   CA（bundle；该配置变更仍需重启 OpsMesh），再替换服务端证书；顺序反过来会
   让客户端在轮换窗口内校验失败。
4. 若未开启热加载：更新 `--tls-cert/--tls-key` 并重启 LEVEE。
5. 跑第 5 节握手与一次投递验证。

### 6.3 客户端 CA 轮换

`--http-client-ca` 是 PEM bundle，可同时包含旧、新 CA：

1. 生成新 CA，签发新客户端证书。
2. 把 `旧CA + 新CA` 拼成一个 bundle，更新 LEVEE 的 `--http-client-ca`。若
   `--tls-reload-interval > 0`，原子替换文件并等待一个轮询周期；否则重启 LEVEE。
3. 逐个环境/租户换发客户端证书并验证投递。
4. 全部切换后，把 bundle 收敛为只剩新 CA；热加载开启时同样无需重启，否则再次重启。
5. 删除旧 CA 私钥与旧客户端证书。

### 6.4 服务端 CA 轮换

与 6.3 同理：先让 OpsMesh 的 `--aiops-levee-tls-ca` 信任新服务器 CA（bundle；该
变更仍需重启 OpsMesh），再替换 LEVEE 服务端证书（`--tls-reload-interval > 0` 时
无需重启 LEVEE），最后移除旧 CA。顺序反过来会让客户端在轮换窗口内校验失败。

## 7. 撤销与失效

当前直连监听器**不支持 CRL/OCSP**，也没有按单张叶子证书撤销的入口。实际可用的
失效手段只有：

- 短期证书（≤ 90 天）自然过期；
- 轮换客户端 CA，并在 LEVEE 的 `--http-client-ca` 中移除旧 CA；
- 紧急情况：停止 intake（撤掉端点/网络策略）、禁用对应租户，或让 LEVEE 回退到
  只接受 Bearer 的部署；
- 私钥疑似泄露：按 6.3 立即轮换 CA 与全部客户端证书，不要只换单张证书后继续信任
  旧 CA。

如果合规要求按单证书撤销，需要在 LEVEE 前面加支持 CRL/OCSP 的反向代理，或为每个
租户使用独立中间 CA；这不属于当前版本能力。

## 8. 失败对照

| 现象 | 可能原因 | 处理 |
|---|---|---|
| 握手失败 `certificate verify failed` | OpsMesh 不信任服务端 CA | 更新 `--aiops-levee-tls-ca` |
| 握手成功，intake 403 | SAN/trust domain/tenant 不匹配，或单租户越权 | 用第 5 节命令核对 SAN 与配置 |
| 不带证书仍能访问非 intake API | 这是设计：非 intake 走 Bearer | 不要把 cert-only 当全局认证 |
| 启动失败 `--http-client-ca requires --tls-cert and --tls-key` | 缺少服务端证书 | 补 `--tls-cert/--tls-key` |
| 启动 WARN `REST gateway is plaintext...` | 只配了服务端证书，没配客户端 CA | 补 `--http-client-ca` 或接受明文（仅隔离环境） |

## 9. 已知边界

- 证书签发与 CA 轮换仍未自动化；本 runbook 是人工流程。
- 服务端证书与 LEVEE 的 `--http-client-ca` bundle 可轮询热加载，必须显式设置
  `--tls-reload-interval > 0`；OpsMesh 客户端证书/CA 变更仍需重启 OpsMesh。
- 无 CRL/OCSP；撤销依赖短期证书 + CA 轮换。
- 实验室脚本 `scripts/mtls/gen-lab-certs.sh` 只生成自签名 CA 与 30 天测试证书，
  不得用于生产。
- 非 intake REST 与 gRPC 仍需 Bearer token；证书不会替代它们。

## 10. 活进程轮换演练

### 10.1 独立 CA 轮换（旧 CA → 旧+新 → 新 CA）

`scripts/drill/mtls_rotation_lab.py`（workflow `mtls-rotation-lab`）用 OpenSSL 生成
一个服务端 root CA 与两个独立客户端 CA，启动真实 `levee serve`（HTTPS +
`VerifyClientCertIfGiven`），验证：

1. 初始只信任旧客户端 CA：旧客户端证书 200，新证书拒绝；
2. `--http-client-ca` 切到旧+新 bundle：两张证书都 200；
3. 收敛为只信任新 CA：旧证书拒绝，新证书 200；
4. 原子替换 `--tls-cert/--tls-key`：同一监听器下一次握手的 serial 改变，
   `/healthz` 仍 200。

脚本只把脱敏回执写入 `evidence/mtls-rotation-live.json`，私钥留在临时目录。

### 10.2 两级 CA staging 形态（root → intermediate → leaf）

`scripts/drill/ca_staging_rotation_lab.py`（同一 workflow）模拟生产 PKI 的两级
结构：离线 root A 签发 intermediate A，intermediate A 同时签发 LEVEE 服务端叶
与 OpsMesh 客户端叶；服务端与客户端都提交 `leaf + intermediate` 链，LEVEE 的
`--http-client-ca` 只放 root A。验证：

1. baseline：root A 信任链上的旧客户端 200，root B 链上的新客户端拒绝；
2. intermediate 轮换：root A 不变，intermediate B 签发的新客户端无需改
   `--http-client-ca` 即 200，旧客户端仍 200；服务端链切到 B 后 serial 改变；
3. root 轮换：root B + intermediate C 引入，bundle 走 A → A+B → B；重叠窗口内
   旧、新客户端都 200；收敛到 B 后旧客户端拒绝、新客户端 200，服务端链切到 C
   后 `/healthz` 仍 200；
4. 每个阶段都发送真实 `/healthz` 请求，不以裸握手成功代替客户端证书被接受
   （TLS 1.3 的 client-auth alert 可能晚于客户端认为的握手完成）。

回执写入 `evidence/ca-hierarchy-rotation.json`，只含阶段、serial 与判定，不含
私钥或证书 PEM。该演练证明的是**轮换机制与顺序**；生产仍需使用组织 PKI 签发的
真实证书，并在 staging 环境按第 6 节复跑。

两个脚本都只使用实验室 CA，不是生产 CA；生产轮换仍需按第 6 节在真实 CA 环境复跑。

## 11. 参考

- `docs/cli-reference.md` 的 `--http-client-ca` / `--http-client-trust-domain`
- `docs/adr/ADR-010-ai-change-cross-product-contract.md` §认证
- `internal/grpc/mtls_identity.go` 与 `internal/grpc/mtls_handshake_test.go`
- OpsMesh `docs/api-reference.md` 的 LEVEE TLS 配置段
