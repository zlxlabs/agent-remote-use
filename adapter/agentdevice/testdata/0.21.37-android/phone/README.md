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

## 80–111：放弃 claim 的 app-less open 接管复核（#155 方案 E）

这批录制于 `2026-11-17T06:51:45Z`，主序列 session 为 `aru-probe-155e-20261117T065145Z`。前置检查通过：一台 USB 物理设备处于 `device` 状态，另有模拟器但未选用；节点 claims 与探针 claims 均为空。命令使用与 60–75 相同的隔离 state/claims 目录；反例另用一个 state 目录并共用探针 claims 目录。所有目录中的 argv、环境、标准输出、标准错误和返回码均保存；claim 原始 JSON 只替换了 home、serial、手机名和 ownerToken 为占位符。没有安装、卸载 App，也没有采集屏幕或页面内容。

### 80 段：主序列

- **80-open-not-installed**：执行 `agent-device open com.example.nonexistent --timeout 180000 --session aru-probe-155e-20261117T065145Z --serial <SERIAL> --platform android --json --daemon-transport socket --state-dir <HOME>/.aru-agentdevice-android-probe/state`。返回码 1，错误码 `APP_NOT_INSTALLED`。`claim.json` 是失败后的实际 claim 字节：`schemaVersion: 3`、`claimOwnerKind: open-session`，并有数值 `abandonedAtMs`。
- **81-views-after-open-fail**：普通 `device status` 显示一条 `classification: live` 的 claim；`device status --stale` 为空；`session list` 为空。各命令的记录分别在该目录的子目录中。
- **82-foreground-before-no-app-open** 与 **84-foreground-after-no-app-open**：初次采集器的字段解析器未匹配到 Android 输出，文件中为 `UNRESOLVED`，不把它当作设备状态结论。修正解析器后的独立复核见 **108** 和 **110**。
- **83-open-no-app-same-session**：不带 App 参数，在同 state、同 session、同 serial 下执行 `agent-device open --timeout 180000 --session aru-probe-155e-20261117T065145Z --serial <SERIAL> --platform android --json --daemon-transport socket --state-dir <HOME>/.aru-agentdevice-android-probe/state`。返回码 0。保存的 claim 不再有 `abandonedAtMs`；owner session 保持主序列 session。
- **85-views-after-no-app-open**：普通 `device status` 显示一条 live claim，`device status --stale` 为空，`session list` 显示新开的 session。
- **86-plain-close**：同 session 执行 plain `close`，返回码 0。
- **87-views-after-close**：普通与 stale 两种 `device status` 的 `claims` 均为空，`session list` 也为空。close 已移除 claim，因此此处没有 claim 字节可保存。
- **88-claims-directory-after-close**：探针 claims 目录文件列表为空。
- **108-foreground-before-confirmation**、**109-open-no-app-confirmation**、**110-foreground-after-confirmation**、**111-plain-close-confirmation**：针对初次解析器问题，另做一次同设备、同 state 的 app-less open 复核。修正后的查询只输出前台包名：open 前为 `<FOREGROUND_PACKAGE>`，open 返回码 0 后仍为 `<FOREGROUND_PACKAGE>`；没有观察到前台包名变化。close 返回码 0，claim 目录回到空。该复核没有记录屏幕内容。

### 90 段：反例

- **90a-open-not-installed-old-session**：为反例 (a) 建立放弃 claim；对不存在包名的 open 返回 `APP_NOT_INSTALLED`。**91a-views-after-fail** 确认普通视图中有 live claim。
- **92a-open-no-app-different-session**：换成 `aru-probe-155e-a-new-20261117T065145Z` 执行同样的 app-less open，返回码 0，没有拒绝。**93a-views-after-different-session-open** 与其 `claim.json` 显示 owner session 已变为新 session，且 claim 不再含 `abandonedAtMs`。因此满足卡面允许的反例结果「接管后 owner 不再是旧 session」。
- **96a-close-cleanup**：关闭新 owner session，返回码 0。**97a-views-after-cleanup** 的普通/stale 视图均为空，**98a-claims-directory-after-cleanup** 为空。
- **100b-open-no-app-foreign-daemon**：用第二个探针 state 目录、共享同一 `AGENT_DEVICE_CLAIMS_DIR` 执行 app-less open，返回码 0；`claim.json` 记录的 `stateDir` 是第二个 state 目录，且无 `abandonedAtMs`，故这是另一 daemon 的 live claim。
- **102b-open-no-app-contender**：在原探针 state 目录对同设备执行 app-less open，返回码 1、`DEVICE_IN_USE`，详情为 `classification: live`、`DEVICE_CLAIM_LIVE_OWNER`，且 `dispatched: no`。**103b-views-after-contender-open** 仍显示第二个 state 目录拥有 claim；没有被清除。
- **104b-close-foreign-daemon-holder**：在第二个 state 目录关闭 owner session，返回码 0。**105b-views-after-foreign-close** 的普通/stale 视图为空，**106b-claims-directory-after-foreign-close** 为空；**107b-stop-foreign-daemon** 返回码 0 且 `stopped: true`，随后删除了第二个探针 state 目录。

**结论**：方案 E 在 0.21.37 Android 真机上成立；失败 open 产生的放弃 claim 可由无 App open 接管，plain close 后普通视图、stale 视图、session 列表和 claims 文件列表均为空。对这次主序列，前台包名在 app-less open 前后未变。不同 session 同 daemon 会接管并更新 owner；不同 daemon 的 live claim 则拒绝竞争 open，保留原 claim。原始 claim 的脱敏字节见失败后 `80.../claim.json`、同 session 接管后 `83.../claim.json`、换 session 后 `92a.../claim.json` 与 foreign daemon 持有时 `100b.../claim.json`；close 后没有文件，空列表和两个 status 视图证明清理结果。

### v0.21.37 上游源码佐证

- 文档明确 app-less `open` 的用途是持有设备，并展示 `open --platform ... --session ...` 后配对 `close`：[`website/docs/docs/sessions.md` 第 204–215 行](https://github.com/callstack/agent-device/blob/v0.21.37/website/docs/docs/sessions.md#L204-L215)。
- 无位置参数时 `openTarget` 为 `undefined`，仍走新 session 的 `openNewSessionWithDeviceClaim`：[`session-open.ts` 第 357–368、432–447 行](https://github.com/callstack/agent-device/blob/v0.21.37/packages/daemon/src/sessions/session-lifecycle/internal/session-open.ts#L357-L368)。该路径在 [`session-open-execution.ts` 第 527–536 行](https://github.com/callstack/agent-device/blob/v0.21.37/packages/daemon/src/sessions/session-lifecycle/internal/session-open-execution.ts#L527-L536) 申请同一 device claim。
- claim settlement 在 [`device-claim-settlement.ts` 第 120–125 行](https://github.com/callstack/agent-device/blob/v0.21.37/packages/daemon-contracts/src/device-claim-settlement.ts#L120-L125) 将本 daemon 已放弃的 claim 判为 available；同文件第 220–241 行规定「本 daemon」由 stateDir 与 owner 进程身份匹配，并由 `abandonedAtMs` 标记放弃。因此 session 字段可在接管时变更，不同 stateDir 的 live claim 不匹配这条放行条件。
- claim schema 中 `abandonedAtMs` 是可选数值字段见 [`device-claim-record.ts` 第 33–56 行](https://github.com/callstack/agent-device/blob/v0.21.37/packages/daemon-contracts/src/device-claim-record.ts#L33-L56)；放弃操作写入该时间见 [`device-claim-store.ts` 第 691–717 行](https://github.com/callstack/agent-device/blob/v0.21.37/packages/daemon-contracts/src/device-claim-store.ts#L691-L717)。
