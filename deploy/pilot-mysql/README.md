# MySQL 高危变更试点 fixture

用两个一次性 Docker 容器跑通 LEVEE 的真实 MySQL 链路：

`target import → secret → template → new → plan → 双人 approve → apply → rollback → audit verify/export`

变更内容是为 `demo.orders_legacy` 增加 `rollout_batch` 列，再用 schema snapshot 回滚删除该列。SSH 目标与 MySQL 是两个独立容器，避免把「本机执行 mysql」误当成远程数据库变更验证。

## 前置条件

- Bash、Docker Compose v2、`ssh-keyscan`、Go；
- 本机回环地址的 `3306` 与 `2222` 端口空闲；
- 使用包含本 fixture 的源码构建二进制。旧 RC 不含 CLI snapshot/SSH 接线及回滚连接修复。

先从仓库根目录构建：

```bash
# Linux / macOS
go build -o levee ./cmd/levee

# Windows（Git Bash）
go build -o levee.exe ./cmd/levee
```

也可把 `LEVEE_BIN` 指向已有二进制；相对路径以本目录为基准。

## 一键运行

```bash
cd deploy/pilot-mysql
cp .env.example .env
# 编辑 .env，填入四个仅用于本 demo 的随机值，不要写入真实凭据。
set -a
. ./.env
set +a
./run-demo.sh
```

所需输入：

- `DEMO_DB_ROOT_PASSWORD`：一次性 MySQL root 密码；
- `DEMO_SSH_PASSWORD`：一次性 SSH root 密码；
- `LEVEE_MASTER_PASSWORD`：加密 LEVEE credential store 的主密码；
- `LEVEE_AUDIT_HMAC_KEY`：审计链 HMAC 密钥。

两个 demo 密码必须是十六进制字符串（用 `openssl rand -hex` 分别生成），脚本会拒绝其他字符，以保证 JSON 与容器配置的形状明确。`.env` 已被仓库根 `.gitignore` 排除，不要将其加入提交。

## 通过判据

脚本不只检查命令退出码，还直接查询 MySQL：

```text
after apply: rollout_batch_columns=1 rows=2
after rollback: rollout_batch_columns=0 rows=2
PILOT_MYSQL_DEMO_PASS run_id=...
```

此外必须看到：

- apply 最终状态为 `completed`；
- rollback 最终状态为 `rolled_back`；
- `audit verify` 输出 `Valid: true`；
- `audit export` 输出该 run 的审计记录。

任一状态、列数或行数不符合预期，脚本立即失败，不会打印 PASS。

## 清理与证据

- EXIT trap 始终执行 `docker compose down -v`，删除 demo 容器、网络和数据卷；
- run 状态、快照、模板与审计输出保留在 `DEMO_WORK`（默认 `/tmp/levee-mysql-demo`）；
- 下次运行会重建 `DEMO_WORK`。自定义时必须是绝对路径并以 `/levee-mysql-demo` 结尾，防止误删其他目录；
- 启动失败会打印 db/target 容器日志；MySQL 与 SSH 都必须通过真实就绪探针，进程存在不算就绪。

## 安全与能力边界

- 所有秘密均从环境变量注入；仓库不包含可用密码。`.env` 只能放 disposable demo 凭据。
- SSH host key 校验显式固定为开启，host key 写入 demo 专用 `known_hosts`，不修改操作员全局文件。
- SSH 密码通过 `secret add --value-stdin` 写入 LEVEE，不出现在进程参数中。
- target 容器仅为 SSH channel 演练开启 root 密码登录；两个宿主端口只绑定 `127.0.0.1`，不得把该镜像直接用作生产目标。
- MySQL 认证由 target 内的 `/root/.my.cnf`（0600）提供，密码不进入模块命令行。
- 本 fixture 验证的是 **schema snapshot/undo 保留既有业务行**，不是行级备份或 DROP 全表后的数据恢复。
- `mysql.query` 会拒绝 DROP/TRUNCATE 等破坏性 SQL；不要用本示例暗示这些语句已经获得通用自动回滚能力。
