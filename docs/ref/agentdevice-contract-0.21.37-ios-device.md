# agent-device 0.21.37 iOS/iPadOS 真机契约录制（卡 A）

## 结论：conditional go

在真 iPad 上，`open`、`snapshot -i`、`get`、`is`（selector）、`press`（含 `--settle`）、`fill`（英文）、`scroll`、`wait`、`screenshot`、`home`、`close`、`device status`、`daemon status/stop` 全部可用且形状稳定可解析。接入 `ios-device` 资源可行，但必须满足以下条件（卡 B 的实现红线见文末）：

1. **`type` 在本机不可用**：即使刚 `fill` 成功，`type` 仍报 `TEXT_INPUT_NOT_FOCUSED`（rc=1），且会触发 runner 重启。文本输入只能走 `fill`。
2. **中文 `fill` 失败**：`TEXT_ENTRY_MISMATCH`（rc=1，`dispatched:"unknown"`）；英文 `fill` 成功。iPad 当前输入法为中文双拼，软键盘节点会大量混入 snapshot。
3. **`back` 在 iPad 分栏设置里无效**：`BACK_SWIPE_NO_CHANGE`（rc=1），需要用 ref 点可见的返回/关闭控件。
4. **签名依赖**：免费 Personal Team 描述文件 7 天过期（当前到期 2026-12-12），过期后 runner 无法启动，需要人在 Xcode 续签。首次装 runner 还需要用户在 iPad 上信任开发者证书（见 03a）。
5. **snapshot 含个人信息**：设置侧栏的标签会带用户姓名、Wi-Fi 名称，Apple Development 证书标签会带 Apple ID 邮箱。节点转发给 Agent 时是否要过滤由产品决定；本仓 fixture 已脱敏（`<PERSON_NAME>`、`<WIFI_SSID>`、`<APPLE_ID>`、`<CERT_ID>`）。

**锁屏形状未录**：需要用户配合锁屏，卡面允许标「未录」。

设备：iPad mini 6，**iPadOS 27.2.1（24B156）**，Developer Mode Enabled，USB 有线；宿主 Xcode 27.2（27B52），Mac `DevToolsSecurity` enabled。本文件全部录制均在 27.2.1 上进行。

## 现场准备（给运维，非产品行为）

1. Mac `DevToolsSecurity` 必须 enabled，否则 snapshot 报 `devtools_security_developer_mode_disabled`（本轮此前阻塞，已由主脑开启，未入库该形状）。
2. Personal Team 下必须登记该设备，否则 `signing_provisioning_profile_missing`（根因只在 runner.log：`Your team has no devices from which to generate a provisioning profile`）。登记方法：用户授权后，在 mac-studio 对 runner 工程运行 `xcodebuild build-for-testing -destination id=<UDID> -allowProvisioningUpdates -allowProvisioningDeviceRegistration DEVELOPMENT_TEAM=YLZ2C6U7CH AGENT_DEVICE_IOS_RUNNER_APP_BUNDLE_ID=com.zlxlabs.aru.agentdevice.runner`（`TEST BUILD SUCCEEDED`）。读回：`~/Library/Developer/Xcode/UserData/Provisioning Profiles/` 下出现 `...runner` 与 `...runner.uitests.xctrunner` 两个 profile，`TeamIdentifier=YLZ2C6U7CH`，`ProvisionedDevices` 含 `<UDID>`，到期 2026-12-12。
3. iPad 上信任开发者证书（设置 → 通用 → VPN 与设备管理），否则 03a。

## 宿主与方法

- producer：`<HOME>/.aru-agentdevice/node_modules/.bin/agent-device`，`--version` 为 `0.21.37`；`security find-identity -v -p codesigning` 1 个有效身份。
- 探针目录 `<HOME>/.aru-agentdevice-ios-device-probe/{state,claims,work,artifacts}`；会话 `aru-probe-1`、`aru-probe-3`（错误 Team 变体；`aru-probe-2` 的 open 被 `DEVICE_IN_USE` 拒绝，未建立）；全部命令经 aru 租约（单独 `exec` 资源）下发，`--daemon-transport socket --json --state-dir <探针 state>`（`device status` 与 `daemon *` 不接受 `--daemon-transport`，按 android 契约做法裸调并带 `--json`，`daemon *` 只带 `--state-dir`/`--json`）。设备选择 `--udid <UDID> --platform ios`。
- env 白名单与 android 一致，另加 `AGENT_DEVICE_IOS_TEAM_ID=YLZ2C6U7CH`、`AGENT_DEVICE_IOS_BUNDLE_ID=com.zlxlabs.aru.agentdevice.runner`（见各 `env.json`，卡 B 须与其逐字一致）。
- 目录结构 `argv.json`/`env.json`/`stdout`/`stderr`/`rc`；脱敏：UDID→`<UDID>`、设备名→`<DEVICE_NAME>`、home→`<HOME>`、TMPDIR→`<TMPDIR>`、主机名→`<HOST>`、用户名→`<USER>`、姓名→`<PERSON_NAME>`、Wi-Fi 名→`<WIFI_SSID>`、邮箱→`<APPLE_ID>`、证书 ID→`<CERT_ID>`。真机不提交 PNG，只留 `files/sha256`（截图 2266×1488，sha256 见该文件）。
- 只对系统「设置」App（`com.apple.Preferences`）操作；唯一的界面状态改动是在设置侧栏搜索框填入「Aru Probe」/「Aru」后点「清除文本」还原（snapshot 读回搜索框为空）。未改任何设置项、未建数据。生产 `<HOME>/.aru-agentdevice/{state,claims}` 在首轮录前录后条目与 mtime 一致。

## 已录制

| 录制 | rc | 要点 |
|---|---|---|
| 00-version | 0 | stdout `0.21.37\n` |
| 00b-help-physical-device | 0 | `help physical-device` 全文：env 变量、`details.reason` 枚举、设备选择 `--udid` |
| 01-open-settings | 0 | `open com.apple.Preferences`，不需要 runner；`startup.durationMs` 约 0.4 s；`platform:"ios"` `target:"mobile"` `id`/`device_udid` 为 UDID，`ios_simulator_device_set:null`；stderr 同 android 的 Metro 提示 |
| 03a-snapshot-untrusted-cert | 1 | **证书未信任**（首次 runner 启动）：`COMMAND_FAILED` / "Runner did not accept connection (xcodebuild exited early)"，**无 `details.reason`**，`details.xcodebuild.exitCode:65`，`details.xcodebuild.stderr` 含 "Developer App Certificate is not trusted" 与 "its profile has not been explicitly trusted by the user"；hint 是通用 "Retry runner startup..."。靠 stderr 文本识别 |
| 03-snapshot-i-settings | 0 | 39 nodes，`refs` 为 `e1`…（命令用 `@eN`），`type` 为 iOS 类名（`Cell`/`Switch`/`SearchField`…）+ `kind`；`hittable`、`rect`、`identifier`；顶层另有 `visibility`（`partial:true`、`reasons:["scroll-hidden-below"]`）、`viewport{1133,744}`、`snapshotQuality{state:"healthy",backend:"tree"}`、`refsGeneration`。本机系统语言中文，标签为中文，identifier 为稳定英文（如 `com.apple.settings.general`） |
| 03b / 03c | 0 | 重复 snapshot，`refsGeneration` 递增 |
| 04-screenshot-settings | 0 | `data.path` 与 argv 分配路径逐字一致；`width:2266` `height:1488`（像素，横屏）。PNG 不入库 |
| 05-get-text | 0 | `get text @e12` → `text:"通用"` + `node{...}` |
| 06-is-visible | 1 | 裸 ref：`INVALID_ARGS` / "is requires a selector expression"（同 android） |
| 06b-is-visible-ambiguous | 1 | `is visible label="通用"` → `AMBIGUOUS_MATCH`（匹配 4 个），`details.candidates[]`；且这次 selector 读取产生了新 frame，使之前的纯 ref 失效（见 07a） |
| 06c-is-visible-selector | 0 | `is visible id="com.apple.settings.battery"` → `predicate:"visible"` `pass:true` `selector` 回显。**iPad 上应使用 `id=` selector** |
| 07a-press-needs-complete-frame | 1 | 06b 之后直接 `press @e12`：`COMMAND_FAILED` / "Ref @e12 needs a complete snapshot"，`details.reason:"plain_ref_requires_complete_frame"`、`scope:[e44..e47]`、`dispatched:"no"`。节点须在 selector 类命令后重新 snapshot |
| 07-press-settle | 0 | `press @e12 --settle`：`x/y`、`targetKind:"ref"`、`refLabel`、`selectorChain[]`、`settle{settled:true,waitedMs≈2.5s,captures:3,diff{summary,lines[]}}`；成功进入「通用」。diff 行内含页面文案（含个人信息，已脱敏） |
| 08-snapshot-i-general | 0 | 39 nodes，右栏为「通用」条目（含「关机」「传输或还原iPad」等危险项，节点不得点按） |
| 08b-snapshot-i-after-back | 0 | back 失败后树不变 |
| 30-back-in-app | 1 | `back --in-app`：`COMMAND_FAILED` / "The back swipe changed nothing."，`details.runner.error.code:"BACK_SWIPE_NO_CHANGE"`。分栏布局下无可返回层级 |
| 17-home | 0 | `home` → `{action:"home",message:"Home"}`；iPad 回主屏 |
| 09-fill-search-en | 0 | `fill @e20 "Aru Probe"`：`message:"Filled 9 chars"`，`targetKind:"ref"`，`refLabel:"搜索"`，`selectorChain`，`resolution{source:"ref",phase:"pre-action",kind:"exact"}` |
| 09b-fill-search-zh | 1 | 中文 `fill "测试"`（selector 目标）：`TEXT_ENTRY_MISMATCH` / "text entry read-back did not match the requested text"，`dispatched:"unknown"`。**中文输入不可行**（中文双拼输入法的组词，回读不一致） |
| 09c-fill-search-en-2 | 0 | 英文 `fill @e17 "Aru"` 成功 |
| 10-type-append / 10e-type-not-focused-first / 10b-type-not-focused-after-zh-fill | 1 | `type`：`TEXT_INPUT_NOT_FOCUSED` / "No focused text input was available for typing."；10b 带 `runnerRestarted:true`、`runnerRestartReason:"runner_readiness_preflight_failed_before_command_send"`、`runnerInvalidatedSessionId`。三次尝试均失败（包括刚 fill 之后），**type 不可用**，仅 fill |
| 10a-snapshot-i-search-en | 0 | 英文填入后：143 nodes（60 KB），含软键盘按键节点（`Other` 字母/符号）、预测词、输入助手栏，搜索结果区「未找到“Aru Probe”的相关结果」。键盘展开时 snapshot 体积约为首页 3.5 倍 |
| 10c-snapshot-i-after-zh | 0 | 中文 fill 失败后搜索框为空（16 KB） |
| 11a-snapshot-i-pre-scroll | 0 | 搜索框已填「Aru」+ 键盘展开状态下的 snapshot（54 KB） |
| 11-scroll-down | 0 | `scroll down 0.4`：`direction`、`amount`、`x1,y1,x2,y2`、`pixels:298`、`durationMs:400`、`movement:"unobserved"`；**无** android 的 `backend/helper*` 字段 |
| 12-wait-1500 | 0 | `{waitedMs:1500}` |
| 14-press-old-ref | 1 | 过期 ref：`COMMAND_FAILED` / "Ref @e106 belongs to an expired ref frame"，`details.reason:"ref_frame_expired"` `scope:"all"` `dispatched:"no"` |
| 15-get-old-ref | 0 | **与 press 不同**：`get` 对过期 ref **成功**，并带 `warning`（UI 可能已变）；`text` 仍可读（同 android） |
| 15b-snapshot-i-fresh | 0 | 取得「清除文本」按钮 ref |
| 16-press-clear-search | 0 | 点「清除文本」清空搜索 |
| 16b-snapshot-i-after-clear | 0 | 搜索框回读为空，现场还原 |
| 31-session-list | 0 | `sessions[]` 含 `device_udid`、`ios_simulator_device_set:null` |
| 32-device-status | 0 | `deviceKey:"local:apple:ipados:<UDID>"` `classification:"live"` `device.kind:"device"` `device.appleOs:"ipados"` `device.iosPhysicalDeviceBackend:"coredevice"` `hiddenStaleClaims:0` |
| 34-open-s2-conflict | 1 | 另一 session 对同设备 open：`DEVICE_IN_USE`，`retriable:true`，`dispatched:"no"` |
| 60-open-not-installed | 1 | `COMMAND_FAILED` "Failed to launch iOS app ... CoreDeviceError error 10002"；`details.stderr` 含 "is not installed"；`details.cmd:"xcrun"` `args:["devicectl","device","process","launch","--device","<UDID>",<bundle>]`，`dispatched:"unknown"`。**无** android 的 `APP_NOT_INSTALLED` 专用码 |
| 35-close-success | 0 | `Closed: aru-probe-1` |
| 36-close-again | 1 | `SESSION_NOT_FOUND` |
| 37-device-status-post-close | 0 | `claims:[]` `hiddenStaleClaims:0` |
| 47-daemon-status | 0 | `state:"running"` `ownership:"detached"` `version:"0.21.37"` `transport:"socket"` |
| 59-daemon-stop | 0 | `stopped:true` `mode:"graceful"` `clean:false` |
| 70-open-wrong-team | 0 | 错误 Team ID `AAAAAAAAAA` 下 open 成功（open 不涉及签名） |
| 71-snapshot-wrong-team | 1 | `details.reason:"signing_provisioning_profile_missing"`，runner.log 为 `No Account for Team "AAAAAAAAAA"` |
| 72 / 73 | 0 / 0 | 清理（close、daemon stop） |

## 签名/设备失败形状

| 情形 | 形状 |
|---|---|
| Mac `DevToolsSecurity` 关闭 | `COMMAND_FAILED`，`details.reason:"devtools_security_developer_mode_disabled"`，`dispatched:"no"`（本轮此前现场实录，未入库） |
| Team 下未登记设备 | `signing_provisioning_profile_missing`（此前一轮实录，现已被登记解决；根因仅在 runner.log） |
| Team ID 配错 | 71：同样 `signing_provisioning_profile_missing`；只能靠 runner.log 区分 |
| 开发者证书未信任 | 03a：**无 reason**，靠 `details.xcodebuild.stderr` 文本识别 |
| 未安装 bundle | 60 |
| 设备被占用 | 34 |
| iPad 锁屏 | **未录**（需用户配合锁屏） |

## 与 ios-sim 形状差异

- 设备身份：`deviceKey:"local:apple:ipados:<UDID>"`，`device.kind:"device"`，多 `iosPhysicalDeviceBackend:"coredevice"`；`id`/`device_udid` 均为 UDID。
- `open` 走 `xcrun devicectl`，不构建 runner；runner 的构建/安装/信任推迟到第一条读界面的命令。
- 未安装 bundle 无专用错误码，需解析 `details.stderr`。
- 屏幕为 iPad 分栏：`back` 无效；snapshot 含侧栏与右栏；键盘展开时节点数暴涨。
- `scroll` 响应无 android 的 helper 字段。
- 个人信息（姓名、Wi-Fi 名、Apple ID）出现在系统设置 snapshot 标签里。
- `type` 不可用、中文 `fill` 失败（见结论）。

## 给卡 B 的实现红线

1. env 注入含 `AGENT_DEVICE_IOS_TEAM_ID`、`AGENT_DEVICE_IOS_BUNDLE_ID`（各 `env.json` 为证）；设备选择 `--udid <UDID> --platform ios`，不用 `--serial`。
2. `is` 只收 selector（用 `id=`；`label=` 可能 `AMBIGUOUS_MATCH`）。selector 类命令会使之前的纯 ref 失效，节点应在其后重新 snapshot；节点原有「下发前再读一次界面核对 ref」的做法在此仍适用。
3. `get` 对过期 ref 成功带 warning，`press` 对过期 ref 失败（`ref_frame_expired`，`dispatched:"no"`）；不得靠 `get` 的 rc 判断 ref 有效性。
4. 不暴露 `type`（`ios-device` 的 `device_tools` 里去掉或标不可用）；中文 `fill` 失败按 `TEXT_ENTRY_MISMATCH` 原样返回，`dispatched:"unknown"` 视为可能已部分输入，不自动重试。
5. 签名/设备类失败原样透出 `details.reason`；证书未信任无 reason，须匹配 `details.xcodebuild.stderr` 文本。不重试。匹配文本以本目录真实 fixture 为准。
6. `allowed_apps` 校验在节点下发前；默认 `["com.apple.Preferences"]`。设置内有「关机」「传输或还原iPad」「删除App」等危险项，真机上 `press` 须由调用方自负，节点不能靠 allowed_apps 防住（App 内部操作）。
7. snapshot 体积在键盘展开时可达 60 KB，节点需有上限/截断策略。
8. 描述文件 7 天过期，需在运维文档中写明续签方式（人在 Xcode 点）。
