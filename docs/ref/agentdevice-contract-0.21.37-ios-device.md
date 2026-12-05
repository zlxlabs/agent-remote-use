# agent-device 0.21.37 iOS/iPadOS 真机契约录制（卡 A，部分完成）

## 结论：BLOCKED-USER（当前 no-go，待一个宿主侧动作后可转 go 的重录）

在 mac-studio 上 `snapshot -i` 被上游预检拒绝：`details.reason = devtools_security_developer_mode_disabled`（Mac 的 `DevToolsSecurity -status` 为 "Developer mode is currently disabled."，注意这是 **Mac 宿主** 的开发者工具安全开关，不是 iPad 上的 Developer Mode，后者为 Enabled）。因此 runner 从未构建、安装，**签名失败形状、iPad 上的 snapshot/get/is/press/fill/type/scroll/wait/screenshot/back、过期 ref、锁屏形状均未录**。

解锁动作（需有权限者执行，本卡未自行执行，因为这是修改宿主安全设置，超出卡面授权）：在 mac-studio 上执行 `sudo DevToolsSecurity -enable`（上游 hint 原文；现场 `sudo -n true` 返回 0，即免密 sudo 可用，但改系统安全开关须主脑/用户决定）。执行后重录余下序列。

已确认可用（不依赖 runner）：`open`（经 devicectl 拉起）、`session list`、`device status`、`close`、`daemon status/stop`；设备在 CoreDevice 下可见（`iosPhysicalDeviceBackend: "coredevice"`、`appleOs: "ipados"`）。

## 宿主与方法

- producer：`<HOME>/.aru-agentdevice/node_modules/.bin/agent-device`，`--version` 为 `0.21.37`；Xcode 27.2（27B52）；`security find-identity -v -p codesigning` 1 个有效身份；iPad mini 6（iPadOS 26.0）USB 有线、已配对。
- 探针目录 `<HOME>/.aru-agentdevice-ios-device-probe/{state,claims,work,artifacts}`；会话 `aru-probe-1`、`aru-probe-2`；全部命令经 aru 租约（单独 `exec` 资源）下发，`--daemon-transport socket --json --state-dir <探针 state>`（`device status` 与 `daemon *` 命令不接受 `--daemon-transport`，按 android 契约的做法裸调并带 `--json`，`daemon *` 只带 `--state-dir`/`--json`）。设备选择 `--udid <UDID> --platform ios`。
- env 白名单与 android 一致，另加 `AGENT_DEVICE_IOS_TEAM_ID=YLZ2C6U7CH`、`AGENT_DEVICE_IOS_BUNDLE_ID=com.zlxlabs.aru.agentdevice.runner`（见 `env.json`，卡 B 须与其逐字一致）。
- 目录结构 `argv.json`/`env.json`/`stdout`/`stderr`/`rc`，脱敏规则同 android 契约：UDID→`<UDID>`、设备名→`<DEVICE_NAME>`、home→`<HOME>`、TMPDIR→`<TMPDIR>`、主机名→`<HOST>`、用户名→`<USER>`。无 PNG（未到截图）。
- 生产 `<HOME>/.aru-agentdevice/{state,claims}` 的条目与 mtime 录前录后逐项一致（未改动）。

## 已录制

| 录制 | rc | 要点 |
|---|---|---|
| 00-version | 0 | stdout `0.21.37\n` |
| 00b-help-physical-device | 0 | `help physical-device` 全文：env 变量（`AGENT_DEVICE_IOS_TEAM_ID`/`AGENT_DEVICE_IOS_BUNDLE_ID`，可选 `..._PROVISIONING_PROFILE`/`..._SIGNING_IDENTITY`）、`details.reason` 枚举（signing_no_development_team、signing_provisioning_profile_missing、bundle_identifier_already_registered、signing_unspecified、devtools_security_developer_mode_disabled、device_developer_mode_disabled、device_developer_disk_image_unavailable、build_failed_unclassified 等）、设备选择 `--device`/`--udid` |
| 01-open-settings | 0 | `open com.apple.Preferences --udid --platform ios` 成功，**不需要 runner**；`startup.durationMs` 367；`platform:"ios"`、`target:"mobile"`、`id`/`device_udid` 为 UDID、`ios_simulator_device_set:null`；stderr 同 android 的 Metro 提示 |
| 03-snapshot-i-settings | 1 | **阻塞点**：`COMMAND_FAILED` / "Developer mode is disabled for Apple development tools"，`details.reason:"devtools_security_developer_mode_disabled"`、`details.devToolsSecurityStatus:"Developer mode is currently disabled."`、`details.dispatched:"no"`；hint 为 `sudo DevToolsSecurity -enable` |
| 31-session-list | 0 | 字段同 ios-sim 形状（含 `device_udid`、`ios_simulator_device_set:null`） |
| 32-device-status | 0 | `deviceKey:"local:apple:ipados:<UDID>"`、`device.kind:"device"`、`device.appleOs:"ipados"`、`device.iosPhysicalDeviceBackend:"coredevice"`、`classification:"live"`、`hiddenStaleClaims:0` |
| 34-open-s2-conflict | 1 | 另一 session 对同一设备 open：`DEVICE_IN_USE`，`retriable:true`，`details.session`/`deviceId`/`deviceName`，`dispatched:"no"`（与 android 34 同形） |
| 60-open-not-installed | 1 | `COMMAND_FAILED` "Failed to launch iOS app: ... CoreDeviceError error 10002"；`details.stderr` 含 "The requested application com.example.nonexistent is not installed"，`details.cmd:"xcrun"` `args:["devicectl","device","process","launch","--device","<UDID>",<bundle>]`，`dispatched:"unknown"`。**与 android 不同**：无 `APP_NOT_INSTALLED` 专用码，需解析 `details.stderr` 才能区分未安装 |
| 35-close-success | 0 | `Closed: aru-probe-1` |
| 36-close-again | 1 | `SESSION_NOT_FOUND` |
| 37-device-status-post-close | 0 | `claims:[]` `hiddenStaleClaims:0` |
| 47-daemon-status | 0 | `state:"running"` `ownership:"detached"` `version:"0.21.37"` `transport:"socket"` |
| 59-daemon-stop | 0 | `stopped:true` `mode:"graceful"` `clean:false` |

## 签名/设备失败形状

- 已录：Mac 宿主 DevToolsSecurity 关闭（03，见上）。该检查**先于**签名/构建，故在它解除前无法录 `signing_*` 形状。
- 未录（标「未录」）：①错误 Team ID 下的签名失败 `details.reason`；②iPad 锁屏下 open/snapshot；首次安装 runner 时「不受信任的开发者」弹窗。均依赖 runner 能启动。
- 已确认形状（open 层）：未安装 bundle 见 60；设备占用见 34。

## 与 ios-sim 形状差异（已观察部分）

- 设备身份：`deviceKey:"local:apple:ipados:<UDID>"`（`appleOs:"ipados"`），`device.kind:"device"`，多 `iosPhysicalDeviceBackend:"coredevice"`。
- open 走 `xcrun devicectl`，不构建 runner（367 ms）；runner 构建/签名推迟到第一条需要读树的命令。
- 未安装 bundle 无专用错误码（见 60）。
- `device status` 与 `daemon *` 拒绝 `--daemon-transport`（同 android）。

## 给卡 B 的约束（当前可依赖）

1. env 注入含 `AGENT_DEVICE_IOS_TEAM_ID`、`AGENT_DEVICE_IOS_BUNDLE_ID`（`env.json` 为证）。
2. 设备选择 `--udid <UDID> --platform ios`。
3. 不得据 open 成功断言真机可操作：需 snapshot 级别预检；`devtools_security_developer_mode_disabled` 应映射为明确的宿主配置错误并原样透出 `details.reason`，不重试。
4. 本契约未覆盖的动作形状（snapshot/press/fill/scroll/screenshot 等）在重录前不得实现。
