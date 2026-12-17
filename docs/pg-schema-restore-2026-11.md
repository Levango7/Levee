# PostgreSQL schema 与行恢复切片（2026-11-25 至 2026-11-29）

| 元信息项 | 内容 |
| --- | --- |
| 范围 | `pg.schema_snapshot_ddl`、`pg.schema_snapshot_full`、`pg.schema_snapshot_full_db`、`pg.schema_restore`、`pg.schema_undo`、`pg.schema_undo_apply`、rollback snapshotter 接线 |
| 目标 | 用独立、严格校验的版本化格式恢复整表 DDL/行基线，并证明真实 PostgreSQL 可回放 |
| 实测环境 | PostgreSQL 16.15、真实 SSH channel、一次性隔离容器 |
| 边界 | 整表与整库基线恢复，不是通用 undo 或库级一致性快照；现存表仅允许显式纯 DML 恢复，不含生产 HA 证明 |

## 1. 快照格式

每个受影响表保存一份 JSON，格式为 `levee.pg.schema/v1`：

- `table`：服务端解析后的 `schema.table`，不接受靠 search_path 猜测的恢复目标。
- `ddl`：目标机 `pg_dump --schema-only` 的输出，含表、其拥有的 SERIAL 序列、plain IDENTITY、约束与索引；表组输入保持每个原始 manifest 独立校验，不另造不可校验的合并快照。
- `sha256`：DDL 原文的 SHA-256；任何捕获后漂移都拒绝。

`pg.schema_snapshot` 的 information_schema/pg_catalog 内省报告继续保留作人工证据，**不作为恢复负载**。`pg.schema_snapshot_ddl` 是另一条明确动作，避免破坏既有调用方。

捕获命令使用 `--no-owner --no-privileges --no-tablespaces --no-comments --no-security-labels --quote-all-identifiers`，并设置 `pipefail`，避免 `pg_dump | base64` 把 pg_dump 失败掩盖为空快照。新版 pg_dump 的 `\restrict`/`\unrestrict` 元命令使用固定的非密钥标识 `leveepgschema1`；AST 校验只接受配对且位置合法的这对命令，其他 psql 元命令全部拒绝。目标 pg_dump 不支持 `--restrict-key` 时捕获失败，不降级为未验证文本。

## 2. 恢复前校验

恢复输入先通过 JSON、校验和和 oliphant AST 三层校验，再触达目标：

- JSON 只含格式声明的四个字段，限制 4 MiB，拒绝尾随数据、未知版本和表名不匹配。
- 恰好一条目标表的 `CREATE TABLE`；允许其约束、索引、默认值和 pg_dump 的固定 SET/search_path 保护。
- SERIAL 序列必须由 `ALTER SEQUENCE ... OWNED BY` 证明属于该表；不接受名字前缀猜测。
- 自引用外键可接受；plain IDENTITY（ALWAYS/DEFAULT，含 pg_dump ADD/SET GENERATED）可接受。单表直接恢复不允许跨表外键；表组恢复只接受组内的 ALTER TABLE 形式跨表 FK。继承/typed 表、自定义 IDENTITY 序列选项、DML、DROP、GRANT、跨表对象和其他语句类型拒绝。分区树不在此单表路径混入，走 §9 的专用清单路径。
- schema-only 恢复要求目标关系不存在，`to_regclass` 返回任何现存关系都停止，绝不 DROP 后重建；full 纯 DML 的 `allow_existing` 例外见 §7。

恢复执行后重新运行 pg_dump，要求新定义与快照逐字一致；执行或校验失败都不能记为成功，`Changed=true` 只在真实创建且验证通过时产生。

## 3. snapshotter 生命周期

- `pg.query + strategy: snapshot` 先经 `ReviewPostgres`：DDL 使用 schema-only 负载，纯 INSERT/UPDATE/DELETE 使用 full 负载；混合 DDL+DML 按表同时捕获两种负载（schema 负载驱动就地 undo，full 负载恢复行基线）；DBDDL、影响面不完整或无受影响表仍 fail-closed。
- 每个写目标捕获一份 `__pg_schema__/<schema.table>` 或 `__pg_full__/<schema.table>` 负载；失败捕获会删除新建空记录。
- 自动回滚与手动 RollbackChange 都按 change id 选择最新捕获；多份负载按表名确定性处理。
- 历史空记录、旧内省记录或缺少 `__pg_schema__` 负载的记录，恢复时仍失败，不会重新变成 no-op 成功。

## 4. 明确不支持

- 继承、视图、库级 DDL，以及自定义 IDENTITY 序列选项。表组只覆盖组内 FK，不声称库级一致性；分区树按 §9 整体处理，不拆分到表组。
- schema-only 路径本身不覆盖或修补仍存在的表：`pg.schema_restore` 仅在关系缺失时重建。现存表的列/索引/约束/拥有序列增删、列非空与默认值修改、序列所有权附着/分离、序列选项修改（INCREMENT/MINVALUE/MAXVALUE/CACHE/CYCLE，START WITH 除外）、触发器定义增删由 `pg.schema_undo_apply` 用前后快照生成的逆变换就地回滚（见 §10、§13）；列类型/约束/序列/所有权/触发器**重定义**、触发器函数增删/重定义、序列 START WITH 改动、复合 ALTER、分区改动仍拒绝，必须人工或用显式 rollback steps 处理。**列重命名同样拒绝**：前后快照只存最终列名，无法把「重命名」与「删一列加一同定义列」区分开，逆变换若猜成 DROP+ADD 会销毁被重命名列的数据，故生成器对定义签名相同而列名不同的前后列判为 probable rename 并 fail-closed 拒绝。
- 带用户触发器的 full DML 恢复：触发器函数可写任意关系，其写集不可静态判定，**按表路径**的捕获和恢复执行前均拒绝。入向 CASCADE/SET NULL/SET DEFAULT 副作用不再整表拒绝，而是按传递闭包捕获（见 §7.1）。**整库路径**（§14）通过捕获每一张普通表的 before-image 并在恢复时抑制用户触发器，使带触发器的表也可忠实回滚——这是唯一覆盖触发器写任意关系的安全方式。
- 不支持的形态不是“尽力恢复”，而是捕获/恢复失败并保留人工处理入口。

## 5. 真实回放证据

执行：

```sh
python scripts/replay_pg_schema.py
```

启动器创建一次性 SSH+PostgreSQL 容器，不发布数据库端口，生成临时密钥并使用 strict known_hosts；结束后删除容器与密钥。真实测试完成：

1. 创建含 SERIAL 主键、UNIQUE、自引用外键和二级索引的表。
2. 捕获 2344 字节的版本化快照，DROP TABLE 后恢复成功。
3. 独立目录检查为 `3|3`：主键/自引用外键/唯一约束，以及对应三个索引。
4. 再次恢复因目标已存在而拒绝。
5. 追加重算校验和的 DROP 负载仍在触达服务端前拒绝。

最终日志：`REAL_PG_REPLAY PASS`。这是一项真实单实例功能证据，不是生产集群、HA 接管或行数据一致性证明。

## 6. 2026-11-28 表组扩展：IDENTITY 与循环跨表 FK

`schema_restore` 新增可选 `snapshots`（JSON 数组，元素为原有 manifest 字符串）。单表 `snapshot` 输入及其治理路径不变；snapshotter 只有多份 PG 负载时才自动改用表组。

执行顺序固定为：

1. 解码全部 manifest，验证格式、SHA-256、表名、重复项和全部 SQL；跨表 FK 必须在组内且为独立 ALTER TABLE 语句，内联跨表 FK 和组外引用在触达服务端前拒绝。
2. 用 `COALESCE(to_regclass(...),'')` 检查所有关系均不存在。直接 `NULL || '|' || NULL` 会仍是 NULL，不能用于该检查。
3. 在一个 `BEGIN…COMMIT` 事务内先创建全部基础表/拥有序列/索引/自引用约束，再统一补跨表 FK，因此循环依赖也可恢复。`ON_ERROR_STOP=1` 保证任何语句失败时事务回滚。
4. 逐表重新 `pg_dump`，要求与各自快照逐字一致，全部通过后才 `Changed=true`。

plain IDENTITY 支持 ALWAYS 与 BY DEFAULT，包括 pg_dump 的 ADD/SET GENERATED 形式；自定义 IDENTITY 序列选项仍拒绝。本节仍是 schema-only 范围，行数据见 §7；视图和库级 DDL 不在范围内，分区树见 §9。

同一 `replay_pg_schema.py` 回放新增：IDENTITY + 双向循环 FK 的捕获→同时 DROP 两表→单事务恢复→2 个 PK + 2 个 FK 和 `attidentity=a` 验证→现存组拒绝→真实改写字节并重算校验和的组外 FK 拒绝。最终日志：`REAL_PG_SET_REPLAY PASS`，包含延迟 FK 类型不兼容时两张基础表均回滚为零的验证；容器与临时密钥自动清理。

## 7. 2026-11-29 full 行数据与 DML 恢复

新增 `pg.schema_snapshot_full` 和 `levee.pg.full/v1`。manifest 继续按表独立保存并校验 SHA-256，但内容扩展为 `table + ddl + rows`：DDL 使用既有 schema-only 格式，rows 使用 `pg_dump --data-only --inserts --column-inserts`，其中每个值必须是 AST `AConst`，不接受表达式、函数、子查询、ON CONFLICT、RETURNING 或查询型 INSERT。序列状态只接受 DDL 明确 `OWNED BY` 的 `pg_catalog.setval`。

缺表时在一个事务内执行：基础 DDL（先移除全部自引用和跨表 FK）→ INSERT → setval → 补全部 FK。这样自引用和循环依赖也不受插入顺序影响。每表随后同时重跑 schema-only 与 data-only dump，DDL、行和序列状态必须逐字一致，才返回 `Changed=true`。

纯 DML 的表仍存在时，`allow_existing` 提供显式覆盖语义，但仅在以下条件全部满足时执行：

- 当前 DDL 与基线完全一致，否则在任何 DELETE/DDL 前拒绝；
- 捕获和现存表恢复前都检查用户触发器；入向 CASCADE/SET NULL/SET DEFAULT 外键按传递闭包处理（见 §7.1），NO ACTION/RESTRICT 不在此项拒绝范围内；
- 按 manifest 中的约束名先 drop 全部自引用/跨表 FK，再 DELETE 当前行、INSERT 基线行、setval、补回全部 FK；
- 全部在同一事务内，失败即回滚。关系不存在时仍走原缺表创建路径，不额外 DELETE。

snapshotter 对纯 INSERT/UPDATE/DELETE 自动捕获 full payload 并开启该选项；混合 DDL+DML 按表同时捕获 schema 与 full 负载，恢复时先就地 undo 把 schema 还原到基线，再恢复行基线（full 恢复要求当前 DDL 与基线一致，故顺序不可颠倒）。

### 7.1 2026-12-16 入向级联闭包捕获与恢复

此前 full 捕获把入向 CASCADE/SET NULL/SET DEFAULT 外键整表拒绝，导致父表单表无法回滚。本切片把拒绝降为**传递闭包捕获**：捕获父表时用递归 CTE 沿 `pg_constraint.confrelid` 图展开所有入向级联子表（`ON DELETE/UPDATE CASCADE/SET NULL/SET DEFAULT`），manifest 新增可选字段 `cascade_children`（`omitempty`，旧快照闭包恒空，nil 语义正确，无版本号），每个子表随父表一并捕获。

- **闭包计算**：`WITH RECURSIVE closure` 沿 confrelid 传递展开，`UNION` 去重，自引用排除（`c.oid <> to_regclass(表)`），环与多级链安全终止。每个闭包成员独立校验为普通表（relkind `r`）且无用户触发器，否则整表拒绝——分区成员或带触发器的子表无法被忠实捕获。
- **集合上限**：闭包大小 + 父表本身不得超过 `maxSchemaSnapshotSetSize`（32），超出拒绝。
- **恢复校验**：解码时校验 manifest 的 `cascade_children ⊆ 快照集 targets`（缺成员拒绝，fail-closed）；现存表恢复前对**当前**库重算 live 闭包，要求闭包成员均在快照集内——捕获后新增的级联依赖拒绝，防止父表恢复级联改写快照未捕获的表。
- **恢复机制**：复用多表 set 恢复（`deferredConstraintNames` 丢出向 FK、`BEGIN → DELETE → INSERT → COMMIT` 重加约束校验），字母序即可。
- **snapshotter**：`capturePGFullRows` 递归展开闭包子表并逐表捕获（`out` 去重防自引用/环），恢复端 `restorePGFullPayloads` 收集全部 full 负载一次性 set 恢复。
- **动作面不变**：复用 `pg.schema_snapshot_full`/`pg.schema_restore`，无新动作。
- **仍 fail-closed**：用户触发器（捕获/恢复/闭包成员均拒）、分区成员、闭包超 32、单表恢复级联父表、捕获后新增级联、inline 跨表 FK。

真实回放 `REAL_PG_CASCADE_CLOSURE PASS` 覆盖：多级传递闭包（祖父→父→叶）捕获与整组恢复、自引用级联 FK 排除、双向循环引用去重。

真实回放 `REAL_PG_FULL_REPLAY PASS` 覆盖：两行/NULL/JSONB/bytea/数组/负数、`nextval` 序列状态、跨表与自引用 FK、缺表恢复，以及 UPDATE 后现存表回滚。还验证了合法 NULL 关系修改后约束按名称 drop/delete/insert/re-add，最终 2 PK + 2 FK 和行内容均恢复。真实 ON DELETE CASCADE 闭包捕获与恢复：父表捕获记录传递闭包子表，级联删除后整组恢复使父与子行基线一致；真实 AFTER INSERT 触发器仍在捕获时拒绝。捕获后新增级联依赖的恢复前拒绝由定向单测覆盖。

## 8. 2026-12-12 混合 DDL+DML 恢复

此前 snapshotter 对同一步内既有 DDL 又有 DML 的步骤整体拒绝（「PostgreSQL restore cannot mix DDL and DML」）。本切片把拒绝降为按表捕获：`ReviewPostgres` 分类后，每个受影响表按其被触及的方式捕获负载——纯 DDL 表捕获 schema-only 负载，纯 DML 表捕获 full 负载，混合步骤中同一张表同时捕获 schema 与 full 两份负载（schema 负载驱动就地 undo，full 负载恢复行基线）。

恢复顺序固定为：存在探测 →（全缺表时）schema 组恢复 → schema 负载就地 undo 或整表重建 → full 负载行恢复。顺序不可颠倒：full 恢复的安全守卫要求现存关系的当前 DDL 与基线逐字一致，而混合表在 undo 之前仍处于 after 状态，故行基线必须在 schema 还原之后写入。缺表的混合表先由 schema 负载重建基线表，再由 full 负载写入基线行。

安全边界不变：full 捕获与恢复前的用户触发器检查仍对每张表独立执行，入向级联闭包按 §7.1 传递展开；undo 生成器仍对列类型/约束/序列/分区/重命名 fail-closed，混合步骤中不可逆的 DDL 改动会让整个恢复失败并保留人工处理入口，而不是降级为部分恢复。无新动作面，复用 `pg.schema_snapshot_ddl`/`schema_snapshot_full`/`schema_restore`/`schema_undo_apply`，动作计数不变。混合捕获与「schema 先于行恢复」的顺序由定向单测覆盖。

## 9. 2026-12-12 分区树捕获与恢复

分区此前是恢复路径最大的洞：分区父表被 outright 拒绝，单独恢复一个普通子分区时没有父表可附着。本切片把**整棵分区树**作为一份清单捕获与恢复——父表 `CREATE ... PARTITION BY`、每个子表 `CREATE TABLE`、每个 `ATTACH PARTITION`、约束与索引附着，以及父表上的 `CREATE INDEX ON ONLY`，全部按 pg_dump 自己的规范顺序输出，恢复时单事务整体重放。

- **路由**：`schema_snapshot_ddl` 的 resolve 查询返回 `schema.table|relkind`。`p`（分区父表）走分区路径，`r`（普通表，含叶子分区）走单表路径，其余 relkind（视图、序列、外部表等）拒绝。
- **捕获**：`pg_dump --schema-only ... -t 父表 -t 成员1 ...` 一次调用输出整树，保留 pg_dump 的规范顺序与 `\restrict` 守卫对；成员由 `pg_partition_tree` 枚举（不含父表）。
- **校验边界**：清单提及的每个关系必须是父表、成员或同一脚本内定义的索引；父表恰好一个 `CREATE TABLE ... PARTITION BY`；每个成员恰好一个普通 `CREATE TABLE`；`ATTACH PARTITION` 只把成员连到父表；`ALTER INDEX ... ATTACH PARTITION` 只连脚本自带索引；约束/索引不逸出树。任何越界（含内联跨表外键、继承/typed 表）拒绝。
- **恢复**：存在性探测覆盖父表与全部成员；整树缺失时在一个 `BEGIN…COMMIT` 事务内应用全部 DDL（`ON_ERROR_STOP=1` 保证失败整体回滚），随后重新 `pg_dump` 整树并逐字节比对。树已存在时拒绝，绝不覆盖。
- **表组中的分区树**：集合恢复把分区树作为整体应用（跳过 base/deferred 拆分），存在性探测与逐表校验同样覆盖父表与全部成员。
- **仍拒绝**：`schema_snapshot_full` 对分区父表 fail-closed（行基线语义不覆盖分区树）；就地 undo 生成器对分区表保持 fail-closed（分区树的恢复走整树重放，不做列级逆变换）。
- **动作面不变**：复用 `pg.schema_snapshot_ddl`/`schema_restore`，无新动作，计数不变。

真实回放 `REAL_PG_PARTITION_REPLAY PASS` 覆盖：建 `events`（父表）+ `events_2026`/`events_2027`（范围分区）树，含主键与父表分区索引；捕获后 DROP 整树，单事务恢复后目录断言 `3|3|1`（分区树关系数 3、PK 约束 3、父表 `events_at_idx` 索引 1）；现存树恢复被拒绝；向树外附着分区的篡改清单在触达服务端前拒绝。容器与临时密钥自动清理。

## 10. 2026-12-12 就地 undo 子集扩展：约束、拥有序列与所有权

此前 `pg.schema_undo` 的逆变换只覆盖列/索引增删与非空、默认值修改；任何**具名约束、SERIAL 序列或序列所有权**出现的前后快照都会被整体拒绝——而真实 pg_dump 输出恰恰总是包含这些（命名 PK/UNIQUE/FK 以独立 `ALTER TABLE ONLY ... ADD CONSTRAINT` 出现，CHECK 约束内联在 `CREATE TABLE` 体内，SERIAL 默认值拆成独立 `ALTER COLUMN SET DEFAULT`，拥有序列拆成 `CREATE SEQUENCE` + `ALTER SEQUENCE ... OWNED BY`）。也就是说生成器此前对一切真实快照都 fail-closed，就地 undo 形同虚设。本切片把这些形态纳入可逆子集。

- **新增可逆形态**：约束增删（`ALTER TABLE ONLY t ADD CONSTRAINT name ...`，含内联 CHECK 的等价合成）、索引增删、拥有序列增删、所有权附着/分离（`ALTER SEQUENCE s OWNED BY t.c` / `OWNED BY NONE`）、SERIAL 列增删（列、其拥有序列、所有权附着与 `SET DEFAULT` 整体成组处理）、序列选项修改（前后 `CREATE SEQUENCE` 同名但 INCREMENT BY/MINVALUE/MAXVALUE/CACHE/CYCLE 文本不同时，按固定顺序合成单条 `ALTER SEQUENCE s <before 子句>`，只还元数据不动当前值）。
- **依赖顺序**：移除按 DROP CONSTRAINT → DROP INDEX → DROP COLUMN → DROP SEQUENCE → 共享列就地回退；重建按 CREATE SEQUENCE（含选项恢复）→ ADD COLUMN → ADD CONSTRAINT → CREATE INDEX → SET DEFAULT 重附 → OWNED BY 重附/分离。**DROP COLUMN 级联带走其拥有序列**：序列归属一个仅出现在 after 的列时不再单独 `DROP SEQUENCE`（否则应用时序列已不存在而失败），同理其 `SET DEFAULT` 与所有权分离也一并省略。
- **仍 fail-closed**：约束/索引/所有权的**重定义**（同名但定义文本变化）、序列 **START WITH 改动**（快照记录起始值而非当前位置，逆变换无法还原漂移）、序列选项前后一显一隐（另一方是引擎默认值，生成器无法重构）、不可读的序列选项、列类型或列级其他约束变化、复合 `ALTER TABLE`、多 `CREATE TABLE`、树外关系、OWNED BY 重指向、分区表、表级改动、一切未命名形态，以及 probable rename（定义签名相同而列名不同）。
- **动作面不变**：复用 `pg.schema_undo`/`pg.schema_undo_apply`；`schema_undo_apply` 只执行生成器输出，不接受作者自带 SQL。

真实回放（同一 `replay_pg_schema.py`，`TestRealPostgresSchemaReplay` 内新增就地 undo 段）覆盖：建 `public.undo_users (id serial PRIMARY KEY, email text NOT NULL UNIQUE)` → 捕获 before → 变更加列 `age`、具名 CHECK `undo_users_age_check`、SERIAL 列 `nickname` → 捕获 after → `schema_undo` 断言逆变换含 `DROP CONSTRAINT undo_users_age_check`、`DROP COLUMN age`、`DROP COLUMN nickname` 且**不含**对级联序列的 `DROP SEQUENCE` → `schema_undo_apply` 应用 → 目录断言 `2|2|1`（列回到 id+email、PK+UNIQUE 约束、仅剩拥有的 id 序列）。最终日志 `REAL_PG_REPLAY` / `REAL_PG_SET_REPLAY` / `REAL_PG_PARTITION_REPLAY` / `REAL_PG_FULL_REPLAY` 全 PASS；容器与临时密钥自动清理。

## 11. 2026-12-13 库级一致性快照与恢复

此前每个恢复面都是**表级**的：`schema_snapshot_ddl` 按表捕获，分区树按树捕获。涉及多表、多 schema 的变更没有单一一致基准——N 次顺序 pg_dump 之间一个并发写入就能把基线撕裂。本切片补上**真库级**恢复面：一次 `pg_dump` 运行本身就是一个单事务一致点，整库所有表、序列、索引、schema 的定义在一份清单里。

- **新动作对**：`pg.schema_snapshot_db`（捕获连接库的整体 schema，`args.database` 缺省时连上即用当前库）与 `pg.schema_restore_db`（仅在目标库**不存在**时重建）。
- **清单格式**：`levee.pg.db/v1`，`{format, database, ddl, sha256}`，SHA-256 校验和、16 MiB 上限、`DisallowUnknownFields` 严格解码；`pg_dump --schema-only --no-owner --no-privileges --no-tablespaces --no-comments --no-security-labels --quote-all-identifiers --restrict-key=leveepgschema1` 一次运行捕获，base64 上线。
- **恢复流程**：存在性探测（`pg_database`，连接维护库 `postgres`，绝不连目标库）→ `CREATE DATABASE` 单条 autocommit 语句（CREATE DATABASE 不能在事务块内运行）→ 清单 DDL 包在 `BEGIN;…COMMIT;` 单事务内应用 → 重新 `pg_dump` 整库并**逐字节比对**。库已存在时拒绝，绝不覆盖；`DROP DATABASE` 不可逆，SR-06 保持 fail-closed。
- **校验边界**：整库 AST 白名单只接受 pg_dump 为「纯表/序列/索引/schema 库」产出的形态——`CREATE TABLE`（拒绝分区/继承/typed 表与 IDENTITY 列）、`CREATE SEQUENCE`、`CREATE INDEX`、`CREATE SCHEMA`、`ALTER TABLE ADD CONSTRAINT`、`ALTER COLUMN SET DEFAULT`、`ALTER SEQUENCE OWNED BY`，以及 pg_dump 的 SET 守卫与 `set_config('search_path', '', false)` SELECT。函数、触发器、扩展、类型、视图、策略、角色、库级 DDL 全部拒绝，不猜。
- **安全边界**：与表级路径相同——凭证不上命令行（拒绝 `password` 参数）、SQL 只经 base64 管道、篡改清单在离线校验阶段被拒（限制对守卫 + AST 白名单双重把关）。
- **snapshotter 不变**：工作流级快照继续拒绝库级 DDL（`KindDBDDL`），库级恢复只走这对显式动作，不接自动捕获。
- **动作计数**：32 → 34（`probe.go` 把两个新动作归入 pg_dump 支持组）。

真实回放（`scripts/replay_pg_schema.py --suite pg-db`，`TestRealPostgresDatabaseReplay`）覆盖：建 `app` schema + 拥有序列 + 表 + PK + 二级索引 + `public.standalone` 表 → `schema_snapshot_db` 捕获 2276 字节证据 → `DROP DATABASE levee_db_test` → `schema_restore_db` 重建 → 目录断言 `4|1|1`（app 内序列/表/PK 索引/二级索引、PK 约束、standalone 表）→ 现存库拒绝 → 限制对内走私 `DROP DATABASE` 的篡改清单在触达服务端前被拒。最终日志 `REAL_PG_DB_REPLAY PASS`；容器与临时密钥自动清理。

## 12. 2026-12-13 实验室级 HA 接管回放

此前所有回放证据都是**单实例**的（§10 明示「不是生产集群、HA 接管或行数据一致性证明」）。本切片补上**实验室级 HA 接管**证据：一次性容器内起 primary + standby 双实例流复制（primary 占 5432、standby 占 5433，无编排/云依赖），`scripts/replay_pg_schema.py --suite pg-ha` 驱动 `TestRealPostgresHAReplay`。

- **拓扑搭建**：`replay-start-ha` 启动 primary（`docker-entrypoint.sh postgres`）→ 建 `ha_replica REPLICATION LOGIN` 与物理复制槽 `ha_standby_slot` → `pg_basebackup -X stream -R` 生成 standby 数据目录 → `port=5433` + `standby.signal` → 启动 standby。sshd 供 levee 的 SSH channel 连接。
- **覆盖**：双节点存活断言（primary `pg_is_in_recovery()=f`、standby `=t`）→ primary 上 `CREATE DATABASE levee_ha_test` + `app` schema/拥有序列/表/PK/二级索引/`public.standalone` → `schema_snapshot_db` 捕获 → `DROP DATABASE` 流式复制到 standby（等待目录消失）→ **只读 standby 拒绝恢复**（探测通过但 `CREATE DATABASE` 报 read-only，不会误记成功）→ 模拟故障（`pg_ctl stop` primary、`pg_ctl promote` standby）→ 在**升主后的节点**上 `schema_restore_db` 重建 → 重新整库 dump 逐字节比对（恢复动作内部）→ 目录断言 `4|1|1` → 现存库拒绝。
- **动作面不变**：复用 `pg.schema_snapshot_db`/`pg.schema_restore_db`，无新动作，计数不变。
- **边界**：这是**实验室级** HA 接管证明，不是生产 HA 验收——生产级验收仍需真实生产 HA 集群、凭据与变更窗口（见 `docs/blocked-items.md` D-5 行），本仓不声称已做生产证明。生产验收的执行口径见 `docs/production-ha-acceptance.md`。

真实回放最终日志 `REAL_PG_HA_REPLAY PASS`；容器与临时密钥自动清理。

## 13. 2026-12-13 就地 undo 子集扩展：触发器定义

此前 `pg.schema_undo` 对快照中出现的 `CREATE TRIGGER`/`CREATE FUNCTION` 整体拒绝（「statement outside the safe undo subset」），而真实 pg_dump 为带触发器的表产出的 schema 必然包含触发器定义——就地 undo 对这类表形同虚设。本切片把**触发器定义增删**纳入可逆子集。

- **新增可逆形态**：触发器定义增删（`CREATE TRIGGER name ... EXECUTE FUNCTION/PROCEDURE`）。after 新增的触发器生成 `DROP TRIGGER name ON table;`；before 存在而 after 缺失的触发器用 before 的 `CREATE TRIGGER` 原文重建。
- **触发器函数不入生成器**：生成器**绝不**输出 `CREATE/DROP FUNCTION`（函数体的签名推导与搜索路径语义脆弱，猜一次就可能静默错绑）。重建触发器时要求其执行函数在 after 快照中**存在且定义与 before 逐字一致**；函数被改动、被删除、或 before 快照未记录该函数时，生成器 fail-closed 拒绝并指明需要人工处理。函数定义本身的变化同样不逆变换。
- **依赖顺序**：移除时触发器最先 `DROP TRIGGER`（在任何改变其触发表的语句之前）；重建时触发器最后 `CREATE TRIGGER`（表已回到 before 形态之后），函数保持不动。
- **仍 fail-closed**：触发器**重定义**（同名但定义文本变化）、约束触发器（`IsConstraint`，外键内部触发器）、未命名触发器、函数增删/重定义，以及既有全部拒绝形态（列/约束/索引/所有权重定义、序列 START WITH 改动、列类型变化、分区、表级改动、probable rename 等）。
- **动作面不变**：复用 `pg.schema_undo`/`pg.schema_undo_apply`，无新动作，计数不变；`schema_undo_apply` 仍只执行生成器输出，不接受作者自带 SQL。full DML 恢复的用户触发器/入向级联拒绝（§4、§7）与本切片独立，不受影响。

定向单测覆盖：触发器新增→DROP、触发器删除→重建（函数同定义存在）、触发器重定义→拒绝、函数被删除→拒绝重建、函数被改动→拒绝重建、约束触发器→拒绝、未命名触发器→拒绝、DROP TRIGGER 先于 DROP CONSTRAINT、CREATE TRIGGER 后于表重建、函数名解析（`FUNCTION`/`PROCEDURE`、带/不带 schema、缺参数形态）、触发器无变化→空输出、`schema_undo` 动作纯计算。

## 14. 2026-12-18 整库 full-DML 基线：带用户触发器的表

按表路径对带用户触发器的表 fail-closed（§4），因为触发器函数可写任意关系且该写集不可静态判定。但整库场景下唯一忠实的方式不是拒绝，而是**捕获每一张普通表的 before-image 并在恢复时把全部关系一次性回到基线**——这样任何触发器写入的关系本身也在恢复集内。本切片补上这条整库路径。

- **新动作**：`pg.schema_snapshot_full_db`（捕获连接库的**全部普通表**为一份整库 full-DML 基线）。`pg.schema_restore` 通过 `snapshot` 参数接收整库包装清单（`levee.pg.fulldb/v1`），无需新恢复动作。
- **包装格式**：`levee.pg.fulldb/v1`，`{format, database, tables[], sha256}`，`tables[]` 的每个元素是一张表的 `levee.pg.full/v1` manifest 原文（逐表独立校验），`sha256` 覆盖 newline 连接的表清单。64 MiB 上限，`DisallowUnknownFields` 严格解码。
- **捕获守卫**：拒绝 `password` 参数；解析当前库名并校验标识符；库内存在**分区表**则整库拒绝（分区树归 §9 专用清单路径）；普通表数为 0 或超过 `maxDbFullSetSize`（256）拒绝；逐表 `pg_dump --schema-only` + `--data-only` 捕获并复用 full manifest 编码。**不**做用户触发器检查——这正是本路径存在的目的。
- **恢复守卫**：解析当前库名、包装清单严格解码（离线，SHA-256 + 成员均为 full manifest）；覆盖率校验要求包装清单覆盖**当前库每一张普通表**——捕获后新建的表不在基线内，触发器可能已写入它，故拒绝而非静默跳过。恢复走共享的多表 set 恢复（`maxDbFullSetSize` 上限、deferredConstraintNames 丢出向 FK、`BEGIN → DELETE → INSERT → COMMIT` 重加约束、字母序）。
- **触发器抑制**：恢复脚本在单次 psql 运行内以 `SET session_replication_role = replica;` 开头、`SET session_replication_role = origin;` 结尾（pg_dump 恢复惯例），使 AFTER 触发器在基线重放期间不触发；会话级设置只作用于本事务，失败即回滚且会话关闭，不留下持久改动。**仅整库路径**启用；按表路径与级联闭包路径维持原拒绝行为。
- **动作计数**：34 → 35（`probe.go` 把 `pg.schema_snapshot_full_db` 归入 pg_dump 支持组）。

真实回放（`scripts/replay_pg_schema.py --suite pg-fulldb`，`TestRealPostgresFullDbReplay`）覆盖：分区表存在时整库捕获拒绝；建 3 张表（含 `fulldb_main` 的 AFTER INSERT 触发器写入 `fulldb_audit`），按表 `schema_snapshot_full` 仍拒绝触发器表而 `schema_snapshot_full_db` 成功捕获 3 张表；DML（INSERT+UPDATE）真实触发触发器（audit 计数 3）；`schema_restore`（`snapshot` + `allow_existing`）把全部表回到基线 `2|2|other`（`fulldb_audit` 回到捕获时的 2 行基线，变异阶段触发写入的第 3 行被移除）；捕获后新建 `fulldb_late` → 覆盖率拒绝；重算校验和的篡改包装清单在离线校验阶段拒绝（仅数据库名解析一次只读查询触达服务端，零变更）。最终日志 `REAL_PG_FULLDB_REPLAY PASS`；容器与临时密钥自动清理。
