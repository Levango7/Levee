# SQL 审核反例语料（Counterexamples）

| 元信息项 | 内容 |
| --- | --- |
| 文档标题 | SQL 审核反例语料（Counterexamples） |
| 文档类型 | 测试语料 / 已知边界与产品决定登记 |
| 日期 | 2026-12-22 |
| 语料 | `internal/sqlreview/testdata/counterexamples.json` |
| 回放 | `go test ./internal/sqlreview -run 'TestCounterexampleCorpus|TestCounterexamplePGCTEDMLImpact' -v` |
| 范围 | MySQL `sqlreview.Review`、PostgreSQL `sqlreview.ReviewPostgres` |

## 1. 为什么有这页

`review_test.go` 已经证明「每条规则都能响」，`testbed_test.go` 已经证明「每条规则的近邻不误报」。
两者都是**按规则想出来的**用例。反例语料从相反方向来：**一句现实中会出现的 SQL，门禁给出的后果是不是错的**
（该 fail 的只 warn/pass，或该放行的被误伤）。

第一批种子来自公开的数据库语义与 SQL 审核实践（MySQL 真值转换、`SET` 赋值语法、PostgreSQL
数据修改 CTE），**不是**从客户事故库或上游 issue 挖出来的真实语句。2026-12-21 第二批加入 4 条
公开真实 SQL：Spring PetClinic 的 `db/mysql/schema.sql` / `data.sql`（Apache-2.0）；第三批加入
4 条 MIT 许可的 Flyway migration（`ddubson/springboot-flyway-strategy`），每条 `why` 都写了
来源。2026-12-21 第四批加入 4 条从公开上游 issue / PR 报告取出的真实事故 SQL（Sails #5454、
golang-migrate #864、Mattermost #23036、Twenty #13718），每条 `why` 均带来源 URL。仍需继续接入
更多真实 migration / 上游 issue 样本。

## 2. 这轮抓到的七个洞（均已修复）

### M-1 MySQL `WHERE 1` / `!0` / `IS NULL OR IS NOT NULL` 不是 fail

- 反例：`DELETE FROM t WHERE 1`、`UPDATE t SET a=1 WHERE 1`、`DELETE FROM t WHERE !0`、
  `DELETE FROM t WHERE id IS NOT NULL OR id IS NULL`。
- 修复前：`WHERE 1` 只触发 SR-14（有 WHERE 但没 LIMIT，warn）——**整表删除没有 fail**。
- 修复：`isTautology` 现在把「非零数值字面量」（MySQL 真值语境下为 TRUE）、`!0`、以及
  同一表达式的 `IS NULL OR IS NOT NULL` 互补对判为恒真 → SR-04 fail。
- **故意不判**：`WHERE id = id`。可空列的 `NULL = NULL` 是 UNKNOWN，不是所有行都命中；
  把它叫「恒真」会制造误报。语料里保留了这条对照。
- 恒真规则只在 MySQL 侧改；PG 的布尔语义不允许裸数字（`WHERE 1` 本身是类型错误，parse fail）。

### M-2 MySQL `SET @@GLOBAL.sql_mode=''` 是 pass

- 反例：`SET @@GLOBAL.sql_mode=''`（系统变量限定名写法）。
- 根因：内嵌 MySQL 语法把全局限定放在 `SetExpr.Name`（`@@GLOBAL.sql_mode`）里，`Stmt.Scope`
  留空；SR-16 只看 `Scope == "global"`，于是整句无任何 finding。
- 修复：`isGlobalSet` 同时识别 `SET GLOBAL` 与 `SET @@GLOBAL.var`（大小写不敏感）→ SR-16 warn。
  `SET SESSION` 对照仍为 pass。

### P-1 PostgreSQL 数据修改 CTE 被当成 SELECT

- 反例：`WITH c AS (DELETE FROM t RETURNING *) SELECT * FROM c`。
- 修复前：顶层 AST 节点是 `SelectStmt`，分类为 `select`；只触发 SR-12（`SELECT *`，warn）。
  **整表 DELETE 不 fail**；`WITH c AS (UPDATE t SET a=1 RETURNING *) …` 同理（不触发 SR-03）。
- 修复（`internal/sqlreview/pg_review.go`）：
  - `pgCTEDMLRules` 递归遍历 WITH（含 CTE 内嵌的 WITH），把 DELETE/UPDATE 的
    SR-02/03/04/14/15 规则应用于 CTE 查询体；`pgDeleteRules` / `pgUpdateRules` 为共享实现
    （顶层语句走同一条路径，避免两份逻辑漂移）；
  - 数据修改 CTE 计入「DML」标记 → 混有 DDL 的批次仍触发 SR-19；
  - `Impact.Writes` 包含 CTE 的写入目标，`Operation` 标为 `select+cte-dml`，而不是继续显示
    `writes: [] / select`；
  - 只读 CTE（`WITH c AS (SELECT * FROM t) SELECT * FROM c`）仍只有 SR-12，不误报。

### M-3 MySQL `REPLACE INTO` 是 clean pass（新增规则 SR-21）

- 反例：`REPLACE INTO t (id, name) VALUES (1, 'a')`、`REPLACE INTO t SELECT * FROM u`。
- 修复前：按 insert 归类，无任何 finding → **pass**。但 `REPLACE` 遇到 UNIQUE/PRIMARY KEY
  冲突会**先删除旧行再插入**：旧行其他列丢失、删除触发器会触发。
- 修复：新增 **SR-21**（warn 档，`KindInsert`，匹配 `Insert.Action == "replace"`），提示改用
  `INSERT ... ON DUPLICATE KEY UPDATE`（该替代写法仍 pass，不误报）或确认影响键有界。
  规则数从 20 增至 21；README / product-positioning / quickstart / levee-api / cli-reference /
  demo 的计数与 `scripts/check_doc_declarations.py` 的源计数同步更新。

### P-2 PostgreSQL `DO` / `COPY ... PROGRAM` 只 warn（新增规则 SR-22）

- 反例：`DO $$ BEGIN DELETE FROM t; END $$;`、`COPY t FROM PROGRAM 'cat /etc/passwd'`。
- 修复前：二者按 other-admin 只报 SR-17 warn——整表 DELETE 藏在匿名 PL/pgSQL 里也照样不 fail。
- 修复：新增 **SR-22**（fail 档，PostgreSQL-only）：`DoStmt` 与 `CopyStmt.IsProgram` → fail；
  `COPY ... FROM STDIN` 对照仍 SR-17 warn，不误伤普通 COPY。规则数 21→22，计数文档与
  `check_doc_declarations.py` 同步更新。

### P-3 PostgreSQL `MERGE` 被当作 other-admin、target 丢失

- 反例：`MERGE INTO target t USING source s ON t.id = s.id WHEN MATCHED THEN UPDATE ...`；
  `MERGE ... ON true WHEN MATCHED THEN DELETE`。
- 修复前：`MERGE` 归 `other-admin` 只报 SR-17 warn，`Impact.Writes=[]`、target 不进表影响面——
  D-7 的自动 preflight 也看不到它；`ON true` 的整表删除/更新不 fail。
- 修复：新增 `KindMerge`，`MERGE` 按 DML 参与 SR-19 混合批次判定；`pgWriteTargets` 记 target、
  `pgRangeNames` 的 source 记 read，影响面与自动 preflight 都覆盖两表；`ON true`/`ON 1=1` 的
  恒真 join 条件触发 SR-04 fail；非恒真的 `MERGE` 仍报更具体的 SR-17 warn（WHEN 分支行界
  无法静态证明），不假装它是 clean pass。

### P-4 PostgreSQL `GRANT`/`REVOKE`、`CREATE EXTENSION`、`ALTER SYSTEM`、`LOCK TABLE` 只 warn（新增规则 SR-23）

- 反例：`GRANT SELECT ON TABLE users TO reporting`、`GRANT app_role TO app_user`、
  `CREATE EXTENSION pgcrypto`、`ALTER SYSTEM SET work_mem = '64MB'`、
  `LOCK TABLE users IN ACCESS EXCLUSIVE MODE`。
- 修复前：解析成功但归 `other-admin` 只报 SR-17 warn；权限/角色变更、扩展代码加载、集群级
  配置变更和显式表锁都可以无阻断通过审核。
- 修复：新增 **SR-23**（fail 档，PostgreSQL-only）：`GrantStmt`/`GrantRoleStmt`（GRANT 与
  REVOKE）、`CreateExtensionStmt`、`AlterSystemStmt`、`LockStmt` → fail；`COPY ... FROM STDIN`、
  `VACUUM` 等其它行政语句仍只报 SR-17 warn，不把 `other-admin` 整体升级为 fail。规则数
  22→23，计数文档与 `check_doc_declarations.py` 同步更新。

## 3. 已知缺口与产品决定（2026-12-25 拍板：保持 warn，不修）

探测日期 2026-12-22；这些是当前行为，不是「已解决」：

> **2026-12-25 产品决定（[ADR-017](adr/ADR-017-sqlreview-fail-semantics.md)，已接受）**：三项剩余缺口均**保持现状（warn）**——MySQL ALTER / CREATE INDEX 不新增 fail 规则，MySQL CTAS / LIKE 保持 SR-01 warn 部分解析，INSERT 不新增 fail 级规则；**不引入 snapshot 上下文例外**（审核结论保持纯 SQL 决定）。这是有意的严重度边界，不再作为待修项。规则数仍 23、语料仍 56、不改行为；重新评估触发条件见 ADR-017。

| 缺口 | 现在的结果 | 说明 / 为什么这轮没修 |
| --- | --- | --- |
| MySQL `ALTER TABLE … DROP COLUMN`、`CREATE INDEX …` | SR-08 warn | 内嵌 MySQL 语法只暴露 action + table，不暴露子句体；`ALTER TABLE … DROP`（COLUMN/INDEX/KEY/PRIMARY/FOREIGN/CONSTRAINT/PARTITION，排除 DROP DEFAULT）已由 tokenizer 在 SR-08 文案中点名并提示 destructive，但**仍只 warn、不阻断**（保留既有 in-place schema snapshot undo 路径）；其余高危 DDL 仍需人工确认。 |
| MySQL `CREATE TABLE t2 AS SELECT * FROM t` / `CREATE TABLE t2 LIKE t` | SR-01 warn（部分解析） | 引擎明说读不出完整 DDL；不是静默 pass。tokenizer 现在会在 SR-01 文案中点名 `AS SELECT` / `SELECT`（AS 可省）/ `LIKE` 形态，提示前者复制查询行、后者复制表定义；仍为 warn、不跑前缀规则。 |
| 路径/规则之外的新 SQL 形态 | 未知 | 语料有 56 条（31 MySQL / 25 PG），是回归钉不是完备性证明。新增规则或解析器升级后应扩充语料。 |

第三批真实迁移语料（Flyway，MIT）：`V1__initialSchema.sql` 的 books/authors 两张表无 ENGINE →
SR-11 两条 + SR-20 warn；V2 `ADD COLUMN`、V3 `ADD CONSTRAINT ... FOREIGN KEY` 都因 ALTER
子句体语法盲区只报 SR-08 warn；dev seed 的 `UPDATE ... WHERE id = 1` 报 SR-15 warn（不误报
SR-03/04）。这些都是迁移文件里真实存在的语句。

第四批上游 issue / PR 报告样本（均为真实报告里的 SQL，详见每条 `why` 的来源 URL）：

- Sails #5454：Waterline 生产环境生成的 PostgreSQL `DELETE ... RETURNING *` 无 WHERE → SR-02 fail。
- golang-migrate #864：驱动对 `schema_migrations` 执行无 WHERE DELETE（MySQL safe-update 拒绝）→ SR-02 fail。
- Mattermost #23036：原 `000105_remove_tokens.up.sql` 的 DO 块曾删除全部 OAuth token/session → SR-22 fail（PL/pgSQL 体不可审）。
- Twenty #13718：迁移的 UPDATE 无 WHERE 在 production 覆盖了所有 workflowRun → SR-03 fail（模板中的 schemaName 按 public 归一）。

这些样本验证的是「门禁会不会拦住已发生的事故形态」，不是对上游质量的评价。

第二批真实语料观察（Spring PetClinic，Apache-2.0）：`CREATE TABLE ... INDEX(last_name)` 与
`CREATE TABLE ... FOREIGN KEY ... UNIQUE (...)` 两条合法 MySQL 5.7 时代 DDL 被旧语法截断，
只报 SR-01 warn、不跑 SR-10/11（不是可修误报，而是语法冻结边界的真实世界证据）；
`INSERT IGNORE ... VALUES (...)` 正确命中 SR-13。

2026-12-20 追加：数据修改 CTE 里的 `INSERT` 现在也应用顶层同款 SR-13 列名警告
（`WITH c AS (INSERT INTO t VALUES (1) RETURNING *) SELECT * FROM c` → SR-12 + SR-13 warn；
只对无列名的 VALUES 形态，与顶层一致；仍没有对 INSERT 的 fail 级规则）。

此前登记的「MySQL 版本化注释里的子句未读」经复测已被 M-1 的恒真修复覆盖：
`UPDATE t SET a=1 /*!50000 WHERE 1 */` 现在 **fail / SR-04**（原来只 SR-15 warn）；
`/*!50000 WHERE id=1 */` 仍按有 WHERE 无 LIMIT 给 SR-15 warn，这是预期结果。语料中已加这条。

## 4. 怎么加一条反例

编辑 `internal/sqlreview/testdata/counterexamples.json` 的 `cases`，每条：

```json
{
  "id": "mysql-...",
  "engine": "mysql | postgres",
  "sql": "……",
  "verdict": "pass | warn | fail",
  "must": ["SR-04:fail"],
  "must_not": ["SR-02"],
  "why": "为什么这个门禁后果重要；来源（文档/issue/客户语料）"
}
```

- `must` / `must_not` 可写 `SR-04`（只看规则）或 `SR-04:fail`（规则 + 严重度）。
- 测试会拒绝空 `why`、未知 engine/verdict、重复 id；`must` 的门禁后果被断言，`must_not` 用于钉住「不该误伤」。
- 跑：`go test ./internal/sqlreview -run TestCounterexampleCorpus -count=1`。
- 新规则上线时如果让某条 `verdict` 从 warn 变 fail，测试会红，提醒你回看这条的语义并更新预期（不要把测试简单改绿）。

## 5. 与其它测试的关系

- `internal/sqlreview/review_test.go`：每条规则至少有一个触发语句（证明规则不是死表）。
- `internal/sqlreview/testbed_test.go`：每条规则的 clean 近邻 / 严格干净批次（证明不全是狼来了）。
- 本语料：**错误的门禁后果**（fail/pass/warn 翻转）的回归记录；抓的是前两者都没有覆盖的「规则漏了某种写法」。
- 规则本身从 `levee sqlreview` CLI / `sqlreview` 包 / 计划阶段进入门禁（失败会阻塞计划）——
  语料通过不代表对其他 SQL 方言/动态 SQL 完备。
