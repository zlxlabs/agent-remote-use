# agent-device 0.21.37 iOS/iPadOS 真机契约录制（卡 A，部分完成）

## 结论：BLOCKED-USER（当前 no-go；一个 Apple 账号侧动作后可转 go 的重录）

设备：iPad mini 6，**iPadOS 27.2.1（24B156）**，Developer Mode Enabled，USB 有线；宿主 Xcode 27.2（27B52），Mac `DevToolsSecurity` 已 enabled。本文件全部录制均在 27.2.1 上进行（26.0 的旧录制已覆盖删除）。

阻塞点：首次构建 runner（`snapshot -i` 触发）签名失败，`details.reason = signing_provisioning_profile_missing`。真正原因只在 `runner.log`（`<HOME>/.aru-agentdevice-ios-device-probe/state/sessions/aru-probe-1/runner.log`）：`Communication with Apple failed: Your team has no devices from which to generate a provisioning profile.`——Personal Team `YLZ2C6U7CH` 名下**还没有注册任何设备**，而 agent-device 以 `-destination generic/platform=iOS` 构建，Xcode 不会自动注册这台 iPad。需用户动作：在 mac-studio 的 Xcode 里用该 Apple ID 对这台 iPad 做一次真机构建/运行（或 Window > Devices and Simulators 里让 Xcode 把设备登记到 Personal Team），使团队下出现设备与开发描述文件后，再重录 03 及之后的动作。本卡没有自行用 `xcodebuild -allowProvisioningDeviceRegistration` 去向用户的 Apple 开发者账号登记设备（外部账号副作用，超出卡面授权）。

因此 iPad 上的 snapshot/get/is/press/fill/type/scroll/wait/screenshot/back、过期 ref、锁屏形状**未录**，runner 首次安装时是否弹「不受信任的开发者」也未能观察到。

已确认可用（不依赖 runner）：`open`（经 devicectl 拉起）、`session list`、`device status`、`close`、`daemon status/stop`。

## 宿主与方法

- producer：`<HOME>/.aru-agentdevice/node_modules/.bin/agent-device`，`--version` 为 `0.21.37`；Xcode 27.2（27B52）；`security find-identity -v -p codesigning` 1 个有效身份；iPad mini 6（iPadOS 27.2.1）USB 有线、已配对。
- 探针目录 `<HOME>/.aru-agentdevice-ios-device-probe/{state,claims,work,artifacts}`；会话 `aru-probe-1`、`aru-probe-3`（`aru-probe-2` 的 open 被 `DEVICE_IN_USE` 拒绝，未建立）；全部命令经 aru 租约（单独 `exec` 资源）下发，`--daemon-transport socket --json --state-dir <探针 state>`（`device status` 与 `daemon *` 命令不接受 `--daemon-transport`，按 android 契约的做法裸调并带 `--json`，`daemon *` 只带 `--state-dir`/`--json`）。设备选择 `--udid <UDID> --platform ios`。
- env 白名单与 android 一致，另加 `AGENT_DEVICE_IOS_TEAM_ID=YLZ2C6U7CH`、`AGENT_DEVICE_IOS_BUNDLE_ID=com.zlxlabs.aru.agentdevice.runner`（见 `env.json`，卡 B 须与其逐字一致）。
- 目录结构 `argv.json`/`env.json`/`stdout`/`stderr`/`rc`，脱敏规则同 android 契约：UDID→`<UDID>`、设备名→`<DEVICE_NAME>`、home→`<HOME>`、TMPDIR→`<TMPDIR>`、主机名→`<HOST>`、用户名→`<USER>`。无 PNG（未到截图）。
- 生产 `<HOME>/.aru-agentdevice/{state,claims}` 的条目与 mtime 录前录后逐项一致（未改动）。

## 已录制

| 录制 | rc | 要点 |
|---|---|---|
| 00-version | 0 | stdout `0.21.37\n` |
| 00b-help-physical-device | 0 | `help physical-device` 全文：env 变量（`AGENT_DEVICE_IOS_TEAM_ID`/`AGENT_DEVICE_IOS_BUNDLE_ID`，可选 `..._PROVISIONING_PROFILE`/`..._SIGNING_IDENTITY`）、`details.reason` 枚举（signing_no_development_team、signing_provisioning_profile_missing、bundle_identifier_already_registered、signing_unspecified、devtools_security_developer_mode_disabled、device_developer_mode_disabled、device_developer_disk_image_unavailable、build_failed_unclassified 等）、设备选择 `--device`/`--udid` |
| 01-open-settings | 0 | `open com.apple.Preferences --udid --platform ios` 成功，**不需要 runner**；`startup.durationMs` 367；`platform:"ios"`、`target:"mobile"`、`id`/`device_udid` 为 UDID、`ios_simulator_device_set:null`；stderr 同 android 的 Metro 提示 |
| 03-snapshot-i-settings | 1 | **阻塞点**：`COMMAND_FAILED` / "xcodebuild build-for-testing failed"，hint "Install/select a valid iOS provisioning profile, or set AGENT_DEVICE_IOS_PROVISIONING_PROFILE."，`details.reason:"signing_provisioning_profile_missing"`，`details.error:"xcodebuild exited with code 65"`，`details.details.stdout` 被截断（`...<truncated>`），完整原因（team 无设备）仅在 runner.log |
| 31-session-list | 0 | 字段同 ios-sim 形状（含 `device_udid`、`ios_simulator_device_set:null`） |
| 32-device-status | 0 | `deviceKey:"local:apple:ipados:<UDID>"`、`device.kind:"device"`、`device.appleOs:"ipados"`、`device.iosPhysicalDeviceBackend:"coredevice"`、`classification:"live"`、`hiddenStaleClaims:0` |
| 34-open-s2-conflict | 1 | 另一 session 对同一设备 open：`DEVICE_IN_USE`，`retriable:true`，`details.session`/`deviceId`/`deviceName`，`dispatched:"no"`（与 android 34 同形） |
| 60-open-not-installed | 1 | `COMMAND_FAILED` "Failed to launch iOS app: ... CoreDeviceError error 10002"；`details.stderr` 含 "The requested application com.example.nonexistent is not installed"，`details.cmd:"xcrun"` `args:["devicectl","device","process","launch","--device","<UDID>",<bundle>]`，`dispatched:"unknown"`。**与 android 不同**：无 `APP_NOT_INSTALLED` 专用码，需解析 `details.stderr` 才能区分未安装 |
| 35-close-success | 0 | `Closed: aru-probe-1` |
| 36-close-again | 1 | `SESSION_NOT_FOUND` |
| 37-device-status-post-close | 0 | `claims:[]` `hiddenStaleClaims:0` |
| 47-daemon-status | 0 | `state:"running"` `ownership:"detached"` `version:"0.21.37"` `transport:"socket"` |
| 59-daemon-stop | 0 | `stopped:true` `mode:"graceful"` `clean:false` |
| 70-open-wrong-team | 0 | `AGENT_DEVICE_IOS_TEAM_ID=AAAAAAAAAA` 下 open 成功（见 `env.json`） |
| 71-snapshot-wrong-team | 1 | 同 03 的 `signing_provisioning_profile_missing`，见上节 |
| 72-close-wrong-team / 73-daemon-stop-wrong-team | 0 / 0 | 清理 |

## 签名/设备失败形状

- 03（真 Team，team 下无设备）：`signing_provisioning_profile_missing`。
- 70/71/72/73（错误 Team ID `AAAAAAAAAA`，daemon 重启后以该 env 运行）：`open` rc=0（open 不涉及签名）；`snapshot -i` rc=1，**与 03 逐字相同的 envelope 与 `details.reason:"signing_provisioning_profile_missing"`**（仅 diagnosticId/requestId/session 不同）；区分只能看 runner.log（`error: No Account for Team "AAAAAAAAAA"`，对比 03 的 "Your team has no devices"）。结论：节点不能靠 `details.reason` 区分「Team ID 配错」与「设备未登记」，须把 reason 原样透出并提示查 runner.log。
- 未录：iPad 锁屏下 open/snapshot（依赖 runner 能启动，且需用户配合锁屏）；首次安装 runner 的「不受信任的开发者」弹窗（runner 未能构建）。
- 已确认形状（open 层）：未安装 bundle 见 60；设备占用见 34。
- 已确认形状（open 层）：未安装 bundle 见 60；设备占用见 34。

## 与 ios-sim 形状差异（已观察部分）

- 设备身份：`deviceKey:"local:apple:ipados:<UDID>"`（`appleOs:"ipados"`），`device.kind:"device"`，多 `iosPhysicalDeviceBackend:"coredevice"`。
- open 走 `xcrun devicectl`，不构建 runner（367 ms）；runner 构建/签名推迟到第一条需要读树的命令。
- 未安装 bundle 无专用错误码（见 60）。
- `device status` 与 `daemon *` 拒绝 `--daemon-transport`（同 android）。

## 给卡 B 的约束（当前可依赖）

1. env 注入含 `AGENT_DEVICE_IOS_TEAM_ID`、`AGENT_DEVICE_IOS_BUNDLE_ID`（`env.json` 为证）。
2. 设备选择 `--udid <UDID> --platform ios`。
3. 不得据 open 成功断言真机可操作：需 snapshot 级别预检；`signing_provisioning_profile_missing` 等 `details.reason` 原样透出，不重试，并提示管理员查 runner.log（Team 配错与设备未登记同 reason）。
4. 本契约未覆盖的动作形状（snapshot/press/fill/scroll/screenshot 等）在重录前不得实现。
