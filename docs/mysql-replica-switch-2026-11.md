# MySQL GTID 副本改指向（2026-11-29）

| 元信息项 | 内容 |
| --- | --- |
| 动作 | `mysql.replica_switch` |
| 真实证据 | MySQL 8.0.46，A 旧主 / B 候选新主 / C 待切副本，真实 SSH + 私网复制 |
| 入口 | `python scripts/replay_mysql_replica.py` |
| 日志 | `MYSQL_REPLICA_REPLAY PASS` |
| 边界 | 已提升新主的副本改指向，不是自动选主、提升、旧主隔离或生产多机 HA 验收 |

## 1. 前置契约

动作仅支持以下拓扑，任一条件不满足都在 mutation 前拒绝：

- 默认复制通道，`MASTER_AUTO_POSITION=1`，两端 `gtid_mode=ON`；多通道与 file/pos 切换不在本切片。
- 目标保持 `super_read_only=1`，避免切换期间应用侧本地写入；候选与目标的 `server_uuid` 必须不同。
- 候选已由外部流程提升为可写新主：`read_only=0` 且 `super_read_only=0`。LEVEE 不负责选主或执行提升。
- 候选的 `@@GLOBAL.gtid_executed` 必须覆盖目标的完整 `@@GLOBAL.gtid_executed`。目标历史本地 GTID 也在比较范围内，不能借只检查 retrieved set 来掩盖本地分歧。
- 新主沿用现有复制端口。管理客户端凭据由目标机客户端配置提供，并且必须能连接目标和候选；`args.password` 不接受字符串或其他类型的值。

## 2. 执行与幂等

1. 用保留字段名的 `SHOW SLAVE STATUS\G` 读取真实状态，同时兼容 `Source_/Master_` 和 `Replica_/Slave_` 别名。普通标量查询仍使用 `-N -B`，避免把两种输出格式混为一谈。
2. 在任何 STOP 前验证目标、候选可写性、UUID 和 GTID 覆盖。已经健康指向候选时只读返回 `Changed=false`。
3. `STOP SLAVE IO_THREAD`。若 SQL 线程原本停止，先 `START SLAVE SQL_THREAD`；通过 performance_schema 的 `RECEIVED_TRANSACTION_SET` 与 `@@GLOBAL.gtid_executed` 限时等待全部已取事务应用，不能把 `STOP SLAVE` 本身当成 relay 排空。
4. `STOP SLAVE SQL_THREAD`，再次验证候选可写与 GTID 覆盖。
5. 执行 `CHANGE MASTER TO MASTER_HOST=..., MASTER_AUTO_POSITION=1`。刻意不写 `MASTER_USER`、`MASTER_PASSWORD`、端口或 TLS 选项，让 MySQL 保留原值；源码不再硬编码 `rpl_user`。
6. `START SLAVE`，限时核对新源、Auto_Position、IO/SQL 线程和错误码后才返回 `Changed=true`。

排空和启动健康检查各有 30 秒上限。进入 STOP 后的失败不谎称自动回滚成功，错误明确要求先检查 `SHOW SLAVE STATUS`，再决定重试或人工介入。

## 3. 真实回放

启动器创建三个 `mysql:8.0.46` + SSH 容器和专用 Docker 网络，不发布任何 MySQL 端口，仅将 C 的 SSH 绑定到随机 loopback 端口。复制与管理密码在运行时随机生成，通过 stdin 或权限为 0600 的目标客户端配置使用，不写入源码。

测试过程：

1. A 创建账号并复制给 B/C；B/C 是 fresh tmpfs 容器，接入前清除各自初始化 GTID，避免把独立初始化分歧伪装成正常同级副本。
2. C 停止 SQL 线程，A 写入 row 2，形成「已 retrieved、未 executed」的真实 relay backlog；B 已包含 row 2。
3. B 仍只读时调用动作，三次只读请求后拒绝，C 仍指向 A 且 SQL 保持停止。
4. 外部提升 B 并写入仅 B 拥有的 row 3；动作排空 row 2、改指向并启动，最终 C 实际存在 `1,2,3`。row 3 到达同时证明原复制用户、密码和 TLS 选项仍可用。
5. 重复调用只执行四次只读请求并返回 `Changed=false`。
6. 再指向缺少 row 3 的 A，GTID 覆盖检查在任何 mutation 前拒绝，C 继续健康跟随 B。

复制链路使用 TLS。实验使用自签名服务端能力且不验证 CA/主机身份，因此只证明加密传输与选项继承；生产 CA、证书身份和网络故障域仍需独立验收。SSH 使用临时密钥和 strict known_hosts。结束后容器、私网、凭据与临时密钥全部删除。

## 4. 仍未证明

- 自动选主/提升、旧主 fencing、写入切换、双主防护、仲裁与脑裂处理。
- 多源/命名通道、非 GTID、不同源端口、MySQL 5.7 真实回放。
- 切换后全部新业务追平、复制延迟 SLO、跨机器/跨机房故障域与生产 HA。
- LEVEE 控制面共享 RWX、生产多机接管；本实验仅证明数据库副本改指向动作。
