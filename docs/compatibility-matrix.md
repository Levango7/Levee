# 动作兼容矩阵与目标自诊断

本文是 `docs/compatibility-matrix.json`（`levee.compatibility/v1`）的导读。**JSON 是机器判据，本文不是第二份动作清单**；`scripts/test_compatibility_matrix.py` 会逐动作核对 Go `Actions()`、环境等级和真实回放证据。

## 1. 三种不同的「支持」

| 层级 | 含义 | 可以用于生产承诺吗 |
| --- | --- | --- |
| `unit` | 单元/契约测试通过 | 不能直接承诺真实目标兼容 |
| `lab` | 容器/CI 集成或故障场景通过 | 可以说明实验室证据及边界 |
| `real-single` | 真实目标、真实通道、真实单实例回放通过 | 可以说明真实单实例证据，不等于 HA/生产验收 |
| `unverified` | 有实现，但证据不足 | 不可承诺 |
| `unsupported` | 当前实现明确没有该路径 | 必须拒绝，不得写成支持 |

另有两个不同口径：

- `levee capabilities` 的 **live-probe** 是目标当前状态，不是历史验收证书。
- `unknown`（例如 `mysql.replica_switch` 缺真实拓扑）**不计入 supported**。

## 2. 目标自诊断

```sh
levee capabilities --target db01.prod
levee capabilities db01.prod --json
```

命令复用执行链的 inventory、credential resolver 和 `Engine.Dial`，只执行 `which`、`--version`、`--help`、`uname`、`cat /etc/os-release` 和 `test` 等只读命令。输出 `levee.capabilities/v1`：

- `package_manager`：apt/dnf/yum/apk 的实际探测结果；
- `init_system`：systemd/sysvinit 或未探测到；
- `tools`：psql、pg_dump、mysql、pt-online-schema-change 版本；
- `actions`：35 个动作的 `supported/unsupported/unknown + reason`；
- `summary`：三类计数，unknown 不会被算作支持。

命令不支持 `--remote`：它刻意探测本地 inventory 对应的真实通道，避免把远端配置和本机执行环境混为一谈。

## 3. 当前实证入口

- PG schema：`python scripts/replay_pg_schema.py`（PostgreSQL 16.15，REAL_PG_REPLAY + REAL_PG_SET_REPLAY + REAL_PG_PARTITION_REPLAY + REAL_PG_FULL_REPLAY，含 IDENTITY、循环跨表 FK、分区树、行数据与 DML 回滚、就地 undo 约束/序列/所有权子集；`--suite pg-db` 追加 REAL_PG_DB_REPLAY 库级一致性快照；`--suite pg-ha` 追加 REAL_PG_HA_REPLAY 实验室级 HA 接管——primary+standby 流复制双实例、停主促备、升主节点恢复）。
- MySQL schema：`python scripts/replay_mysql_schema.py`（MySQL 8.0.46，捕获→DROP→恢复→定义一致，MYSQL_SCHEMA_REPLAY）。
- MySQL 副本改指向：`python scripts/replay_mysql_replica.py`（MySQL 8.0.46 三节点，真实 relay 排空、GTID 覆盖、凭据/TLS 继承、健康切换与幂等，MYSQL_REPLICA_REPLAY）。
- apk：`python scripts/replay_pg_schema.py --suite pkg-alpine`（tree 安装、重装、升级、删除、重复删除，PKG_APK_REPLAY）。
- 自诊断：`python scripts/replay_pg_schema.py --suite capabilities-alpine`（CAPABILITY_REPLAY）。

这些入口共用一次性 SSH 容器、临时密钥和 strict known_hosts，结束后自动清理。它们证明真实实验环境（MySQL 切换为三容器拓扑），不证明生产多机或故障域。

## 4. 当前必须拒绝的误读

- WinRM 通道存在，不代表 `file/pkg/svc/user/shell` 自动支持 Windows；JSON 中这些动作的 Windows 栏均为 `unsupported`。
- apk 已有真实实现，不再只是注释；探测顺序仍为 apt→dnf→yum→apk。
- PG DDL 与行恢复已有真实单实例证据；plain IDENTITY、表组跨表 FK、纯 DML 的整表基线恢复、混合 DDL+DML 按表恢复、分区树整树恢复、就地 undo（列/索引/约束/拥有序列增删、所有权附着/分离、非空与默认值修改子集、序列选项修改 INCREMENT/MINVALUE/MAXVALUE/CACHE/CYCLE）、库级一致性快照（整库单 pg_dump 一致点、缺失库重建、逐字节校验）、实验室级 HA 接管（REAL_PG_HA_REPLAY：流复制双实例、停主促备、升主节点恢复、只读 standby 拒绝）已覆盖。自定义 IDENTITY 序列选项、约束/所有权重定义、序列 START WITH 改动、列类型改动、列重命名、用户触发器/入向级联副作用仍不在范围；**生产 HA 验收**仍需真实生产 HA 集群、凭据与变更窗口，属外部阻塞（见 `docs/blocked-items.md` D-5 行），本仓不声称已做生产证明。
- MySQL `replica_switch` 已有三容器真实拓扑证据，但只覆盖已提升新主的默认 GTID 通道改指向；自动选主/提升、旧主 fencing、双主防护和生产 HA 仍未验证。
