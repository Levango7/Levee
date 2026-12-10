# 复现探针（Repro Probe）

**状态**：已落地（2026-11-15）。工作流 `.github/workflows/repro-probe.yml`，脚本
`scripts/calendar-repro-probe.sh`、`scripts/browser-check-probe.sh`。

## 这份文档解决什么

仓库里有两条 P1 级的偶发问题，它们的共同形状是：**知道自己坏了，但复现不了，
于是只能「等复发观察」**。等是消极的——复发一次，证据大概率还是不够，下一次
仍然只能等。

复现探针把「等」换成「每天自动去撞」：在出问题的那个 runner 镜像上反复跑，
把每一轮的完整输出落盘；一旦复发，证据已经在那里了。

| 探针 | 盯着的现象 | 复发时要回答的问题 |
|------|-------------|-------------------|
| calendar | `internal/calendar` 的测试在 windows-latest 上偶发以 `exit status 0xc0000005`（访问违例）崩掉，runtime 一个字都没打印 | ① 崩不崩？② 完整 stderr 是什么？③ **崩溃是否总与 `-cover` 插值有关**？ |
| browser-check | browser-check 在 windows-latest 上偶发失败，**三个模式**：A = settle 超时后读到空 DOM；B = Chrome 进程根本没起来；C = 键盘 `Enter` 30 秒未导航到详情页（2026-12-09 首次实证） | ① 十轮红几轮？② A 的 `settleDiagnosis` 的 `why:` 行是什么？③ B 时 **Chrome 自己的 stdout/stderr** 说了什么？④ C 的 `keyboard diagnosis` 行是什么？ |

## 为什么不把它做成「自动重试」

**重试会洗绿。** 一次真崩溃被重试成绿，看起来像「偶发，实际没事」，而实际上
它只是被藏起来了——下一次复发时，我们依然没有证据。探针相反：它**失败就是
失败**，而且失败时留下的正是我们要的东西。

还有两条边界，刻意的：

- **探针不进合并门禁**。主线 required checks 不含本工作流。探针红了要报出来
  （它是一个红色告警），但不该挡住别人的合并——把「等复发观察」变成「不许合并」
  是本末倒置。
- **探针不改产品行为**。不加重试、不摘 `-cover`、不动断言预算、不换驱动版本。
  它只采集证据。

## 怎么跑

### 自动（每日）

`.github/workflows/repro-probe.yml` 每天 03:17 UTC 触发一次（刻意避开整点——
整点是所有定时任务的拥堵时刻）。也可以手动触发：

```bash
gh workflow run repro-probe.yml --ref master -f runs=10 -f calendar=true -f browser=true
```

`runs` 是每一项探针跑几轮（默认 5）。十轮比五轮贵一倍，但频率信息也准一倍。

### 本地

```bash
# calendar 探针（跨平台；只有 windows-latest 上才复现过，但本地跑也能给出
# 「今天这条腿稳不稳」的基线）
RUNS=5 PROBE_DIR=out/calendar scripts/calendar-repro-probe.sh

# browser-check 探针（需要 node、puppeteer-core 与一个能起来的浏览器）
cd web && RUNS=5 PROBE_DIR=../out/browser ../scripts/browser-check-probe.sh
```

## 产物怎么读

两个探针都写一份 `summary.txt`——**先看它**，再看细节。

### calendar

```
runs=5
plain_failures=0
cover_failures=1
crash_shape=access-violation-without-panic
failed_runs=cover-3
coverage_correlation=yes
```

- `plain_failures` / `cover_failures`：不带 / 带 `-cover` 各崩了几轮。
- `crash_shape`：`go-panic`（Go 层失败，runtime 打了 panic，好查）/
  `access-violation-without-panic`（进程被外部打断，没有 dump，**难查——
  正是当前这一类**）/ `none`。
- `coverage_correlation=yes` 表示只有带 `-cover` 的那次崩——那会直接缩小到
  覆盖率插值与退出时机的关系上。

每轮的完整输出在 `plain-round-N.log` / `cover-round-N.log`，环境信息在
`environment.txt`（Go 版本、runner 名字与 OS）。

### browser-check

```
runs=5
browser=chrome
failed_runs=run-2 run-5
launch_failures=1
settle_failures=1
keyboard_failures=0
assert_failures=0
env_failures=0
```

- `launch_failures`：模式 B（Chrome 没起来）。
- `settle_failures`：模式 A（页面没 settle），只匹配 `settle timeout after` 这条
  `settleDiagnosis` 证据；普通断言失败即使日志里出现 `settle` 字样，也不会被算进模式 A。
- `keyboard_failures`：模式 C（键盘 `Enter` 未导航），判据是带 `FAIL` 前缀的
  `FAIL Enter opens the cursor row`——测试名本身也含这段文字，裸匹配会把通过的日志
  误记成复发。证据行是 browser-check 在该断言失败时打印的 `keyboard diagnosis`
  （cursor 数、activeElement、是否有 `el-overlay`、200 字符页面文本）；它能把「光标
  根本没动」与「光标动了但处理器让位（输入框/弹层）」分开。首次实证：2026-12-09，
  chrome on windows-latest，job 148155582716，`j` 通过而 Enter 30 秒未离开 `/changes`。
- `assert_failures`：控制台断言真的失败了，且不属于 A/B/C 任一已登记模式——那是**新问题**，
  要当回归处理。
- `env_failures`：探针自己的环境缺东西（没装 puppeteer-core、机器上没有浏览器）。
  单列一类，因为把它算成「断言失败」会把排查方向带偏。

每轮的日志在 `logs/run-N.log`，截图在 `shots/run-N/`。模式 B 的关键证据
（Chrome 自己的 stdout/stderr）在 `logs/run-N.log` 里——探针用
`BROWSER_CHECK_DUMPIO=1` 打开浏览器进程的输出采集，正常 CI 不开（免得日志变吵）。

### 每轮必须重启 mock gateway

mock gateway 是**有状态**的：7z 用例在 round 1 里会把 `run-1004` 从 `approved`
改成 `running`，并增加 `startAttempts`。如果五轮复用同一个 gateway 进程，
round 2 打开的是一个已经开始的变更，`开始执行` 按钮当然不存在——探针会把自己
制造的状态泄漏报成产品/断言失败。2026-11-28..12-03 的连续红色就是这个形状
（run-1 全过，run-2..5 在 `[7z]` 同一行失败）。

因此每轮都启动一个新的 gateway，并保存 `logs/mock-gateway-run-N.log`；这是探针
的隔离边界，不是产品行为。vite 可以复用（它没有业务状态），但 gateway 不能。

## 结构守卫

`scripts/test_repro_probe.py`（随 Python 门禁跑）读**入库文本**，断言探针仍然
带着三条性质：

1. **重复跑**（一次 run 只能回答「这次红了」，频率才是这类问题的关键信息）；
2. **失败时照样上传产物**（`if: always()`——只在成功时上传等于永远没有证据）；
3. **不洗绿、也不进门禁**（探针红了以非零退出，但不在主线的 required checks 里）；
4. **每轮隔离 mock gateway**（有状态服务不能跨轮复用，否则探针会复现自己的状态泄漏）。

这三条都只写在文本里，没有别的机制保证它们不被改掉：有人删掉 `if: always()`、
把循环改成跑一次、或者把探针加进主线门禁，别的东西不会因此变红，而「证据悄悄
没了」正是这个工作流最该防的失败模式。

## 边界

- 探针**只在 windows-latest 上有意义**（两个现象都只在那里出现过）。别处跑它
  给的是「今天没复现」，不是「问题不存在」。
- 探针红了**不等于**根因找到了：它给的是证据。根因仍要人来读证据。
- 探针占用 runner 时间（每日两个 job）。这是为「把等换成撞」付的账，账记在这里。
