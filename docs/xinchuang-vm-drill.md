# 信创虚机取证（麒麟 V10 SP3 × amd64）——已跑通的做法

状态：**已执行**（2026-11-12/13）。产出证据登记在 `docs/platform-support-matrix.md` §1/§5/§6。
物理裸机那一格仍缺，取证步骤见 `docs/xinchuang-baremetal-drill.md`。

## 0. 为什么先走虚机，以及它的口径

- 本机是 **Windows 11 家庭版**：没有 Hyper-V 角色（`Get-WindowsOptionalFeature` 需要管理员且该版本不提供 Hyper-V Manager），WSL2 只是用户态——**没有真 systemd**。
- 虚机给的是**真内核 + 真 initrd + 真 systemd + 真包管理 + 真文件系统（XFS/LVM）**，比 WSL2 强一档，代价是口径必须写清：**机器是虚拟的**。
- 成本 **¥0**：ISO 免费下载、QEMU 便携版免管理员安装。
- 所以矩阵里它是**新增一格**「麒麟 V10 SP3（Halberd）× amd64（虚拟机，非物理裸机）」，而不是把「裸机」那格改成已验证。

## 1. 准备（全部在本机完成，不需要管理员）

### 1.1 ISO：麒麟官方镜像中心

双源飞流下载中心 `sl.ygwid.cn` 的目录数据在它的 `js/main.js` 里（`kylinDownloadData`）；服务器版文件名形如
`Kylin-Server-V10-SP3-2403-Release-20240426-X86_64.iso`，直链形如
`https://iso.kylinos.cn/web_pungi/download/cdn/<token>/<文件名>`，同一份目录数据里带 **sha256**。

下载后**必须核对 sha256**（本次 `Kylin-Server-V10-SP3-2403-Release-20240426-X86_64.iso` = 4.37GB，
sha256 `039681842fc354789ed4471f9debdf0204a4e64607db59a9d8fecb37c4ed77a3`，核对通过）。

> 统信 UOS 的 ISO 不在这个站（需官网注册账号），所以统信那格仍是「未验证」。

### 1.2 QEMU for Windows：本机装不了的那条路，怎么绕过去

- 官方 Windows 安装包镜像（`qemu.weilnetz.de`）实测只有 **6.7 KB/s**（197MB 要 8 小时）——不可用。
- Windows 安装还要管理员权限装驱动——本轮不想引入 UAC 交互。
- **可行解**：MSYS2 便携版 ＋ TUNA 镜像装 UCRT64 版 QEMU：
  ```bash
  # msys2-base-*.sfx.exe 是自解压包，任意目录，免管理员
  # etc/pacman.d/mirrorlist.* 指向 TUNA（注意 mingw 系仓库要带 /mingw/）
  Server = https://mirrors.tuna.tsinghua.edu.cn/msys2/mingw/$repo/    # ucrt64 / mingw64 / clang64 …
  Server = https://mirrors.tuna.tsinghua.edu.cn/msys2/$repo/           # msys
  pacman -S --needed mingw-w64-ucrt-x86_64-qemu
  ```
  结果：QEMU 11.1.3，`qemu-system-x86_64 -accel help` 含 **whpx**（Windows Hypervisor Platform）。
- **宿主能力前提**：Windows 11 家庭版 + 已在跑 WSL2/VBS ⇒ WHPX 可用（本次 `-accel whpx` 生效，
  装完 4.4GB 的麒麟 ISO 全程约 **5 分钟**，虚拟化性能不是瓶颈）。

### 1.3 宿主侧 HTTP 服务（喂 kickstart 用）

QEMU user 模式网络的 `10.0.2.2` 就是**宿主 loopback**，所以 guest 能直接取宿主上的服务。
本轮用一个 30 行的 Go 静态服务绑 `127.0.0.1:8000` 伺服 `ks.cfg`（无需管理员、无需额外依赖）。

## 2. 无人值守安装（anaconda kickstart）

麒麟 V10 SP3 是 anaconda（RHEL 系）安装器，装法：

1. 从 ISO 取引导件：Windows 侧 `Mount-DiskImage` 挂载后直接拷 `/isolinux/vmlinuz` 与 `/isolinux/initrd.img`。
2. kickstart（`ks.cfg`）要点：
   - `rootpw --plaintext <口令>`、`network --bootproto=dhcp --device=link --onboot=on --activate`
   - `autopart` ＋ `clearpart --all --initlabel`（自动分区）
   - `%packages`：`@core`、`openssh-server`、`curl`、`wget`
   - `%post`：放开 `PermitRootLogin yes` / `PasswordAuthentication yes`（默认禁 root 口令登录，**不改这条就进不去**），
     `systemctl enable sshd`、`systemctl enable NetworkManager`、`systemctl set-default multi-user.target`
   - 末尾 `poweroff`（配 QEMU 的 `-no-reboot`，装完自动退出）
   - SELinux 不在 ks 里开（镜像默认 disabled，**照登**而不是硬开）
3. 启动参数（`console=ttyS0` 与 `inst.text` **必须有**，否则无显示设备时安装器卡在图形界面）：
   ```bash
   qemu-system-x86_64 -accel whpx -m 4096 -smp 4 \
     -cdrom <ISO> -drive file=<disk>.qcow2,if=virtio,format=qcow2,cache=writeback \
     -kernel <vmlinuz> -initrd <initrd.img> \
     -append "inst.ks=http://10.0.2.2:8000/ks.cfg console=ttyS0 inst.text" \
     -netdev "user,id=n0,hostfwd=tcp::22222-:22,hostfwd=tcp::18083-:18083" \
     -device e1000,netdev=n0 -nographic -no-reboot -rtc base=utc
   ```
   串口输出重定向到文件即安装进度日志。装完关机后，**再不带 `-kernel/-initrd` 起一次**，从磁盘启动。
   （`-cdrom` 与 `-kernel` 同时给时安装源仍是 cdrom，不需要 `inst.repo`。）

## 3. 在 guest 里跑 LEVEE（演练本体）

```bash
# 交叉编译（静态，不依赖目标机 glibc）
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath \
  -ldflags "-s -w -X main.version=dev+19ab577 -X main.commitHash=19ab577 -X main.buildTime=<ts>" \
  -o levee ./cmd/levee
```
把它 scp 进 guest，然后 guest 内四步（与 SQLite 版的 S3 演练同形，差别只是 OS）：

1. `levee -c <cfg> system doctor` → 期望 **healthy**
2. `levee -c <cfg> secret add --name ssh-lab --type ssh_password --value '{"username":"root","password":"…"}'`
   （**结构化 JSON 必须带 username**——裸口令会让 `CredentialRef.Username` 为空而认证失败）
3. `levee -c <cfg> target import --file inventory.yaml` → `template create` → `new` → `plan <run> --targets 127.0.0.1`
4. `levee -c <cfg> serve --engine-enabled --engine-snapshot-dir <dir> --auth-token initiator=… --auth-token drill-approver=…`
   然后 REST 走 `approve → apply → rollback`，最后 `GET /api/v1/audit/verify?changeId=<id>`。

宿主侧免交互口令登录（Windows OpenSSH）：
`SSH_ASKPASS=<脚本>` + `SSH_ASKPASS_REQUIRE=force` + `DISPLAY=dummy`，脚本内容 `@echo <口令>`。

## 4. 本次结果（照登，不修饰）

| 项 | 值 |
|---|---|
| OS | Kylin Linux Advanced Server **V10 (Halberd)**，x86_64（ISO 为 SP3 2403 构建） |
| 内核 | `4.19.90-89.11.v2401.ky10.x86_64`（内核命令行含 `audit=0`） |
| init | **systemd 243**（v243-67.p05.ky10）；`sshd` active |
| glibc | 2.28 |
| 文件系统 | XFS + LVM：`/boot` 1G、`klas-root` 35G（`/`）、`klas-swap` 4G |
| 资源 | 4 vCPU / 约 2.9G 可用内存（QEMU 给 4G） |
| SELinux | **disabled**（镜像默认） |
| 系统状态 | `systemctl is-system-running` = **degraded**：`kylin-activation-check.service`（企业授权未激活）、`rngd.service`（虚机无硬件 RNG） |
| levee | `dev+19ab577`，静态链接（`not a dynamic executable`），`system doctor` = **healthy**（config / database / permission_matrix 全 OK） |
| 变更 | `run-c82b2dceaab5d8b7`：`approved → completed`（`/tmp/levee-vm/state.txt` v1→v2）→ `rolled_back`（v2→v1） |
| 审计 | `GET /audit/verify` → `valid=true`、`entriesVerified=3`、`unsealed=0`；快照目录 `snap-552851cb0abaeef0` 落盘并按快照还原 |
| 存储 | SQLite（`/root/vm/data/levee.db`）；库内 `runs` 1 行（rolled_back）、`audit` 3 行 |

## 5. 踩坑清单（都实测过）

- **qemu.weilnetz.de 的 Windows 包不要用**：6.7KB/s，197MB 要 8 小时。走 MSYS2 + TUNA（22MB/s）。
- **TUNA 的 msys2 镜像路径**：mingw 系仓库要带 `/mingw/`（`msys2/mingw/ucrt64/`），写成本轮第一版的
  `msys2/$repo/` 会 404；`msys.db` 404 与 ucrt64 包无关，可忽略。
- **PowerShell 传参**：`Start-Process -ArgumentList` 传数组时，`-append "a b c"` 会被拆成三个参数，
  QEMU 报 `console=ttyS0: Could not open`——要用**整串参数**。
- **`scp` 的端口旗标是大写 `-P`**，`-p` 是保留时间；用错会把端口号当成本地文件名。
- **Windows OpenSSH 的免交互口令**：`SSH_ASKPASS` + `SSH_ASKPASS_REQUIRE=force` + `DISPLAY=dummy`，口令脚本回显即可。
- **degraded 不等于安装失败**：授权检查与硬件 RNG 两个单元失败是虚机环境的必然结果，照登即可。
- **镜像默认 SELinux disabled**：要开得在 ks 里显式写 `selinux --enforcing`，且要确认该镜像支持，否则安装器会拒绝。

## 6. 还没做的

- **统信 UOS**：**服务器版两格已取证**（第 8 节 20-1050e、第 9 节 V25-2510）；**桌面专业版 V25（2500）已取证**（第 10 节，2026-11-20，同为虚机口径）。官方 ISO 需登录联合统信账号下载（CDN 目录数据里只有 20 系的文件名），拿到 ISO 后安装与取证流程与服务器版同。
- **物理裸机**：仍需租 IDC 机（步骤见 `docs/xinchuang-baremetal-drill.md`）。
- **arm64**：owner 已判定无门路，不做。

## 7. 2026-11-13 追加：麒麟 V11（2503）同口径复跑

结论先行：**V11 也能跑通，而且比 V10 还干净**——`systemctl is-system-running` = **running**（0 failed units）。整条链路（doctor healthy → 审批 → apply v1→v2 → rollback v2→v1 → `audit/verify valid=true` entriesVerified=3）与 V10 SP3 一致；变更 `run-635fbe17401cddd1`，快照 `snap-ddb080e437ef63ac`，ISO 为 `Kylin-Server-V11-2503-Release-General-20250715-X86_64.iso`（sha256 `05569c9ac23ded1f6768ccedc60a344e0c24cec5075fd54670e3e7a7a4428d7e`，与官方目录数据一致），guest 内核 `6.6.0-32.7.v2505.ky11.x86_64`、systemd **255**、glibc **2.38**、内核命令行含 `audit=0 apparmor=0`。

**V11 相对 V10 的实测差异（都踩过）**：

1. **必须 `-cpu host`**：V11 glibc 2.38 要求 **x86-64-v2**；QEMU 默认 `qemu64` 型号只暴露基础 x86-64 → 内核 init 直接 `Fatal glibc error: CPU does not support x86-64-v2` 然后 kernel panic。V10 的 4.19 内核 + glibc 2.28 无此要求，所以 V10 那次没加。
2. **新 anaconda 删除了 `install` 指令**：kickstart 第一行 `install` 直接报错 "The following problem occurred… `install` has been removed" 并终止安装。V11 的 ks 去掉该行即可（本仓 `ks/ks-v11.cfg`）；同时 **`@core` 不含 `wget`**（V10 无人值守靠 wget，V11 只留 `curl`）。
3. 资源与 V10 一致：4 vCPU / 4G，XFS+LVM（`klas-root` 35G / `klas-swap` 4G），宿主同一台 Windows 11。

口径不变：**这仍是虚拟机（QEMU+WHPX），不是裸机**；镜像默认 SELinux disabled；对外引用必须写「麒麟 V11 × amd64（虚拟机，非物理裸机）」。实验主机：SSH `22223`（V10 SP3 虚机占 `22222`）。

## 8. 2026-11-13 追加：统信 UOS Server 20（1050e）同口径复跑

结论先行：**统信服务器版也跑通了**——变更 `run-11484ccfa0fc3574`，`approved → completed`（v1→v2）→ `rolled_back`（v2→v1），`audit/verify` `valid=true`、`entriesVerified=3`、`unsealed=0`，快照 `snap-8a70e85e60d24b7c`；`system doctor` = **healthy**。guest 内核 `4.19.90-2201.4.0.0135.up1.uel20.x86_64`、systemd **243**（UEL20 build）、glibc **2.28**、XFS+LVM（`uos-root` 36G）、SELinux disabled、firewalld public zone 仅 ssh/mdns/dhcpv6-client；`is-system-running` = **degraded**（仅 `rngd.service`，虚机无硬件 RNG）。

**获取镜像的过程（绕开 CDN 限速，全程 hash 兜底）**

- 官网下载 API（`/api/v1/download/iso_info`）公布：`uniontechos-server-20-1050e-amd64.iso`，sha256 `614ae5a7cfaf4f7750a5e5b09a6bcc7d78ac99fbffd78a3eb593229d4a88c185`，大小 5.77 GB。
- 直链：`https://cdimage-download.chinauos.com/uniontechos-server-20-1050e-amd64.iso`。实测单流限速约 **0.7–0.9 MB/s**，下到 2.42 GB 后杀掉；华为云镜像（`mirrors.huaweicloud.com/uniontech/`）返回的只是 SPA 首页（HTTP 200 但 `Content-Type: text/html`，不是 ISO）。
- 做法：16 个并发分段 `curl -r s-e` 补齐剩余 3.34 GB（约 4 分钟），按序 `copy /b` 拼接，`Get-FileHash` 与官网 sha256 **完全一致**才启用。
- 桌面 V25（2500）**没有公开直链**（API 的 `desktop` 段为空数组，CDN 文件名探测全 404/SPA），需注册联合统信账号下载；本节只覆盖**服务器版**，桌面版取证见第 10 节。

**安装的实测坑（都实测过）**

1. **`-cpu host` 会让 UEL20 内核全灭**：dracut 的 bash hooks（`dracut-dmsquash`、`dracut-livenet`、`dracut-rootfs`）全部 segfault（`error 14 in bash`，`ip=0`）。**换默认 qemu64 CPU，segfault = 0**，kickstart 一次读入、7 分钟装完。原因：4.19 UEL 内核不认识 7945HX 暴露出的全部新指令集/状态位。（这与 V11 相反——V11 必须 `-cpu host`。）
2. **anaconda 版本是 33（UEL20 包线），不是麒麟那套**：仍是 RHEL 系（`Packages/` + `repodata`，含 `@core` 组：minimal-environment → `core` ＋ `license-cui`）。**kickstart 直接复用麒麟那份**（省略已被移除的 `install` 关键字）。引导内核/initrd 在 `isolinux/vmlinuz` 与 `isolinux/initrd.img`。
3. **sshd 预登录横幅 + SFTP 静默失败**：sshd 打印 `UnionTech OS Server 20 1050e`；`scp`（OpenSSH≥9 默认走 SFTP）**静默失败、无错误码**，`-O`（旧 scp 协议）正常。Windows 免交互口令同样用 `SSH_ASKPASS` + `SSH_ASKPASS_REQUIRE=force`。
4. `%post` 要点同麒麟：UEL20 的 sshd 默认**禁止 root 口令登录**，必须同样 sed 放开 `PermitRootLogin` / `PasswordAuthentication`，否则进不去。

资源与前两台一致：4 vCPU / 4G，宿主 Windows 11，WHPX。口径不变：**这仍是虚拟机，不是裸机**；对外引用必须写「统信 UOS Server 20（1050e）× amd64（虚拟机，非物理裸机）」。SSH 端口 `22224`（V10 SP3 占 22222，V11 占 22223）。License 形态（免费使用授权 vs 正式授权）未在此验证。

## 9. 2026-11-13 追加：统信 UOS Server V25（2510）同口径复跑

结论先行：**统信最新服务器版 V25 也跑通了**——变更 `run-6c202ebeb2362b42`，`approved → completed`（v1→v2）→ `rolled_back`（v2→v1），`audit/verify` `valid=true`、`entriesVerified=3`、`unsealed=0`，快照 `snap-1663a5246678724b`；`system doctor` = **healthy**；`is-system-running` = **running**（0 failed units）。guest ＝ **UOS Server V25**（`VERSION_ID="25"`、`VERSION_CODENAME=qianlai`、`PLATFORM_ID=platform:uos25`），内核 `6.6.0-25.02.2510.029.uos25.x86_64`、systemd **255**、glibc **2.38**、XFS+LVM（`uos-root` 36G）、SELinux disabled、内核命令行含 `apparmor=0`、firewalld public zone 仅 ssh/mdns/dhcpv6-client、sshd 无预登录横幅。

**获取镜像**

- 官方服务器版下载页 `https://www.chinauos.com/resource/download-server` 列出的最新版 `uos-server-25-2510-amd64.iso`（5.53 GB），页面公布 **sha256 `825ec55f76166584b2bd923d41f9938e18ed380272e7315a57b587e2d89b17b2`**（md5 `ea3e28e9af214e7c8ea86b61edf9f589`）。该文件不在 `iso_info` API 的公开直链列表里，且宿主浏览器下载约 0.8 MB/s（5.53 GB 需约 2 小时）；
- 做法：16 分段并发 `curl -r` 从官网 CDN 路径（`server/2510/uos-server-25-2510-amd64.iso`）直接拉完（约 7 分钟），`Get-FileHash` 与官方 sha256 **完全一致**（md5 也一致）。**它是官网文件、官网发布的值，不是第三方转存。**

**安装的实测坑（与前两版对比）**

1. **必须 `-cpu host`**（同麒麟 V11，与 UOS 20 相反）：V25 glibc **2.38** 要求 x86-64-v2；默认 qemu64 会在内核 init 阶段 panic。
2. **anaconda 36.16.5**（uos25 包线）：与 V11 一样**没有 `install` 关键字**（本仓 ks 已省略）；`@core`＝minimal-environment → core；glibc 2.38 / kernel 6.6 与 UOS 20 的 UEL20（anaconda 33 / glibc 2.28）完全是两条产品线。
3. PowerShell 5.1 的 `Out-File -Encoding utf8` 会写 **BOM**——anaconda 把 BOM 当成第 1 行的未知命令（`Unknown command`）并退出安装；ks 必须**无 BOM** 写入。
4. `scp`：V25 上又掉了——`scp`（OpenSSH≥9 默认 SFTP）**可以传**（本次未复现 UOS 20 的静默失败），但 `scp -O` 在四个版本上都稳定可用，统一用它即可。
5. sshd **没有预登录横幅**（UOS 20 有 `UnionTech OS Server 20 1050e` 行）。

资源与前三台一致：4 vCPU / 4G，宿主 Windows 11，WHPX。口径不变：**这仍是虚拟机，不是裸机**；对外引用必须写「统信 UOS Server V25（2510）× amd64（虚拟机，非物理裸机）」。SSH 端口 `22225`（V10 SP3 `22222` / V11 `22223` / UOS 20 `22224`）。License/激活形态未在此验证。

## 10. 2026-11-20 追加：统信 UOS 桌面专业版 V25（2500）取证

结论先行：**桌面版也跑通了**——变更 `run-2946297cc8777610`，`approved → completed`（目标文件 `v1→v2`）→ `rolled_back`（`v2→v1`），`audit/verify` `valid=true`、`entriesVerified=3`、`unsealed=0`、`failures=[]`。guest = **UOS Desktop 25 Professional**（`VERSION_ID="25"`、VERSION_CODENAME `snipe`），内核 `6.6.0-amd64-desktop #25.00.2501.031 SMP PREEMPT_DYNAMIC`；`levee`（linux/amd64 静态，`dev+19ab577`，go1.26.11）。证据留档 `E:\levee-vm\evidence\`（`drill-bundle.txt` 含 OS/版本/全流程日志、`audit.json`、`setup.log`、`life.log`、`serve.log`、`new.out`）。

**镜像与安装**

- ISO `uos-desktop-25-professional-2500-amd64-202608.iso`（7.53 GB），sha256 `04d217c0d01ffdf256d30fb412e41e5a54787331a7a517ae2bf5ecfd22edbe38`，与官方页一致；需登录联合统信账号从官网下载。
- QEMU 11.1.3 ＋ WHPX，硬盘启动用 `-cpu host`、4 vCPU/4G、VNC :1、串口 44500、monitor 44555、hostfwd 22226。安装走 GUI 安装器（VNC 点选）；救援/改文件系统用 ISO 内核 + `rdinit=/bin/sh` 进 BusyBox root shell（见 `E:\levee-vm\after_reboot_checklist.md` 的固定初始化顺序）。

**桌面版特有的三个坑（都实测过）**

1. **主动防御拦截未签名 ELF → 伪装成段错误**：桌面 ISO 默认「仅允许签名应用」（控制中心→安全工具→应用安全）。未签名二进制（含静态 Go/levee）运行即 `段错误/139`，且通知写「没有通过系统安全验证」。排查时容易误判为 Go 运行时/内核/WHPX 缺陷——实际是 UOS 安全模块在拦截：**必须切到「允许任意应用」并过用户密码认证**后才能运行 levee。UPX 压缩、GOMAXPROCS、GODEBUG、tmpfs、内存/文件系统排查均无效，别再走弯路。取证 VM 已切换该策略，**对外须披露**。
2. **无 root/sudo，系统 sshd 不可用**：sudo 被开发者模式锁死，`dde-control-center` 命令行启动超时。drill 改用**用户态 sshd**：`ssh-keygen` 生成 host/client key，`/usr/sbin/sshd -f ~/vm/ssh/sshd_config -D` 监听 `127.0.0.1:2222`（密钥认证、`UsePAM no`）；levee 侧 credential 用 `--type ssh_key` + `{"username":"deepin","key_path":".../client_key"}`；inventory 端口从 22 改 2222、workflow 的 `cp` 源路径从 `/root/vm` 改 `/home/deepin/vm`。
3. **文件通道**：guest 网络 ens3=10.0.2.15 通；宿主起 `python -m http.server 18080 --directory E:\levee-vm`，guest `curl http://10.0.2.2:18080/...` 下发文件；证据回传用宿主 18081 上传服务 `curl -X POST --data-binary @file`。RFB 直发 keysym 时 `:` 等 Shift 符号需用 Shift_L+基础键输入（见 `gtype2.py`）。

口径不变：**这仍是虚拟机，不是裸机**；对外引用必须写「统信 UOS 桌面专业版 V25（2500）× amd64（虚拟机，非物理裸机）」，并附加两条限定：该 VM 为跑未签名二进制已切「允许任意应用」；drill 走用户态 sshd。`LEVEE_AUDIT_HMAC_KEY` 未设，审计摘要为无口令 SHA-256（实验室口径）。License/激活形态未验证。

## 11. 2026-12-04 追加：麒麟 V10 WSL2 用户态复跑（合并 #480/#481/#482 前的基线 `2eb6cc03`）

结论先行：**当前发布候选基线在麒麟 V10 WSL2 用户态能装、能跑、能走完治理链**；但这是 **WSL2 用户态**，不是裸机，不能把 A-4 的「裸机」格勾掉。

- 二进制：`CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags '-s -w'`，sha256 `f00785c9cd1ce67164c6fae5f93ca6f0cc0e2b93466b9316dd0615eae98ff0c8`，源码 `2eb6cc03`。
- guest：Kylin Linux Advanced Server V10 (Sword)，`x86_64`，内核 `6.6.87.2-microsoft-standard-WSL2`，glibc **2.28**，systemd **239**，`is-system-running=running`。
- `levee system doctor`：**healthy**（config/database/permission_matrix 全 OK）。
- 变更：`run-cc60b67051d875ac`，`plan → approve → apply → rollback` 顺序完成；状态 `approved → completed → rolled_back`，回滚 run `rb-d957edb9eec86a67`。
- 目标文件：`v1 → v2 → v1`（三份 `04/05/06` 文件分别为 `v1`/`v2`/`v1`）。
- 快照：`snap-deac17cdbe90313b`；`files/root_tmp_levee-drill-state.txt` 内容为 `v1`，`paths.json` 映射 `/tmp/levee-drill-state.txt`。
- 审计：`audit/verify` `valid=true`、`entriesVerified=3`、`unsealed=0`、`failures=[]`。
- 环境坑（不是产品缺陷）：该 WSL 的 22 端口被 Windows `wslrelay.exe` 占用，Kylin 的 systemd sshd `Bind ... Address already in use`；drill 用独立 `/usr/sbin/sshd -p 2222` 并以 `--port 2222` 完成。若在真机上跑，不要照搬这个端口，先做端口归属预检。

边界不变：**WSL2 用户态 ≠ 裸机**；A-4 的四环境安装演练仍未完成，平台矩阵「麒麟/统信 × amd64（裸机）」不因本节改状态；这次只证明当前 master 的二进制与治理链在该用户态可运行。

## 12. 2026-12-04 追加：收口批合并后的复跑（代码基线 `899fe2a8`）

结论先行：把 #480（Windows 插件沙箱 Job Object 硬限额）、#481（gRPC 原生端口限流）与 #482（租户列表 SQL 下推）合并进候选后，同一麒麟 V10 WSL2 用户态仍能装、能跑、能走完治理链。**WSL2 用户态 ≠ 裸机，A-4 仍未完成。**

- 二进制：`CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags '-s -w'`，sha256 `a21bacb796b31a7c6f50f8d7167019fdb27361e13c116aae168707586c6aaec3`。该 sha 由 `6db29a5c` 与 `899fe2a8` 两次独立构建得到（#493 只改测试载体与 CHANGELOG，生产二进制逐字节相同）。
- guest：Kylin Linux Advanced Server V10 (Sword)，`x86_64`，内核 `6.6.87.2-microsoft-standard-WSL2`，glibc **2.28**，systemd **239**，`is-system-running=running`。
- `levee system doctor`：**healthy**（config/database/permission_matrix 全 OK）。
- 变更：`run-996874e2f558e0ea`，`plan → approve → apply → rollback` 顺序完成；状态 `approved → completed → rolled_back`，回滚 run `rb-c3e3b4d20c0033e1`。
- 目标文件：`v1 → v2 → v1`（`04/05/06` 文件分别为 `v1`/`v2`/`v1`）。
- 快照：`snap-a96ec604c89933fe`；`files/root_tmp_levee-drill-state.txt` 内容为 `v1`，`paths.json` 映射 `/tmp/levee-drill-state.txt`。
- 审计：`audit/verify` `valid=true`、`entriesVerified=3`、`unsealed=0`、`failures=[]`。
- 环境坑（不是产品缺陷）：同 §11，该 WSL 的 22 端口被 Windows `wslrelay.exe` 占用；drill 走独立 `/usr/sbin/sshd -p 2222`，以 `--port 2222` 完成。

边界不变：**WSL2 用户态 ≠ 裸机**；A-4 的四环境安装演练仍未完成，平台矩阵「麒麟/统信 × amd64（裸机）」不因本节改状态；这次只证明收口批合并后的候选二进制与治理链在该用户态可运行。

## 13. 2026-12-05 追加：发布资产（v1.27.0-rc.1 linux/amd64）复验

结论先行：**已发布的 Release 资产本身能装、能跑、能走完治理链**，不是只验本地构建。仍是 WSL2 用户态，不是裸机。

- 资产：`levee_1.27.0-rc.1_linux_amd64.tar.gz`（GitHub Release），`checksums.txt` 对应行 `1d57e8b27ee0dfdffdb48b54eeab9d6768f716b333cb0283e0e793a91772d13d` 校验 **OK**；解包 ELF 为静态 x86-64。
- 二进制：goreleaser 构建，sha256 `5f221399b41bed2388ed5c6a0bf40721b65e8bfb1e986465d1c699df5df742a6`；`levee version` = `1.27.0-rc.1`，commit `cbb3c812754ea9954037207cd5d0e70a59e4bd21`，build `2026-12-04T20:51:44Z`，go1.26.11。
- guest：同 §11/§12（Kylin Linux Advanced Server V10 (Sword)，`6.6.87.2-microsoft-standard-WSL2`，glibc 2.28，systemd 239，`is-system-running=running`）。
- `levee system doctor`：**healthy**；变更 `run-64495cacf972aed6`，状态 `approved → completed → rolled_back`，回滚 run `rb-066f27fc17e44dc7`；目标文件 `v1 → v2 → v1`；快照文件内容 `v1`；`audit valid=true entriesVerified=3 unsealed=0`。
- 边界不变：**WSL2 用户态 ≠ 裸机**；A-4 仍未完成。本节只证明**发布出来的 tarball** 与同一治理链在该用户态可运行。

## 14. 2026-12-06 追加：v1.26.1 → v1.27.0-rc.1 升级验证（SQLite）

结论先行：**用 v1.26.1 发布二进制建库并产生真实变更/审计数据后，v1.27.0-rc.1 发布二进制在同一个库上完成 v10→v13 迁移，旧数据与审计链保持有效，并能继续创建/执行/回滚新变更**。仍为 WSL2 用户态，不是裸机；**只覆盖 SQLite**，PostgreSQL 升级由 CI 的真实 PG 迁移测试覆盖，本节不外推。

- v1.26.1 资产：`levee_1.26.1_linux_amd64.tar.gz`，`checksums.txt` 行 `e5c783e1b7d9670a3751baa3d4c70645e8c19c9b22579461cae8c85ec70e4a45` **OK**；解包二进制 sha256 `fbf4848c28c270573af6025d1fc949b88b9879790a043659831905f82d53ef93`，`levee version`=`1.26.1` / commit `700af73`。
- 旧版建库+数据：同一 Kylin WSL2 用 v1.26.1 跑 drill，`run-4a32560bd69ce875` `approved → completed → rolled_back`，目标 `v1→v2→v1`；库 `schema_version` 只有 v10，`runs=1`、`audit=3`、`steps=2`、`approvals=1`、`targets=1`、`credentials=1`。
- 升级：切到 v1.27.0-rc.1 发布二进制 sha256 `5f221399b41bed2388ed5c6a0bf40721b65e8bfb1e986465d1c699df5df742a6`，`levee system doctor` **healthy**；迁移记录新增 v11/v12/v13，表 14→16（含 `ai_proposal_acceptances`），旧 `runs/audit/steps/approvals/targets/credentials` 计数全部不变；旧 run 仍为 `rolled_back`，`audit verify` `valid=true`。
- 升级后写入：用 RC 在同一库上再跑 drill，`run-fca060e0fd2b30dd` `approved → completed → rolled_back`，目标 `v1→v2→v1`；最终 `runs=2`、`audit=6`、`steps=4`、`approvals=2`，`audit/verify` 链 `valid=true`、`entriesVerified=6`。
- 边界：**WSL2 用户态 ≠ 裸机**；A-4 未完成。SQLite 升级已验证；**PostgreSQL 升级未在本节实跑**（CI 的 PG 迁移/真实库测试是当前证据），不要外推。

## 15. 2026-12-06 追加：跨代跳版升级 v1.23.0 / v1.25.0 → v1.27.0-rc.1（SQLite）

结论先行：v1.23.0（schema **v9**）与 v1.25.0（schema **v10**）两个已发布二进制各自建库并产生真实变更/审计数据后，v1.27.0-rc.1 发布二进制都能在同一库上完成迁移、保留旧数据与审计链，并继续写入新变更。仍为 WSL2 用户态，**仅 SQLite**。

- v1.23.0：资产 `levee_1.23.0_linux_amd64.tar.gz`，checksums 行 `c4e2e8def648a82b6b749790baf081fd972faa26c9d27b345b1dcc0a51425dfd` **OK**；二进制 sha256 `dd23d611e8b835f8992b4d0f42624d987a20191e93f7738ef5e2e1efd3e55925`，version `1.23.0` / commit `f3c1eda`；drill `run-7decb0ea1d910775`（`v1→v2→v1`）；库 `schema_version` 只有 **v9**，`runs=1/audit=3/steps=2/approvals=1/targets=1/credentials=1`。
- v1.23 升级：RC 二进制 sha `5f221399…`，`system doctor` **healthy**；迁移记录新增 v10/v11/v12/v13，表 14→16（含 `ai_proposal_acceptances`），旧计数全部不变，旧 `audit verify valid=true`；RC 同库再跑 `run-d3d3d1268f6937a0`（`v1→v2→v1`），最终 `runs=2/audit=6/steps=4/approvals=2`，`entriesVerified=6 valid`。
- v1.25.0：资产 checksums 行 `b21fef55f68b436ebfc6e5c82b8d733ba2b46b6b6351196c682fed57c3d3478f` **OK**；二进制 sha256 `7f6e91c41b34c6bad9d7da54ea808bd0047f991f9ff73afbc935ca04088108b1`，version `1.25.0` / commit `334bf2c`；drill `run-7824c4e433d17cb1`；库 `schema_version` 也是 **v10**（与 v1.26.1 同代）。升级→v13、旧数据/审计不变；RC 续写 `run-e2ee9baf979a35cd`，最终 `runs=2/audit=6`、`entriesVerified=6 valid`。
- 边界：**WSL2 用户态 ≠ 裸机**；A-4 未完成。**仅 SQLite**；PostgreSQL 升级仍以 CI 的真实 PG 迁移测试为证据，本节不外推。

## 16. 2026-12-07 追加：PostgreSQL 升级 v1.26.1 → v1.27.0-rc.1

结论先行：**PostgreSQL 形态也完成了「旧版建库+真实数据 → RC 迁移 → RC 继续写入」**。使用独立 `postgres:16.16` 容器，单容器测试环境，不是生产 HA，也不是裸机。

- 旧版：v1.26.1 发布二进制在 `postgres:16.16` 上 `system doctor` 建库；PG `schema_version=v10`、14 张表；用 drill 模板/凭据/目标创建并跑 `run-48487deaf166f509`（`approved → completed → rolled_back`，目标 `v1→v2→v1`），`runs=1/audit=3`，`audit verify valid=true`。
- 升级：切 v1.27.0-rc.1 发布二进制，doctor **healthy**；PG 迁移记录新增 v11/v12/v13，表 14→17（新增 `calendar_windows`、`change_idempotency`、`ai_proposal_acceptances`），旧 `runs/audit` 计数不变，旧 run 审计仍 `valid=true`。
- 升级后写入：RC 在同一 PG 库跑 `run-c4d9c9b8d8880ed3`（`v1→v2→v1`）；最终 `runs=2/audit=6`，`audit/verify valid=true entriesVerified=6`。
- 边界：**postgres:16.16 单容器，不是生产 HA/主备/共享存储**；A-5 多节点浸泡仍未完成；A-4 裸机仍未完成。SQLite 侧见 §14/§15，PG 与 SQLite 不是同一证据。

## 17. 2026-12-21 追加：升级验证 v1.26.1 → v1.27.0-rc.3（SQLite + PostgreSQL，发布 tarball）

结论先行：**带 `LEVEE_AUDIT_HMAC_KEY` 的 v1.26.1 旧库升级到 rc.3 后，历史裸 HMAC 审计行逐字保留、新审计按当前 key epoch 正常封链，旧/新变更均完成 `approved → completed → rolled_back` 且 `audit verify` valid**。本节的 SQLite 与 PostgreSQL 演练均在一次性 Debian bookworm 容器 / `postgres:16` 单容器中运行（不是 Kylin WSL2、不是裸机、不是生产 HA）。

- 发布资产：`levee_1.27.0-rc.3_linux_amd64.tar.gz` checksums **OK**；解包二进制 sha256 `e3f9dff5f4e8684d658ee9f0103f1d8e4c4337ef043f85c4b1cbd51c15257480`；`levee version` = `1.27.0-rc.3` / commit `cae9a3cb5fd923a2eb86cee3415aa0c798b0b65e` / go1.26.12。SSH 目标为一次性容器，credential 经 `secret add --value-stdin` 写入，known_hosts 固定。
- SQLite：v1.26.1 发布二进制建 keyed 库（`schema_version=v10`，4 条裸 HMAC 审计）并跑 `run-43997beff092854e`（`rolled_back`）；rc.3 发布二进制 `system doctor` **healthy**，迁移 v10→**v17**（新增 `idx_audit_unsealed` 部分索引），旧 4 条 hash 逐字未变、旧 run `audit verify` `Valid: true`；同一库新跑 `run-aabe238560b8bb59`（`completed → rolled_back`，rollback run `rb-66b188f069450d84`），`audit verify` `Valid: true`；最终 8 条审计 `0` 未封（前 4 条裸 HMAC + 后 4 条 `k` 前缀）。
- PostgreSQL：v1.26.1 发布二进制在 `postgres:16` 建 keyed 库（`schema_version=v10`，4 条裸 HMAC 审计）并跑 `run-3f31b48770af1d1d`（`rolled_back`）；rc.3 发布二进制 `system doctor` **healthy**，迁移 v10→**v16**（新增同名部分索引），旧 4 条 hash 逐字未变；同一库新跑 `run-2815a4aa213cd928`（`completed → rolled_back`，rollback run `rb-d8598163157c8433`），最终 8 条审计 `0` 未封（2 条 run 均 `rolled_back`）。
- 回归背景：v1.27.0-rc.2 在上述 keyed SQLite 旧库上升级后，新审计写入报 `audit: hash chain seal failed: record content no longer matches the hashes it was sealed with`（`Seal`/`SealTail` 用新 `k` 前缀公式比对 pre-epoch 裸 HMAC 行），4 条新审计 `curr_hash` 为空；rc.3 的修复见 PR #632 与 `internal/audit/auditchain_legacy_seal_test.go`，并在受损旧库上复验：旧行不变、未封行全部补封、后续变更正常。
- 边界：**容器运行 ≠ 裸机/信创硬件证据**；A-4 四环境安装、A-5 多节点 4–6 周浸泡仍未完成；PostgreSQL 为单容器、无 HA；本节不外推生产 HA 或容量承诺。

## 18. 2026-12-21 追加：rc.3 发布资产交付面验收（离线 systemd 容器 + MySQL pilot）

- 离线安装/升级（官方 workflow `offline-baremetal-drill`，run [50693405660](https://github.com/Levango7/Levee/actions/runs/50693405660)，`v1.26.1` → `v1.27.0-rc.3`）**success / `acceptance=PASS`**：容器 `--network none`；旧 release 用其自身 config 模板安装并重跑幂等，再升级到 rc.3；`old-installed-version=1.26.1`、`new-installed-version=1.27.0-rc.3`；old/new `doctor=ok`、`healthz-ok,ui-ok`；`old-rerun-config-preserved` 与 `upgrade-config-preserved` 同为 `04ac7a1a2349dfc3a86711b2b83008d069365ff5a10de0974f658bcdf3d20297`；`persistent-sentinel=offline-acceptance-sentinel`。仍是容器化发行版验收，不是物理裸机。
- MySQL pilot demo（`deploy/pilot-mysql`，rc.3 发布资产 `levee_1.27.0-rc.3_linux_amd64.tar.gz` 解包二进制，sha256 `e3f9dff5…`）：`run-a010505a82accf8b` 完成 `plan → 双人审批 → apply → rollback → audit verify/export`；`after apply: rollout_batch_columns=1 rows=2` → `after rollback: rollout_batch_columns=0 rows=2`；`Status: rolled_back`；`audit verify Valid: true`；`PILOT_MYSQL_DEMO_PASS run_id=run-a010505a82accf8b`。环境为 WSL Ubuntu 24.04 + Docker Desktop；本机宿主 3306 被无关容器占用，演练用临时 compose override 将 db 宿主端口映到 13306（容器内 `db:3306` 与 target `127.0.0.1:2222` 不变，仓库 fixture 未修改）；仍不是设计伙伴真实非生产库试点。

## 19. 2026-12-24 追加：升级验证 v1.26.1 → v1.27.0-rc.4（SQLite + PostgreSQL，发布 tarball）

结论先行：**带 `LEVEE_AUDIT_HMAC_KEY` 的 v1.26.1 旧库升级到 rc.4 后，历史裸 HMAC 审计行逐字保留、新审计按当前 key epoch 正常封链，旧/新变更均完成 `approved → completed → rolled_back` 且 `audit verify` valid**。本节演练环境与 §17 相同：控制端为 WSL Ubuntu 24.04，SSH 目标为一次性容器（`127.0.0.1:2222`，宿主发布端口），SQLite 落盘在控制端、PostgreSQL 为一次性单容器（`postgres:16` 镜像，`127.0.0.1:15432`）。

- 发布资产：`levee_1.27.0-rc.4_linux_amd64.tar.gz` checksums **OK**；解包二进制 sha256 `e36dea9d824cfc1db6384c673de1ce296673fba80b7a412e267e0645331ab795`；`levee version` = `1.27.0-rc.4` / commit `3dd8b30ed4feac29792bb2f7443b1211e8965bf8` / go1.26.12。
- SQLite：v1.26.1 发布二进制建 keyed 库（`schema_version=v10`，3 条裸 HMAC 审计）并跑 `run-fe25bc85aed711b7`（`rolled_back`）；rc.4 发布二进制 `system doctor` **healthy**，迁移记录逐级 v10→**v17**（`schema_versions=10,11,12,13,14,15,16,17`），旧 3 条 hash 逐字未变、旧 run `audit verify` `Valid: true`；同一库新跑 `run-38c99076d239d0bc`（`completed → rolled_back`），`audit verify` `Valid: true`；最终 6 条审计 `0` 未封（前 3 条裸 HMAC + 后 3 条 `k2630fac2:` 前缀），目标文件 `v1→v2→v1` 三段齐全。
- PostgreSQL：v1.26.1 发布二进制建 keyed 库（`schema_version=v10`，3 条裸 HMAC 审计）并跑 `run-764f15a39d35b34a`（`rolled_back`）；rc.4 发布二进制 `system doctor` **healthy**，迁移记录逐级 v10→**v16**（`schema_versions=10,11,12,13,14,15,16`），旧 3 条 hash 逐字未变；同一库新跑 `run-fca4463b788cede0`（`completed → rolled_back`），`audit verify` `Valid: true`；最终 6 条审计 `0` 未封（2 条 run 均 `rolled_back`），目标文件 `v1→v2→v1` 三段齐全。
- 离线安装/升级（官方 workflow `offline-baremetal-drill`，run [51606890919](https://github.com/Levango7/Levee/actions/runs/51606890919)，`v1.26.1` → `v1.27.0-rc.4`）**success / `acceptance=PASS`**：`old-installed-version=1.26.1`、`new-installed-version=1.27.0-rc.4`；old/new `doctor=ok`、`healthz-ok,ui-ok`；`old-rerun-config-preserved` 与 `upgrade-config-preserved` 同为 `04ac7a1a…`；`persistent-sentinel=offline-acceptance-sentinel`。仍是容器化发行版验收，不是物理裸机。
- **rc.4 的 MySQL pilot demo（真实失败，已定位并修复）**：`deploy/pilot-mysql` 用 rc.4 发布二进制跑 `run-1cda1f96af5e9c06`，`plan → 双人审批 → apply` 成功（`after apply: rollout_batch_columns=1 rows=2`），但**手动回滚报告 `rollback_incomplete`**（`partial rollback: some undo steps failed`）。根因：D-7 自动注入的只读 `<step>__levee_preflight`（`mysql.preflight` EXPLAIN）作为普通 PlanStep 进入计划与回滚账本——它前向成功执行，回滚时因无 rollback spec 被记为 skipped，而 D-2 v2 的证据计数把「前向跑过但无补偿」的 skip 判为补偿缺口，使整体 verdict 失败，尽管 schema undo 与 snapshot restore 都成功。rc.3 无此步故不受影响。修复：preflight 步骤标 `ReadOnly`，回滚引擎对只读步骤记为良性 skip（`read-only step: no side effects to compensate`），不计入补偿缺口；修复随 `v1.27.0-rc.5` 发布并重跑 pilot 验证。**rc.4 不满足「回滚干净」的交付面判据，不是可交付候选。**
- 边界：**容器运行 ≠ 裸机/信创硬件证据**；A-4 四环境安装、A-5 多节点 4–6 周浸泡仍未完成；PostgreSQL 为单容器、无 HA；本节不外推生产 HA 或容量承诺。

## 20. 2026-12-25 追加：升级验证 v1.26.1 → v1.27.0-rc.5（SQLite + PostgreSQL，发布 tarball）

结论先行：**带 `LEVEE_AUDIT_HMAC_KEY` 的 v1.26.1 旧库升级到 rc.5 后，历史裸 HMAC 审计行逐字保留、新审计按当前 key epoch 正常封链，旧/新变更均完成 `approved → completed → rolled_back` 且 `audit verify` valid；rc.4 的 MySQL pilot 回滚误判（`rollback_incomplete`）已在 rc.5 发布二进制上复验为通过**。本节演练环境与 §19 相同（WSL Ubuntu 24.04 控制端 + 一次性 SSH 目标容器 `127.0.0.1:2222` + 单容器 PostgreSQL `127.0.0.1:15432`；因同机 8080 被另一项目容器占用，演练期 serve 的 REST/gRPC 改用 `127.0.0.1:18080`/`127.0.0.1:19090`，不影响被测逻辑）。

- 发布资产：`levee_1.27.0-rc.5_linux_amd64.tar.gz` checksums **OK**；解包二进制 sha256 `cfec13ccf6e3d7bfa6362d2b845e95a91f292046eb8d9785a45a59890980d474`；`levee version` = `1.27.0-rc.5` / commit `f2447c6b6d4d3acd1c4921fa6afcf68a094e9ce1` / go1.26.12。
- SQLite：v1.26.1 发布二进制建 keyed 库（`schema_version=v10`，3 条裸 HMAC 审计）并跑 `run-0c22d856977daa03`（`rolled_back`）；rc.5 发布二进制 `system doctor` **healthy**，迁移记录逐级 v10→**v17**（`schema_versions=10,11,12,13,14,15,16,17`），旧 3 条 hash 逐字未变、旧 run `audit verify` `Valid: true`；同一库新跑 `run-3d8d775d80a34642`（`completed → rolled_back`），`audit verify` `Valid: true`（链级 `entriesVerified=6`、`unsealed=0`）；最终 6 条审计 `0` 未封（前 3 条裸 HMAC + 后 3 条 `k2630fac2:` 前缀），目标文件 `v1→v2→v1` 三段齐全。
- PostgreSQL：v1.26.1 发布二进制建 keyed 库（`schema_version=v10`，3 条裸 HMAC 审计）并跑 `run-28cc206aaad26444`（`rolled_back`）；rc.5 发布二进制 `system doctor` **healthy**，迁移记录逐级 v10→**v16**（`schema_versions=10,11,12,13,14,15,16`），旧 3 条 hash 逐字未变；同一库新跑 `run-0465e75d432f3bca`（`completed → rolled_back`），`audit verify` `Valid: true`（链级 `entriesVerified=6`、`unsealed=0`）；最终 6 条审计 `0` 未封（2 条 run 均 `rolled_back`），目标文件 `v1→v2→v1` 三段齐全。
- 离线安装/升级（官方 workflow `offline-baremetal-drill`，run [51798783391](https://github.com/Levango7/Levee/actions/runs/51798783391)，`v1.26.1` → `v1.27.0-rc.5`）**success / `acceptance=PASS`**：`old-installed-version=1.26.1`、`new-installed-version=1.27.0-rc.5`；old/new `doctor=ok`、`healthz-ok,ui-ok`；`old-rerun-config-preserved` 与 `upgrade-config-preserved` 同为 `04ac7a1a…`；`persistent-sentinel=offline-acceptance-sentinel`。仍是容器化发行版验收，不是物理裸机。
- **MySQL pilot demo（rc.5 发布二进制，修复复验）**：`deploy/pilot-mysql` 用 `levee_1.27.0-rc.5_linux_amd64.tar.gz` 解包二进制跑 `run-56cfc71e2f1bd5b0`（engine run `run-d3a666cea5bf3b8f`，rollback run `rb-754e8dd88eecd523`）：`plan → 双人审批 → apply → rollback → audit verify/export` 全链路通过；`after apply: rollout_batch_columns=1 rows=2` → `after rollback: rollout_batch_columns=0 rows=2`；`Status: rolled_back`；`audit verify Valid: true`；无 `rollback_incomplete`；`PILOT_MYSQL_DEMO_PASS run_id=run-56cfc71e2f1bd5b0`。环境为 WSL Ubuntu 24.04 + Docker Desktop（compose 经 Docker Desktop socket 运行；因 WSL 相对路径的文件挂载被 Docker Desktop 解析成目录，演练用临时 compose override 把 `seed.sql` 的挂载源改为 Windows 路径形式，仓库 fixture 未修改，override 跑完已删）；仍不是设计伙伴真实非生产库试点。
- 边界：**容器运行 ≠ 裸机/信创硬件证据**；A-4 四环境安装、A-5 多节点 4–6 周浸泡仍未完成；PostgreSQL 为单容器、无 HA；本节不外推生产 HA 或容量承诺。
