# Android 真机录制说明（agent-device 0.21.37）

本目录的 `60`–`75` 录制针对一次失败的 Android `open`。每个编号目录保留实际执行的 `argv.json`、`env.json`、`stdout`、`stderr` 和 `rc`；路径中的 home、临时目录及设备 serial 已脱敏。所有探针命令都使用隔离的 `AGENT_DEVICE_HOME=<HOME>/.aru-agentdevice-android-probe/state` 与 `AGENT_DEVICE_CLAIMS_DIR=<HOME>/.aru-agentdevice-android-probe/claims`，不使用节点自己的 state/claims。

录制前 `adb devices` 有一台 USB 真机和一台模拟器，均为 `device` 状态；节点 claims 与探针 claims 均为空。测试 session 为 `aru-probe-155-20261117141321`。没有安装或卸载 App，也没有采集屏幕或页面内容。

## 录制结果

- **60-open-not-installed**：`agent-device open com.example.nonexistent --timeout 180000 --session aru-probe-155-20261117141321 --serial <SERIAL> --platform android --json --daemon-transport socket --state-dir <HOME>/.aru-agentdevice-android-probe/state`。返回码 1，`APP_NOT_INSTALLED`。这是实际 agent-device 输出；失败后没有可列出的 active session，但设备 claim 仍存在。
- **61-device-status-after-open-fail**：`agent-device device status --serial <SERIAL> --json`。返回码 0，`claims` 中一条 `classification: live`。owner 包含本次 session、脱敏 workspace、探针 stateDir、pid 和 startTime；`hiddenStaleClaims` 为 0。
- **62-device-status-stale-after-open-fail**：`agent-device device status --stale --serial <SERIAL> --json`。返回码 0，`claims` 为空；该 live claim 不属于 stale 视图。
- **63-session-list-after-open-fail**：`agent-device session list --json --daemon-transport socket --state-dir <HOME>/.aru-agentdevice-android-probe/state`。返回码 0，`sessions` 为空。
- **64-close-after-open-fail**：对同一 session 执行 plain `agent-device close --session aru-probe-155-20261117141321 --serial <SERIAL> --platform android --json --daemon-transport socket --state-dir <HOME>/.aru-agentdevice-android-probe/state`。返回码 1，`SESSION_NOT_FOUND`；close 没有清掉 claim。
- **65-device-status-after-close**：普通 `device status` 仍返回同一条 live claim，owner/session 未变。
- **66-device-status-stale-after-close**：`device status --stale` 仍返回空 `claims`。
- **67-release-help**：按要求录制根命令 `agent-device release --help`。返回码 1，`INVALID_ARGS: Unknown command: release`；根命令没有 `release`。
- **68-agent-device-help**：`agent-device --help`。顶层帮助显示共有 75 条命令和 `agent-device help <command>` 的查阅方式。
- **69-help-commands**：`agent-device help commands`。命令目录显示释放入口是嵌套的 `device status|release`；没有独立 claim-release 或 session-release 命令。
- **70-close-help**：`agent-device close --help`。close 作用于 active session app；帮助明确指出无法确认 cleanup 时 session 和 claim 会保留。它不是对无 session claim 的释放命令。
- **71-session-help**：`agent-device session --help`。只列出 `list`、`state-dir`、`save-script`，没有 release 子命令。
- **72-device-status-help**：`agent-device device status --help`。帮助说明 `release --stale` 仅处理 owner 可证明已死亡的 claim；live 和 uncertain owner 一律 fail closed。
- **73-disconnect-help**：`agent-device disconnect --help`。描述的是断开 remote daemon state、停止 owned Metro companion 并释放 lease，不是本地 session/owner claim 的释放命令。
- **74-daemon-help**：`agent-device daemon --help`。`stop --clean` 面向 daemon 停止及其 retained runner/lease 清理，不是本次 live claim 的 session 级安全释放方式。
- **75-device-release-help**：`agent-device device release --help`。这是有效的嵌套帮助入口，与 72 一致；release 的 selector 只有 platform/device/udid/serial，没有 session 或 owner 选择器，唯一注明的释放动作是 `release --stale`。

## 结论

`device status` 可见一条 `live` claim；`device status --stale` 和 `session list` 都为空。plain close 因 session 不存在返回 `SESSION_NOT_FOUND`，且没有释放该 claim。上游帮助与源码只提供针对可证明 stale owner 的 `device release --stale`，没有只释放当前 session/owner live claim 的公开命令。因此没有对 live claim 执行 stale release，也没有执行其他可能影响 owner 的释放命令。

失败发生后，探针 claims 目录里有一条残留文件；因上游没有可用的安全释放命令，按卡面授权仅删除了探针目录下这一条 claim 文件。收尾确认探针 claims 与节点 claims 均为空。
