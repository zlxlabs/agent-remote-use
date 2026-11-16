# agent-device 0.21.37 安卓真实契约录制（go/no-go 卡 A2）

- producer：已装于节点的 npm 包 `agent-device@0.21.37`，入口 `<HOME>/.aru-agentdevice/node_modules/.bin/agent-device`（未重装、未改生产 `state`/`claims`/`agentdevice.json`）。
- 宿主：macOS 26.7.2 arm64；OpenJDK 21.0.11（Homebrew `openjdk@21`，`/usr/bin/java` 是无 JRE 的 stub，必须设 `JAVA_HOME`）；adb 1.0.41 / 37.0.0；sdkmanager 20.0；Android SDK 根 `/opt/homebrew/share/android-commandlinetools`。
- 模拟器：新装 Android Emulator 37.2.13；系统镜像 `system-images;android-36;google_apis;arm64-v8a` rev 7（选 API 36 是为了与真机 Android 16 / API 36 对齐，优先 `google_apis` 非 playstore）；AVD `aru-android-emu` 设备类型 `pixel_7`（1080×2400、abi arm64-v8a、PlayStore.enabled=no）。
- 真机：USB `device` 状态 1 台、非 `emulator-` 前缀；`ro.build.version.sdk=36`、`ro.product.cpu.abi=arm64-v8a`、Android 16。OEM 为 MIUI；默认输入法在录制前后均为豆包 IME 组件（包名见现场，正文不抄）。
- 所有设备侧命令经 aru 租约 + `exec`（同租约另持 `desktop:cua`，网关要求 exec 必须带桌面类资源）下发；无 SSH。探针专用目录 `<HOME>/.aru-agentdevice-android-probe/{state,claims,work,artifacts}`；`--daemon-transport socket`、`--json`、`AGENT_DEVICE_NO_UPDATE_NOTIFIER=1`、`CI=1`。设备选择一律 `--serial <SERIAL|EMU_SERIAL> --platform android`。
- 会话名 `aru-probe-1`…`aru-probe-5`。

## 录制方法与产物语义

每条录制一个目录（`adapter/agentdevice/testdata/0.21.37-android/{emu,phone}/<编号>-<命令>-<变体>/`），含：

| 文件 | 语义 |
|---|---|
| `argv.json` | 传给 producer 的完整 argv（JSON 数组，argv[0] 为二进制绝对路径） |
| `env.json` | 白名单：`CI`、`AGENT_DEVICE_NO_UPDATE_NOTIFIER`、`AGENT_DEVICE_HOME`、`AGENT_DEVICE_CLAIMS_DIR`、`HOME`、`PATH`、`TMPDIR` |
| `stdout` / `stderr` | producer 原样字节 |
| `rc` | 进程退出码 |
| `files/` + `files/sha256` | screenshot：模拟器提交 PNG；真机**不提交 PNG**，只留 sha256 与契约中的尺寸 |

脱敏（对每个文本文件执行）：

- 模拟器 serial → `<EMU_SERIAL>`；真机 serial → `<SERIAL>`；
- 真机 `device`/`device.name` 产品名 → `<PHONE_NAME>`；
- 节点 home `/Users/<user>` → `<HOME>`；
- macOS 每用户临时目录前缀（绝对路径，`var/folders/<两位>/<哈希>/T`，以斜杠开头）→ `<TMPDIR>`（其后子路径与结尾斜杠保留）。

未替换 PNG 字节。扫描确认不含 aru 设备名、主机名、tailnet、`100.x`、令牌、真实 serial、home 绝对路径。`daemon.json` 未读取入库；`daemon status` 的 credentials 只有变量名列表。

## envelope 与退出码

与 iOS 契约相同：成功 stdout 为缩进 JSON `{"success": true, "data": {...}}` rc=0；失败 `{"success": false, "error": {...}}` rc=1。观察到的退出码 0 / 1 / 137。`open` 成功路径 stderr 仍为 248 字节 Metro 提示。`device status` **拒绝** `--daemon-transport` / `--state-dir`（`INVALID_ARGS`）；路由只靠 env 里的 `AGENT_DEVICE_HOME` / `AGENT_DEVICE_CLAIMS_DIR`。

## 模拟器动作形状

| 录制 | 命令要点 | rc | 要点 |
|---|---|---|---|
| 00-version | `--version` | 0 | stdout `0.21.37\n` |
| 01-open-settings | `open com.android.settings` | 0 | 字段同 iOS，另有 `serial`（无 `device_udid` / `ios_simulator_device_set`）；`platform:"android"`、`target:"mobile"`、`device:"aru-android-emu"`、`selection.bootOccurred:false` |
| 01b-open-contacts | `open com.google.android.contacts` | 0 | 同 01，包名换成联系人 |
| 02-session-state-dir | `session state-dir` | 0 | `stateDir` = `--state-dir` |
| 03-snapshot-i-settings | `snapshot -i` 设置首页 | 0 | 33 nodes；refs `e1`…（命令用 `@eN`）；无 `role`；`type` 为 Android 类名；13 个 `hittable`；可编辑 0。顶层另有 `androidSnapshot{backend,pixelDensity,helperVersion,…}`、`visibility`、`viewport`、`snapshotQuality` |
| 08-snapshot-i-search | 点搜索栏后 | 0 | 5 nodes，含 `android.widget.EditText` `@e2`（editable/focused） |
| 03c-snapshot-contacts | 联系人 | 0 | 16 nodes，含 EditText 与 FAB |
| 04-screenshot-settings | `screenshot <分配路径>` | 0 | `path` 与 argv 逐字一致；`width:1080` `height:2400` `displayRotation:"portrait"`。**无** iOS 的 `logicalWidth`/`logicalHeight`/`pixelDensity`。PNG 1080×2400 已入库 |
| 13-screenshot-search | 同上，搜索屏 | 0 | 同 04；PNG 已入库 |
| 05-get-text | `get text @e3` | 0 | `ref`/`text`/`node{type,label,rect,…}` |
| 06-is-visible | `is visible @e3` | 1 | 与 iOS 同：`INVALID_ARGS` / "is requires a selector expression" |
| 06b-is-visible-selector | `is visible label="Search Settings"` | 0 | `predicate:"visible"` `pass:true` `selector` 回显 |
| 07-press-settle | `press @e2 --settle` | 0 | 打开搜索；`settle.settled` + diff；有 `referenceWidth/Height` |
| 09-fill-search | `fill @e2 "Aru Probe"` | 0 | `message:"Filled 9 chars"` |
| 10-type-append | `type " Contract"` | 0 | `text`/`delayMs`/`message:"Typed 9 chars"`。**无** iOS 的 `textEntryRoute` |
| 11-scroll-down | `scroll down 0.4` | 0 | `backend:"android-helper"` `helperKind:"swipe"` `helperVersion:"0.21.37"` `installReason:"current"` `helperTransport:"persistent-session"` `movement:"unobserved"` `pixels:960`。**无** iOS `keyboardAvoided`。首次滚动会装上游 swipe helper |
| 12-wait-1500 | `wait 1500` | 0 | `{waitedMs:1500}` |
| 14-press-old-ref | mutation 后旧 `@e1` | 1 | 与 iOS 同：expired ref frame；`details.reason:"ref_frame_expired"` `dispatched:"no"` |
| 15-get-old-ref | mutation 后旧 `@e2` | **0** | **与 iOS 不同**：get **成功**并带 `warning`（refs 可能过期，须重新 snapshot）；`text` 仍可读。iOS 15 是 watchdog 失败 |
| 30-back-in-app | `back --in-app` | 0 | `{action:"back", mode:"in-app", message:"Back"}` |
| 30b-back | `back`（不带 flag） | 0 | **仍返回 `mode:"in-app"`**，不是 system |
| 31-session-list | `session list` | 0 | `sessions[]` 含 `name/address/sessionStateDir/runnerLogPath/platform/target/device/id/createdAt` |
| 32-device-status | `device status --serial --json` | 0 | `claims[1]` `classification:"live"` `deviceKey:"local:android:none:<EMU_SERIAL>"` `device.kind:"emulator"` `device.platform:"android"` `hiddenStaleClaims:0` |
| 33-device-status-stale | `--stale` | 0 | 无 stale 时 `{"claims":[]}`（无 `hiddenStaleClaims` 键） |
| 34-open-s2-conflict | 另 session open | 1 | `DEVICE_IN_USE` 与 iOS 同文案 |
| 35-close-success | `close` | 0 | `Closed: aru-probe-1` |
| 36-close-again | 重复 close | 1 | `SESSION_NOT_FOUND` / "No active session" `details.dispatched:"unknown"` |
| 37-device-status-post-close | close 后 | 0 | `claims:[]` `hiddenStaleClaims:0` |
| 38-open-probe2 | 新 session | 0 | 同 01 |
| 39-cross-session-ref | probe-2 无 snapshot 用旧 ref | 1 | `INVALID_ARGS` / "No snapshot in session. Run snapshot first." |
| 39c-cross-session-ref-oob | `@e74` | 1 | `COMMAND_FAILED` / "Ref @e74 not found" `reason:"ref_not_found"` |
| 40-udid-on-android | snapshot 传 `--udid <EMU_SERIAL>` | 1 | `INVALID_ARGS`：session 已绑定 android 设备，但 snapshot 选了 `--udid`（即使值等于 serial）。**安卓不得传 `--udid`** |
| 44-wait-killed-cli | `wait 60000` 中 SIGKILL | 137 | stdout/stderr 空 |
| 45/46/49 | 杀 CLI 后 status/list/close | 0 | claim 仍 `live`，session 仍在，close 成功 —— 与 iOS 探针 a 同 |
| 47-daemon-status | `daemon status --state-dir --json` | 0 | `state:"running"` `ownership:"detached"` `version:"0.21.37"` `transport:"socket"`；plugins 仅变量名 |
| 50-close-after-daemon-kill | 杀 daemon 后 close | 1 | `SESSION_NOT_FOUND`；stderr `Replaced unreachable daemon (pid …, v0.21.37) in <HOME>/.../state.` |
| 52/53 after daemon kill | 两视图 | 0 | **与 iOS 52/53 不同**：默认 `claims:[]` `hiddenStaleClaims:0`；`--stale` 也是空数组。owner-process-dead 被上游 reconcile 自愈（issue #131 在安卓上成立） |
| 52b/53b reused | 改 claim `ownerPid=1` | 0 | 默认 `claims:[]` `hiddenStaleClaims:1`；`--stale` 一条 `classification:"owner-process-reused"` `owner.session:"aru-probe-5"` |
| 54-device-release-stale | `device release --stale --serial` | 0 | 四数组；**reused 被 refused**（`status:"refused"` `reason:"owner-pid-reused"`），released 为空。与 iOS 释放 owner-process-dead 不同 |
| 55/55b | release 后两视图 | 0 | 默认仍 hidden=0/1（拒绝释放所以 stale 仍在）；`--stale` 仍 1 条 reused |
| 59-daemon-stop | `daemon stop --state-dir` | 0 | 活 daemon：`stopped:true` `mode:"graceful"` `clean:false`。对已停 daemon 再 stop 是 `stopped:false` `mode:"not-running"`（未单独入库） |

## 真机动作形状

open / screenshot / wait / back / session list / device status / close / type 可在无 helper APK 时成功。snapshot / is-selector / press / fill / scroll 依赖 `com.callstack.agentdevice.snapshothelper`，本机 `adb install` 返回 `INSTALL_FAILED_USER_RESTRICTED: Install canceled by user`（MIUI「通过 USB 安装」未开，无对话框可点）。helper **未**装上（`pm list packages` 无 callstack）；还原时无需卸载。

| 录制 | rc | 要点 |
|---|---|---|
| 00-version | 0 | 同 emu |
| 01-open-settings | 0 | `device:"<PHONE_NAME>"` `id`/`serial` 均为 `<SERIAL>` |
| 01b-open-settings-test-ime | 0 | `--test-ime` **open 成功**；默认输入法仍是原 IME（未切换）。open 的 data 键集与不带 flag 相同，无独立 ime 字段 |
| 03-snapshot-i-settings | 1 | `COMMAND_FAILED`；`details.packageName:"com.callstack.agentdevice.snapshothelper"` `adbFailure:"install_failed"` `androidSnapshotHelperInstallFailure:true` `dispatched:"no"` |
| 04-screenshot-settings | 0 | `path` 等于分配路径；1200×2670 portrait。PNG **不入库**；sha256 见 `files/sha256` |
| 05-get-text / 07-press / 09-fill / 09b-fill | 1 | snapshot 失败导致无 frame：`INVALID_ARGS` / "No snapshot in session. Run snapshot first." |
| 06-is-visible | 1 | 同 emu：裸 ref → selector 要求 |
| 06b-is-visible-selector | 1 | 走 snapshot helper，同 03 的 USER_RESTRICTED |
| 10 / 10b type | **0** | **不需要 snapshot、不需要 `--test-ime`**：往当前焦点打字，`Typed 9 chars`。真机上这是副作用通道 |
| 11-scroll-down | 1 | 同 helper 安装失败 |
| 12-wait-1500 | 0 | 同 emu |
| 30 / 30b back | 0 | 两者都是 `mode:"in-app"` |
| 32-device-status | 0 | `device.kind:"device"`（真机，不是 emulator）；`deviceKey:"local:android:none:<SERIAL>"` |
| 35/36 close | 0/1 | 同 emu |
| 40-udid-on-android | 1 | 同 emu 的 `--udid` 拒绝，文案带 `<PHONE_NAME>` 与 `<SERIAL>` |

`--test-ime` 结论（待验证前提 3，以实测为准）：在这台未授权 USB 安装的 MIUI 真机上，open 带 `--test-ime` **不会**切换输入法、**不会**让 fill 变得可用；type 本来就不依赖测试输入法。模拟器默认测试 IME，fill/type 均成功。录完已 `ime set` 回原输入法，`settings get secure default_input_method` 与开工前一致。

## 崩溃与回收（模拟器）

- **杀 CLI**：daemon/session/claim 存活，可 close。与 iOS 同。
- **杀 daemon**：下一次 CLI 替换死 daemon（stderr 如上）；close 报 `SESSION_NOT_FOUND`；**owner-process-dead 立即自愈**，两视图都空（#131）。iOS 卡 A 的 52/53 `hiddenStaleClaims:1` / `owner-process-dead` 在本卡安卓上**复现不到**。
- **owner-process-reused**（按手工清单第 6 节改 `ownerPid=1`）：默认隐藏、`--stale` 可见。`device release --stale` **拒绝**释放（`reason:"owner-pid-reused"`），不能靠这条命令清掉。适配器回收必须把 reused 当残留。
- 晚到副作用：本卡未测 mutation 在途被杀。type 在真机上即使 snapshot 失败也会向焦点注入字符。

## 安装体积与模拟器启动

- SDK 安装前 529560 KB，安装 emulator + platform 36 + google_apis arm64 镜像后 6423392 KB，**增量 5893832 KB ≈ 5.62 GiB**。`~/.android` 在创建 AVD 后仍约 4 MB（磁盘镜像首次冷启动才长出来）。
- 冷启动：emulator 日志 `Boot completed in 54088 ms`；`sys.boot_completed=1`。无窗口、软件 GLES（API 36 日志：forcing software rendering）。
- LaunchAgent 前提 2：进程由节点 LaunchAgent 下的 `aru exec` + `nohup` 拉起，exec 返回后 qemu **ppid=1**（被 launchd 收养），不再位于节点进程树内；其后稳定运行至本卡 `adb emu kill`。卡 E2 若要「挂在节点树上」不能靠 nohup 脱离。

## go/no-go 结论

**模拟器：go（窄 MVP 可行）。真机 UI 树：no-go，直到设备允许 USB 安装上游 helper APK。**

逐项回答卡面验收问题：

1. **每条动作的 JSON 是否稳定可解析、与 iOS 的差异？** 模拟器成功/失败 envelope 稳定。主要差异：`serial` 替代 `device_udid`；`deviceKey` 为 `local:android:none:<serial>`；snapshot 多 `androidSnapshot`；screenshot 无 logical/pixelDensity；type 无 `textEntryRoute`；scroll 走 android-helper；**get 对过期 ref 成功+warning**（press 仍拒绝）；不带 flag 的 `back` 仍是 in-app；`--udid` 在已绑定的安卓 session 上直接 `INVALID_ARGS`。真机 snapshot/press/fill/scroll/is-selector 未得到成功形状，只有 helper 安装失败与 no-snapshot 失败。
2. **screenshot `data.path` 是否等于分配路径？** 是。emu 两次、phone 一次，basename 与 argv 一致；emu PNG 1080×2400、phone 1200×2670（仅 sha256 入库）。
3. **close 成功 / 重复 close / no-daemon？** 成功与重复 close 与 iOS 同。杀 daemon 后 close = iOS 50（`SESSION_NOT_FOUND` + Replaced unreachable daemon），不是 50d 的 rc=0 `source:"no-daemon"`。
4. **claim 两视图？** live 可解析。daemon 死后 **不会**留下 owner-process-dead（#131）。reused 默认隐藏、stale 可见，且 `release --stale` 拒绝。
5. **真机文本输入是否需要 `--test-ime`？** 本机未能启用测试输入法。fill 因无 snapshot 失败；type 不需要 `--test-ime` 也会成功打字。适配器在未装 helper 的真机上不得把 type 当「已定位到目标输入框」。
6. **模拟器在 LaunchAgent 下是否稳定与耗时？** 从 LaunchAgent exec 拉起后可稳定跑；冷启动约 54 s；脱离 exec 后 ppid=1。
7. **安装体积？** 约 5.62 GiB（emulator + API 36 google_apis 镜像 + platform 36）。AVD `aru-android-emu` 已保留给卡 E2。

实现红线（给 C2）：

1. 安卓设备选择只允许 `--serial` + `--platform android`，禁止把 `--udid` 传给安卓 session。
2. `is` 只收 selector；`get` 在安卓上对过期 ref **不会**失败，适配器要以 `refsGeneration` / 新 snapshot 为准，不能看 get 的 rc。
3. stale 判空闲必须两视图；reused 不能靠 `device release --stale` 清掉。
4. 真机 target 在 helper 装不上时，snapshot/press/fill/scroll 不可用；screenshot/open/type/wait/back/close 仍可用。type 有焦点副作用。
5. `device status` 不要传 `--state-dir` / `--daemon-transport`。
6. stderr 非空不是失败（open 的 248 字节 Metro；close 替换死 daemon）。

## 未入库的脚手架

去重未提交：设置首页 snapshot 的 probe-2 再拍、搜索 snapshot 的 03b 副本、重复 open/close、重复 daemon status。真机 settings PNG 不提交。`device status` 误带 `--state-dir` 的失败条只在本文说明，未入库。

模拟器上自动安装且随 AVD 保留（E2 用）：`com.callstack.agentdevice.snapshothelper`、`com.callstack.agentdevice.imehelper`。真机未装。

## 现场还原证据

- `~/.aru-agentdevice-android-probe/` 已删除（`test -d` 否）；探针相关 pgrep 0 行。
- 模拟器进程不在；`adb devices` emulator 行 0；真机仍 1 台 `device`。
- AVD `aru-android-emu` 仍在（`emulator -list-avds`）。
- 生产 `~/.aru-agentdevice/{state,claims}` 文件数 21、相对开工基线 added=0 removed=0 changed=0。
- 真机：回到 MIUI 桌面、`am force-stop com.android.settings`、输入法与开工前一致、无 callstack helper 包。
- aru 租约 `released_at` 已落，`reclaim_pending:true`。

## testdata 索引

见 `adapter/agentdevice/testdata/0.21.37-android/emu/`（46 条）与 `phone/`（23 条）。模拟器截图 `04`/`13` 含 PNG；真机 `04` 仅 `files/sha256`。
