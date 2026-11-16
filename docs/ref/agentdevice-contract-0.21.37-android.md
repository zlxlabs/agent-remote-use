# agent-device 0.21.37 安卓真实契约录制（go/no-go 卡 A2）

- producer：已装于节点的 npm 包 `agent-device@0.21.37`，入口 `<HOME>/.aru-agentdevice/node_modules/.bin/agent-device`（未重装、未改生产 `state`/`claims`/`agentdevice.json`）。
- 宿主：macOS 26.7.2 arm64；OpenJDK 21.0.11（Homebrew `openjdk@21`，`/usr/bin/java` 是无 JRE 的 stub，必须设 `JAVA_HOME`）；adb 1.0.41 / 37.0.0；sdkmanager 20.0；Android SDK 根 `/opt/homebrew/share/android-commandlinetools`。
- 模拟器：新装 Android Emulator 37.2.13；系统镜像 `system-images;android-36;google_apis;arm64-v8a` rev 7（选 API 36 是为了与真机 Android 16 / API 36 对齐，优先 `google_apis` 非 playstore）；AVD `aru-android-emu` 设备类型 `pixel_7`（1080×2400、abi arm64-v8a、PlayStore.enabled=no）。
- 真机：USB `device` 状态 1 台、非 `emulator-` 前缀；`ro.build.version.sdk=36`、`ro.product.cpu.abi=arm64-v8a`、Android 16。OEM 为 MIUI；默认输入法在录制前后均为豆包 IME 组件（包名见现场，正文不抄）。A2b 卡已用 root 装入两个 helper 包（安装方式见「真机动作形状」）；A2b 探针目录 `<HOME>/.aru-agentdevice-android-phone-probe/{state,claims,work,artifacts}`、session `aru-probe-1`/`aru-probe-2`。A2c 卡用 root 打开 MIUI「USB 调试（安全设置）」（见下节），press 补录成功。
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

**A2c root 打开「USB 调试（安全设置）」**：MIUI 把 adb/instrumentation 的事件注入与该设置绑定，属性为 `persist.security.adbinput`（机型实测依据：该属性置 1 且不重启 adbd、不断开 USB，`adb shell input tap` 与 agent-device press 的 instrumentation 注入即放行；A2b 时属性与注入同时被拒，属性与行为一致）。打开方式：`su -c "setprop persist.security.adbinput 1"`（persist 属性，重启保留）。无 root 的 MIUI 必须在开发者选项手动打开「USB 调试（安全设置）」，否则 press 被拒（07b 形状）。A2c 开工实测：该属性已是 1（与卡面「未开」预期不符，实测为准；A2b 录制时确实是关闭状态），执行器仍幂等重设一次并验证注入放行，不重启手机、不改其他设置。

**A2b root 安装**：MIUI 禁 USB 安装（无 root 时 `adb install` 返回 `INSTALL_FAILED_USER_RESTRICTED: Install canceled by user`，无对话框可点）。root 通道：`adb push` 到 `/data/local/tmp/aru-a2b/` 后 `su -c "pm install -r -g <apk>"`，snapshot/IME 两个 helper 均 `Success`、`versionName=0.21.37`，装后删除推送目录；全程不改 MIUI 任何系统设置。**无 root 的 MIUI 必须在开发者选项打开「USB 安装」才能装 helper。**上游调用时识别已装 helper（`installedSha256` 与包内 APK 一致），**不尝试重装**。helper APK 相对包根路径：`android/snapshot-helper/dist/agent-device-android-snapshot-helper-0.21.37.apk`、`android/ime-helper/dist/agent-device-android-ime-helper-0.21.37.apk`。

helper 装上后的真机形状（A2b 重录，session `aru-probe-1`/`aru-probe-2`）：

| 录制 | rc | 要点 |
|---|---|---|
| 00-version | 0 | 同 emu（A2 原样保留） |
| 01-open-settings | 0 | `device:"<PHONE_NAME>"` `id`/`serial` 均为 `<SERIAL>`；`startup.durationMs` 真机约 2 s |
| 01b-open-settings-test-ime | 0 | `--test-ime` open 成功，**helper 装上后真的切了输入法**：`default_input_method` 变为 `com.callstack.agentdevice.imehelper/.TestInputMethodService`（A2 时代 helper 未装，不切） |
| 03-snapshot-i-settings | **0** | 32 nodes；`androidSnapshot{backend:"android-helper",pixelDensity:3,helperVersion,helperApiVersion:2,helperTransport:"persistent-session",installReason:"current"}`、`visibility`、`viewport{1200,2670}`、`snapshotQuality.state:"healthy"`。快照把豆包 IME 的候选栏/剪贴板工具条节点也收进来（identifier `com.bytedance.android.doubaoime:id/*`），其 label 一律占位（`<IME_CANDIDATE>`/`<IME_CLIPBOARD>`/`<IME_CLIPBOARD_WORD>`） |
| 04-screenshot-settings | 0 | `path` 等于分配路径；1200×2670 portrait。PNG **不入库**；sha256 见 `files/sha256` |
| 05-get-text | **0** | 同 emu 结构；`node.type` 为 `android.widget.TextView`，text 为系统 UI 文案 |
| 06-is-visible | 1 | 同 emu：裸 ref → `INVALID_ARGS` / "is requires a selector expression" |
| 06b-is-visible-selector | **0** | `predicate:"visible"` `pass:true` `selector` 回显（A2 时 1） |
| 07-press-settle | **0** | **A2c 重录（安全设置打开后）**：`press @e1 --settle` 点首页搜索框成功；`settle.settled:true`、`captures:5`、`waitedMs` 约 1.8 s、`referenceWidth:1200`/`referenceHeight:2670`；`refLabel` 是可点父容器 identifier（`com.android.settings:id/header_view`），不是叶子 TextView。与 emu 07 同构 |
| 07b-press-touch-refused | 1 | **保留，真机独有**：MIUI「USB 调试（安全设置）」未开时的形状（A2b 实录）：helper 已装，tap 走 instrumentation 注入被 MIUI 拒：`COMMAND_FAILED` / "Touch injection was refused"，`details.helper{errorType:"java.lang.IllegalStateException",agentDeviceProtocol:"android-snapshot-helper-v1",helperApiVersion:2}`，`dispatched:"unknown"`。适配器把它当设备策略失败，不得自动重试，也不得把它当成 helper 缺失去重装 |
| 08-snapshot-i-search | 0 | **A2c 重录（press 进入）**：34 nodes。构成：豆包 IME 剪贴板工具条约 14 nodes（bundle 为 IME，label 占位 `<IME_CLIPBOARD>`/`<IME_CLIPBOARD_WORD>`）、settings 搜索历史区约 17 nodes（标题/清空按钮/取消为系统文案保留原文，**历史词 label 一律占位 `<SEARCH_HISTORY>`**——个人内容）、`android.widget.EditText`（`android:id/input`，editable/focused）与取消按钮。press 进入与打字进入的树不同：本版含搜索历史区，A2b 打字进入版是空结果区 |
| 09-fill-no-test-ime | **0** | **A2c 重录（selector 版）**：`fill "id=\"android:id/input\" editable=true" "Aru Probe"` → `Filled 9 chars`、`targetKind:"selector"`、`resolution:{source:"runtime",kind:"unique"}`、无 warning。**真机 press/fill 链路必须用 selector，不用 ref**：豆包 IME 工具条使搜索页视图树在两次 CLI 间漂移（A2c 实测 34→20→25 nodes），跨 CLI 的 `@ref` 按 ref 编号在新树上取节点即错位，且 **fill 会点击它解析到的目标**——A2c 两次 ref 版 fill 均错位，其中一次点击了「清除搜索记录」按钮并清空了用户搜索历史（数据损失，已如实申报）。fill 返回的 `refLabel`/`selectorChain` 是唯一可信命中证据，适配器必须校验；warning「attempting fill anyway」不构成命中证明 |
| 09b-fill-with-test-ime | **0** | `--test-ime` 会话对非 editable 的假输入框（TextView）fill：仍 `Filled 9 chars`，带 `warning: fill target @e2 resolved to "android.widget.TextView", attempting fill anyway.`。fill 的文本通道不走 touch 注入，测试 IME 下对假框也「成功」——适配器不能把 fill rc=0 当「文本一定进了真输入框」 |
| 10 / 10b type | 0 | 不需要 snapshot/ref：往当前焦点打字，`Typed 9 chars`。豆包 IME 下打字会让 MIUI 设置首页假输入框进入搜索页；headless 测试 IME 下同样成功但**不**进搜索页。真机上 type 是副作用通道 |
| 11-scroll-down | **0** | 同 emu：`helperKind:"swipe"` `helperVersion:"0.21.37"` `installReason:"current"` `helperTransport:"persistent-session"` `pixels:672`（A2 时 1；swipe 注入未被 MIUI 拒，与 press 不一致） |
| 12-wait-1500 | 0 | 同 emu |
| 14-press-old-ref | 1 | **A2c 重录**：与 emu 同，`ref_frame_expired`、`dispatched:"no"`——ref 有效性检查在 touch 注入之前（A2b 版 press 被拒时代同一形状，结论不变） |
| 15-get-old-ref | 0 | **新增**：与 emu 同，get **成功** + `warning`，`text` 仍可读 |
| 30 / 30b back | 0 | 两者都是 `mode:"in-app"` |
| 31-session-list | 0 | 同 emu（A2 原样保留） |
| 32-device-status | 0 | `device.kind:"device"`；`deviceKey:"local:android:none:<SERIAL>"`；claim `owner.workspace` 记录 open 时进程 cwd（录制时 cd 到探针 work 目录） |
| 33-device-status-stale | 0 | 无 stale 时 `{"claims":[]}`（无 `hiddenStaleClaims` 键） |
| 35/36 close | 0/1 | 同 emu；`close` **自动把输入法还原**为 open 前的默认输入法（helper 装上后的新行为） |
| 40-udid-on-android | 1 | 同 emu 的 `--udid` 拒绝，文案带 `<PHONE_NAME>` 与 `<SERIAL>`（A2 原样保留） |

`--test-ime` 结论（A2b 实测，替换 A2 的待验证前提 3）：helper APK **装上后**，真机 open `--test-ime` 把默认输入法切到上游测试 IME，`close` 自动还原（`settings get secure default_input_method` 逐时点实测：open 后=测试 IME、fill/type 后=测试 IME、close 后=原输入法）；fill/type 在两种 IME 下都成功。测试 IME 是 headless（无键盘 UI），MIUI 设置首页打字**不触发**进搜索页（豆包 IME 下会）。helper 未装时（A2 时代）`--test-ime` 不切 IME。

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

**模拟器：go（窄 MVP 可行）。真机：go —— root 装上 helper 且 root 打开「USB 调试（安全设置）」（`persist.security.adbinput=1`）后，snapshot/get/is-selector/press/fill/type/scroll/screenshot/open/wait/back/close/device status 全部可用且形状稳定（A2c 补录 press 后全动作齐）。无 root 的 MIUI：helper 装不上（需开发者选项开「USB 安装」）、press 被拒（需开发者选项开「USB 调试（安全设置）」），此时形状见 07b 与 A2 历史记录。真机 fill 必须 selector 化（见 09 行的 ref 错位竞态）。**

逐项回答卡面验收问题：

1. **每条动作的 JSON 是否稳定可解析、与 iOS 的差异？** 模拟器成功/失败 envelope 稳定。主要差异：`serial` 替代 `device_udid`；`deviceKey` 为 `local:android:none:<serial>`；snapshot 多 `androidSnapshot`；screenshot 无 logical/pixelDensity；type 无 `textEntryRoute`；scroll 走 android-helper；**get 对过期 ref 成功+warning**（press 仍拒绝）；不带 flag 的 `back` 仍是 in-app；`--udid` 在已绑定的安卓 session 上直接 `INVALID_ARGS`。真机（A2b 装 helper + A2c 开安全设置）：全部动作成功形状稳定可解析，press 补录成功后与 emu 同构；真机特有差异：豆包 IME 的候选栏/剪贴板节点与设置搜索历史词混进 snapshot（分别占位）、fill 对非 editable 目标也返回成功+warning、真机 fill 必须 selector 化且校验命中（ref 版在搜索页有错位竞态）、close 自动还原输入法；14/15（过期 ref）与 emu 同构。
2. **screenshot `data.path` 是否等于分配路径？** 是。emu 两次、phone 一次，basename 与 argv 一致；emu PNG 1080×2400、phone 1200×2670（仅 sha256 入库）。
3. **close 成功 / 重复 close / no-daemon？** 成功与重复 close 与 iOS 同。杀 daemon 后 close = iOS 50（`SESSION_NOT_FOUND` + Replaced unreachable daemon），不是 50d 的 rc=0 `source:"no-daemon"`。
4. **claim 两视图？** live 可解析。daemon 死后 **不会**留下 owner-process-dead（#131）。reused 默认隐藏、stale 可见，且 `release --stale` 拒绝。
5. **真机文本输入是否需要 `--test-ime`？** helper 装上后 `--test-ime` 会切到上游测试 IME、close 自动还原；fill/type 在两种 IME 下都成功。type 不需要 `--test-ime` 也会成功打字（焦点副作用：豆包 IME 下打字会让 MIUI 首页进搜索页）。适配器不得把 type/fill 的 rc=0 当「已定位到目标输入框」——真机 fill 对非 editable ref 也返回成功。
6. **模拟器在 LaunchAgent 下是否稳定与耗时？** 从 LaunchAgent exec 拉起后可稳定跑；冷启动约 54 s；脱离 exec 后 ppid=1。
7. **安装体积？** 约 5.62 GiB（emulator + API 36 google_apis 镜像 + platform 36）。AVD `aru-android-emu` 已保留给卡 E2。

实现红线（给 C2）：

1. 安卓设备选择只允许 `--serial` + `--platform android`，禁止把 `--udid` 传给安卓 session。
2. `is` 只收 selector；`get` 在安卓上对过期 ref **不会**失败，适配器要以 `refsGeneration` / 新 snapshot 为准，不能看 get 的 rc。
3. stale 判空闲必须两视图；reused 不能靠 `device release --stale` 清掉。
4. 真机 helper 装上且「USB 调试（安全设置）」打开后 snapshot/get/press/fill/scroll 可用；安全设置未开时 press 被拒（`Touch injection was refused`）——适配器把它当设备策略失败，不得自动重试，也不得据此重装 helper。helper 装不上时 snapshot/press/fill/scroll 不可用；screenshot/open/type/wait/back/close 仍可用。type 有焦点副作用。真机 fill 用 selector 不用 ref，且必须校验返回的 `refLabel`/`selectorChain` 确实命中预期节点（fill 会点击解析目标，错位点击有真实副作用）。
5. `device status` 不要传 `--state-dir` / `--daemon-transport`。
6. stderr 非空不是失败（open 的 248 字节 Metro；close 替换死 daemon）。

## 未入库的脚手架

去重未提交：设置首页 snapshot 的 probe-2 再拍、搜索 snapshot 的 03b 副本、重复 open/close、重复 daemon status。真机 settings PNG 不提交。`device status` 误带 `--state-dir` 的失败条只在本文说明，未入库。

A2b 未入库：probe-2 的探索性 type/snapshot/close（explore-*）、重开 probe-1 录 32/33 前后的 open/close、`daemon stop`（形状同 emu 59）、press 被拒后替进搜索页的 type 探针。真机 PNG（1200×2670）不提交，只留 sha256。

A2c 未入库：A2c 探索性 snapshot（首页 32 nodes、fill 前后三次搜索页快照）、两次错位的 ref 版 fill、open/back/close/daemon-stop（形状同 A2b 同名条目）。**08 入库版替换后，A2b 的打字进入版（26 nodes、空结果区）不再保留**；07b 是安全设置未开的唯一实录。

模拟器上自动安装且随 AVD 保留（E2 用）：`com.callstack.agentdevice.snapshothelper`、`com.callstack.agentdevice.imehelper`。真机未装。

## 现场还原证据

- `~/.aru-agentdevice-android-probe/` 已删除（`test -d` 否）；探针相关 pgrep 0 行。
- 模拟器进程不在；`adb devices` emulator 行 0；真机仍 1 台 `device`。
- AVD `aru-android-emu` 仍在（`emulator -list-avds`）。
- 生产 `~/.aru-agentdevice/{state,claims}` 文件数 21、相对开工基线 added=0 removed=0 changed=0。
- 真机：回到 MIUI 桌面、`am force-stop com.android.settings`、输入法与开工前一致、无 callstack helper 包。
- aru 租约 `released_at` 已落，`reclaim_pending:true`。

A2b（root 安装 + 真机补录）还原证据：`~/.aru-agentdevice-android-phone-probe/` 已删除、daemon stop 已执行、探针相关 pgrep 0 行；真机 `am force-stop com.android.settings`、回桌面、输入法与开工前一致、**保留**两个 callstack helper 包（后续正式启用要用）、`/data/local/tmp` 无 aru-a2b 残留；生产 `~/.aru-agentdevice/{state,claims}` 相对开工基线无变化。

A2c（root 开安全设置 + press 补录）还原证据：探针目录已删除（`test -d` 否）、daemon stop `stopped:true`、真机回桌面并 `am force-stop com.android.settings`、输入法与开工前一致（豆包 IME）、**保留**安全设置 `persist.security.adbinput=1` 与两个 callstack helper 包；本卡 session 内 press 只导航不落设置值，但 fill 错位竞态点击过「清除搜索记录」，真机设置搜索历史被清空（唯一副作用，已申报）；生产 `~/.aru-agentdevice/{state,claims}` 相对开工基线无变化。

## testdata 索引

见 `adapter/agentdevice/testdata/0.21.37-android/emu/`（46 条）与 `phone/`（27 条：A2c 替换 07/08/09/14 四条为 press 可用后的形状，07b 保留为安全设置未开实录；A2b 曾替换 19 条失败形状为成功形状并新增 07b/08/14/15，00/31/40 保留 A2 原样）。模拟器截图 `04`/`13` 含 PNG；真机 `04` 仅 `files/sha256`。
