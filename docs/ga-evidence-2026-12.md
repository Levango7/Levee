# GA 外部证据口径（2026-12，工程级 / 实验室级）

状态：**GA 决策负责人选定的口径**，2026-12-29 记录。

`docs/ga-gate.md` 把「机器能判的」与「必须由人签的」分开：机器只校验四项外部证据
（A-4 / A-5 / D-2 / PILOT）声明 `closed`、证据指针指向仓库里真实存在的路径、`closed_at`
是 ISO 日期，并对声明文件做 Ed25519 验签；**「什么算 closed」的实质标准由 GA 决策
负责人定**。本文件把这个标准写下来，避免以后各读各的。

## 0. 口径选择：工程级（实验室级）

**每项以仓库里已经跑过的证据为准，并把与「严格档」（真实生产级）的差距写在明处。**
不把严格档的差距藏进措辞里，也不把「未做」说成「已做」。严格档的差距列为 **GA 后补课**。

## 1. 四项证据的 closed 依据与限定

| 项 | closed 依据（evidence 指针） | 已经做了的 | 与严格档的差距（限定） |
|---|---|---|---|
| **A-4** 真实环境干净安装 | `docs/platform-support-matrix.md §1` | 麒麟 V10 SP3 / 麒麟 V11 / UOS Server 20 / UOS Server V25 / UOS 桌面 V25 五环境（QEMU/WHPX 虚拟机，真内核 + 真 systemd）逐台装 LEVEE、`levee system doctor` = healthy、一条 change 走完审批→执行→快照回滚→审计链（`valid=true`）；Kylin V10 WSL2 用户态另测 | **虚拟机，非物理裸机**；**无 arm64 真机** |
| **A-5** 多节点租约锁浸泡 | `docs/soak/soak-72h-*.json`（72h 单节点 durable soak）+ `docs/ha-lab-multinode.md`（多节点 Docker HA 实验室） | ① 72h 单节点 soak（`tests/soak` durable 模式，`-budget 72h -rate 10 -writers 2`，每 15 分钟全链 Verify，0 无效、0 错误，完成时 `done=true`）；② 2 节点 PostgreSQL 16 流复制 Docker 实验室：独立 volume、私有 bridge、`synchronous_standby_names='*'`、`pgbench` 负载中断网切主后新主数据逐项一致 | **非 4–6 周真实多节点部署浸泡**（实验室级 / 单节点） |
| **D-2** 运营层资产 | `deploy/lab/DEMOS.md` | 四个场景的可跑工作流 + 演示脚本 + 容器靶场（3 台 alpine+sshd+nginx 容器顶 VM），CI 强制编译并强制索引↔文件双向对齐 | **无演示视频、无角色视频、无品牌资产**（需人手拍摄/设计） |
| **PILOT** 设计伙伴试点指标 | `docs/pilot-metrics.md` | 试点包（`docs/pilot/db-change-package-2026-12.md`）、设计伙伴接入包 + 门槛检查器（`docs/pilot/design-partner-onboarding-2026-12.md`、`scripts/check_partner_intake.py`）、四项指标口径（MTTR / 采纳率 / 回滚成功率 / 证据完整性）与记分卡校验器（`scripts/check_pilot_metrics.py`） | **尚无签约设计伙伴，无外部试点数字**（内部口径与工具就绪，数据为零） |

> 证据指针按 `docs/ga-gate.md`「证据声明形态」书写：`<路径> §<节>` 或仓库内路径/glob。

## 2. GA 后补课（严格档缺口）

- **A-4**：物理裸机（x86_64）与 arm64 真机各一台的干净安装 + 完整链。
- **A-5**：一个真实多节点部署跑满 4–6 周（租约锁/接管/审计链）；`docs/blocked-items.md` A-5 行。
- **D-2**：四个场景录像、三段角色视频、品牌资产（堤坝符号 + 状态色板 + GIF）。
- **PILOT**：签约 1–2 家设计伙伴，按 `docs/pilot-metrics.md` 口径产出真实试点记分卡。

## 3. 对外口径（不夸大）

对外表述一律用：「**GA 基于工程级 / 实验室级证据**（`docs/ga-evidence-2026-12.md`）；
生产级外部验收（物理裸机、4–6 周多节点浸泡、设计伙伴试点、运营资产）为 GA 后补课项」。
不写成「生产验证完成」，不写成「生产级高可用验收通过」。
