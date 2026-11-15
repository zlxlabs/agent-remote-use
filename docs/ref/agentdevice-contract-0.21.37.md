# agent-device 0.21.37 真实契约录制（go/no-go 卡 A）

- producer：npm 包 `agent-device@0.21.37`（`--ignore-scripts=false` 安装于专用前缀），入口为该前缀下 `node_modules/.bin/agent-device`（symlink → `../agent-device/bin/agent-device.mjs`，shebang `env node`）。
- 宿主环境：macOS 26.7.2；Xcode 27.2（Build 27B52，`xcode-select` 默认开发者目录）；node v22.23.5（`/opt/homebrew/bin/node`）；npm 10.9.9；模拟器 runtime 仅 iOS 17.0 一个且可用；设备类型 iPhone 15；全新创建的模拟器（Apple 预置样例联系人、界面语言随宿主为中文）。
- 所有设备侧命令经 aru 租约 + `exec` 资源下发（macOS LaunchAgent 节点进程树），无 SSH 参与执行；每条命令一次 `exec`，无重试。
- 会话名 `aru-probe-1`…`aru-probe-5`；工作目录 `<HOME>/.aru-agentdevice-probe/work`；daemon state `<HOME>/.aru-agentdevice-probe/state`；claims `<HOME>/.aru-agentdevice-probe/claims`。

## 录制方法与产物语义

每条录制一个目录（`adapter/agentdevice/testdata/0.21.37/<编号>-<命令>-<变体>/`），含：

| 文件 | 语义 |
|---|---|
| `argv.json` | 传给 producer 的完整 argv（JSON 数组，argv[0] 为二进制绝对路径），exec 风格传参、不经 shell |
| `env.json` | 白名单环境键：`CI`、`AGENT_DEVICE_NO_UPDATE_NOTIFIER`、`AGENT_DEVICE_HOME`、`AGENT_DEVICE_CLAIMS_DIR`、`AGENT_DEVICE_DAEMON_STARTUP_TIMEOUT_MS`（仅 50d 出现）、`HOME`、`PATH`、`TMPDIR` |
| `stdout` / `stderr` | producer 原样字节 |
| `rc` | 进程退出码 |
| `files/` + `files/sha256` | 仅 screenshot 录制：节点分配路径写出的 PNG 原始字节与 SHA-256 |

harness 语义：固定 env（`AGENT_DEVICE_NO_UPDATE_NOTIFIER=1`、`CI=1`、`AGENT_DEVICE_HOME`、`AGENT_DEVICE_CLAIMS_DIR`）、固定 cwd、每条命令独立进程；`--daemon-transport socket` 与 `--state-dir` 显式进入 argv；设备命令始终显式 `--udid`。

脱敏规则（对每个文本文件 `argv.json`/`env.json`/`stdout`/`stderr` 统一执行，仅此三项替换）：

- 真实 UDID → `<UDID>`；
- 节点用户 home 前缀 `/Users/<user>` → `<HOME>`；
- macOS 每用户临时目录前缀（绝对路径，`var/folders/<两位>/<哈希>/T`，以斜杠开头）→ `<TMPDIR>`（其后的子路径与结尾斜杠保留）。

逐文件脱敏声明：本目录全部 46 个子目录的四个文本文件**均已执行上述替换**；`rc` 为纯数字无需替换；`files/*.png` 为模拟器帧缓冲 PNG 字节，**未做字节替换**（grep 验证不含 UDID/home/主机名/临时目录前缀串；画面仅含新建模拟器自带沙盒内容：Apple 预置样例联系人与本卡输入的探针文本）。全部文件经扫描确认不含 aru 设备名、主机名、tailnet 地址、IP、令牌。`daemon.json`（含 daemon token）从未读取入库；`daemon status` 输出仅含 provider 凭据的**变量名列表**（值为空），已逐条核对。

## envelope 与退出码契约

- 成功：stdout 为缩进 JSON `{"success": true, "data": {...}}`，rc=0。注意是**多行缩进**输出，不是单行。
- 失败：stdout 为 `{"success": false, "error": {...}}`，rc=1，stderr 通常为空。`error` 已观察到的字段：`code`、`message`、`hint`、`diagnosticId`、`logPath`、`diagnosticsRecord:{session, requestId}`、`retriable:true`（仅 watchdog 类）、`details:{dispatched:"unknown"}`（close 类）；字段按错误类出现，不能假定每项都在。
- 退出码仅观察到 0 / 1 / 137（SIGKILL）。存在「rc=0 但语义为未执行」的反例（见 close/no-daemon），不能只认 rc。
- `--json` 输出禁止假定 stderr 为空：`open` 每次在 stderr 附带 248 字节 Metro 提示（见 01/34/38/42/51），属正常成功路径的一部分。

## 生命周期命令形状

| 录制 | 命令要点 | rc | 关键 data / error 字段 |
|---|---|---|---|
| 01-open-contacts | `open <bundleId>`，boot 未发生（模拟器已预先 `simctl boot`） | 0 | `session`、`sessionStateDir`、`runnerLogPath`、`requestLogPath`、`eventLogPath`、`appBundleId`、`selection{reason,source,candidateCount,bootOccurred}`、`startup{durationMs,method,...}`、`platform:"ios"`、`target:"mobile"`、`device`（设备名）、`id`/`device_udid`（=UDID） |
| 02-session-state-dir | `session state-dir` | 0 | `stateDir`（= `--state-dir`，证明 env/flag 路由生效） |
| 31-session-list | `session list` | 0 | `sessions[]`：`name/address/sessionStateDir/runnerLogPath/platform/target/device/id` |
| 32-device-status | `device status`（活 claim） | 0 | `claims[]`：`deviceKey:"local:apple:ios:<UDID>"`、`classification:"live"`、`device{id,appleOs,kind:"simulator",target,name,platform}`、`owner{session,workspace,stateDir,...}` |
| 33-device-status-stale | 同上 `--stale`（无 stale） | 0 | `claims: []` |
| 37-device-status-post-close | close 后 | 0 | `claims:[]`、`hiddenStaleClaims:0` |
| 47-daemon-status | `daemon status` | 0 | `state:"running"`、`pid`、`ownership:"detached"`、`version`、`transport:"socket"`、`plugins[]`（provider/source/credentials.variables 变量名/state） |
| 59-daemon-stop | `daemon stop` | 0 | `stopped:true`、`mode:"graceful"`、`cleanupConfidence:"known"`、`claimsReleased/Orphaned/Superseded/Unattributable` 四数组、`providerReleases{status,released,pending}`、`warnings`、`clean:false` |
| 35-close-success | plain `close`（无 app 位置参数） | 0 | `session`、`message:"Closed: <session>"` |
| 36-close-again-session-not-found | 对已关 session 重复 close | 1 | `SESSION_NOT_FOUND` / `"No active session"`，`details.dispatched:"unknown"` |
| 50-close-after-daemon-kill | daemon 被 SIGKILL 后 close 同名 session | 1 | 同 `SESSION_NOT_FOUND`；**stderr 90 字节：`Replaced unreachable daemon (pid …, v0.21.37)`** —— 下一次 CLI 调用会替换死 daemon 注册并起新 daemon，session 不随 daemon 重启恢复 |
| 50d-close-no-daemon-startup-ceiling | `close` + `AGENT_DEVICE_DAEMON_STARTUP_TIMEOUT_MS=100` 于全新 state-dir（daemon 启动天花板） | **0** | `{"success":true,"data":{"closed":"session","source":"no-daemon"}}` —— **close 绿 ≠ 资源已清**，这是回收判定必须防的假绿 |
| 50b-close-no-daemon | `close` + `--state-dir` 指向常规文件下的路径（注册所有权失败） | 1 | `COMMAND_FAILED` / "Daemon registration ownership could not be verified." —— 此类启动失败**不**转换成 no-daemon success |

与前置调研报告的差异（以实测为准）：报告据 HEAD 源码推 close 在「daemon startup failure」时转为 no-daemon success；实测 0.21.37 中仅 `details.kind==="daemon_startup_failed"`（以启动天花板触发）才转换且 rc=0；注册所有权失败与只读 state-dir 两种启动失败返回 rc=1 失败 envelope（50b；只读 state-dir 变体未入库，形状同 36/50 的 SESSION_NOT_FOUND，走嵌入式 runtime）。

## 动作命令形状

| 录制 | 命令 | rc | 要点 |
|---|---|---|---|
| 03-snapshot-i-blank | `snapshot -i` | 0 | data 顶层键：`appBundleId/appName/keyboard/nodes/presentedSurface/refsGeneration/snapshotDiagnostics/snapshotQualityNotes/truncated/viewport/visibility/warnings`；空白列表 32 个 ref（`@e1`…`@e32`）；`refsGeneration` 为响应级代数；`snapshotQualityNotes` 出现 `regular-geometry-clipped`（clippedNodeCount:2） |
| 05-get-text | `get text @e12` | 0 | `ref`（不带 `@` 前缀）、`text`、`node{index,parentIndex,type,role,label,rect,enabled,depth,pid,hittable…}` |
| 06-is-visible | `is visible @e4`（裸 ref） | 1 | **`is` 不接受裸 ref**：`INVALID_ARGS` / "is requires a selector expression" |
| 06b-is-visible-selector | `is visible label="添加"` | 0 | `predicate`、`pass:true`、`selector`（原样回显） |
| 07-press-add-settle | `press @e4 --settle` | 0 | `x/y`（坐标）、`ref/refLabel/targetKind:"ref"`、`selectorChain[]`、`resolution{source,…}`、`runnerMainThreadBusy`、`settle{settled,waitedMs,captures,quietMs,timeoutMs,diff{summary{additions,removals,unchanged},lines[]}}`；diff lines 含界面文本 |
| 09-fill-firstname | `fill @e13 "Aru Probe"` | 0 | `x/y/text/message:"Filled 9 chars"/delayMs/ref/refLabel/selectorChain[]/resolution` |
| 10-type-append | `type " Contract"` | 0 | `textEntryRoute:"synthesized-first-responder"`、`text`、`message:"Typed 9 chars"` |
| 11-scroll-down | `scroll down 0.4` | 0 | `direction/amount/x1,y1,x2,y2/referenceWidth,referenceHeight/keyboardAvoided:true/keyboardMinY/pixels/durationMs/movement:"unobserved"/message` |
| 12-wait-1500 | `wait 1500` | 0 | `{waitedMs:1500}` |
| 13-screenshot-form | `screenshot <节点分配路径>` | 0 | `path`（与 argv 传入路径逐字一致）、`width/logicalWidth`、`height/logicalHeight`、`pixelDensity:1`、`displayRotation:"portrait"`；PNG 393×852 RGBA，字节与 sha256 入库（files/） |
| 30-back-in-app | `back --in-app` | 0 | `action:"back"`、`mode:"in-app"`、`message:"Back"`（iOS 为左缘滑动，屏幕变化才成功） |
| 04-screenshot-blank | 同 13（空白列表态） | 0 | 同 13；PNG 为全新模拟器 Contacts 首屏（Apple 预置样例数据） |
| 25-screenshot-truth | 同 13（runner 卡死期间） | 0 | **默认截图后端（simctl）不依赖 XCTest runner**，runner 忙时截图仍成功 —— 可作卡死期的「视觉真相」通道 |

## 失败形状（适配器判定依据）

| 录制 | 触发 | rc | `error.code` / 要点 |
|---|---|---|---|
| 14-press-done-settle | 用 mutation（fill/type/scroll）之后、旧快照 frame 的 `@e5` | 1 | `COMMAND_FAILED` / "Ref @e5 belongs to an expired ref frame — a device action since the snapshot invalidated it"，**派发前拒绝**（无原生副作用） |
| 15-get-old-ref-after-mutation | 同上 frame 的 `@e13` 做 `get` | 1 | `COMMAND_FAILED` / "main thread execution timed out"，`retriable:true`、`logPath`、`diagnosticsRecord` —— runner watchdog 超时 |
| 18-press-done-fresh | watchdog 超时后随即 press | 1 | `COMMAND_FAILED` / "The iOS runner is still finishing a previous command that exceeded its execution watchdog…" —— **watchdog 中毒会闸住后续 ref/坐标命令**；实测约 2 分钟后自愈（runner 日志 `AGENT_DEVICE_RUNNER_MAIN_THREAD_WORK_DRAINED` → `AGENT_DEVICE_RUNNER_IDLE_KEEPALIVE`） |
| 34-open-s2-conflict | probe-1 持 claim 时另开 `--session aru-probe-2` | 1 | `DEVICE_IN_USE` / "Device is already in use by session \"aru-probe-1\"."；hint 建议改用同 session 或 `--wait <ms>` |
| 39-cross-session-ref | 新 session 无 frame 时用 ref | 1 | `INVALID_ARGS` / "No snapshot in session. Run snapshot first." —— ref 不跨 session 携带 |
| 39c-cross-session-ref-oob | session-2 有 frame（32 元素树同类，实测 max `@e34`）时用旧会话的 `@e74` | 1 | `COMMAND_FAILED` / "Ref @e74 not found" —— 越界 ref 显式失败；**注意**：若该编号在新 frame 内存在，裸 ref 会静默绑定新 frame 的同名元素，适配器不得把「ref 能解析」当成「跨会话安全」 |
| 40-hardware-button-ios-sim | `hardware-button volume-up`（iOS 模拟器） | 1 | `UNSUPPORTED_OPERATION` / "hardware-button is not supported on this device"，hint 说明 iOS Simulator 因 XCUIDevice 无音量键而拒绝 —— 平台不支持反例 |
| 44-wait-killed-cli | `wait 60000` 进行中 kill -9 CLI | **137** | stdout/stderr 0 字节（SIGKILL 无输出） |

## 崩溃与回收探针结论

- **杀 CLI（探针 a）**：daemon、session、claim 全部存活且可结构化确认 —— 45（device status：claim `classification:"live"`、owner 仍为 aru-probe-3）、46（session list 仍列 aru-probe-3）、47（daemon running）；close 该 session 正常成功（49）。被动 `wait` 被杀无设备侧痕迹。
- **杀 daemon（探针 b）**：claim JSON 残留 → 默认 `device status` 显示 `claims:[]` 且 `hiddenStaleClaims:1`（**stale 默认隐藏，不能以默认视图判空闲**）；`--stale` 视图给出 `classification:"owner-process-dead"` 与完整 owner 信息（52/53）；`device release --stale` rc=0 且 data 恰为四数组 `released[1]/refused[]/retained[]/changed[]`，released 条目含 `fileName`（sha256 命名的 claim 文件）、`classification`、`deviceKey`、`session`、`workspace`、`stateDir`、`status:"released"`、`device{…}`（54）；释放后 55 归零。session 不恢复：新 daemon 下 close 报 `SESSION_NOT_FOUND`（50）。
- **晚到副作用（探针 c）**：界面元素计数 pre-wait=34、CLI 杀后=34、daemon 杀+重建后终态=34，三轮一致，**未观察到晚到界面变化**（场景为被动 wait 被杀；mutation 类在途被杀未测，见下）。
- **runner 卡死案例（录制期实测）**：Contacts 新建表单屏的 accessibility 捕获反复触发 watchdog；期间客户端被拒（expired frame / runner busy）的 `press` 中**至少一条原生 tap 已到达 runner**（runner 日志 `AGENT_DEVICE_RUNNER_BUSY command=tap … abandonedForSeconds=63.0/96.4`），约 2 分钟后 `ABANDONED_WORK_DRAINED` 自愈、tap 未落屏。结论：**客户端失败 ≠ 原生输入未发生**；aru 回收必须「不确定即隔离」，不得凭 CLI 退出码宣布安全。

## go/no-go 结论

**go（窄 MVP 可行），附 6 条实现红线。** 逐项回答卡面验收问题：

1. **MVP 命令 JSON 形状是否稳定可解析？** 是。成功/失败 envelope 统一（`success` + `data|error`），字段集如上表，46 条真实录制可直接作假上游 fixture。两个解析陷阱：`is` 不收裸 ref（用 selector）；`refsGeneration`/ref 生命周期决定 ref 可用性，不能用固定 ref 回放。
2. **screenshot 的 `data.path` 是否等于节点分配路径且字节可读？** 是。三次录制 `data.path` 与 argv 传入路径逐字一致；PNG 393×852（1x 逻辑点、portrait）可读，字节与 SHA-256 已入库。
3. **close 三种真实形状？** 成功（rc0，`Closed: <session>`）；重复 close（rc1 `SESSION_NOT_FOUND`）；no-daemon（**rc0** `{closed:"session",source:"no-daemon"}`，仅 `daemon_startup_failed` 类触发）。另有两种启动失败不转换（50b 注册所有权失败 rc1；只读 state-dir 走嵌入式 runtime 报 SESSION_NOT_FOUND）。**回收判定必须解析 JSON 语义并复核 claim 后置状态，rc=0 不够。**
4. **CLI/daemon 被杀后的残留与可确认性？** 杀 CLI：无残留，daemon/session/claim 存活可确认、可正常 close。杀 daemon：claim 以 `owner-process-dead` 残留，默认视图隐藏（`hiddenStaleClaims`），`--stale` + `release --stale` 四数组可结构化确认释放；session 不跨 daemon 重启恢复。全部可确认，无「无法判定」状态。
5. **是否观察到晚到副作用？** 被动 wait 场景三轮元素计数 34=34=34，未观察到。但 runner 卡死案例证明**被拒动作的原生 tap 可能已到达设备**（未落屏即自愈），mutation 类在途被杀未在本卡实测 —— aru 适配器仍须按「回收不确定即隔离、不自动重授」执行，这是锁定决策，不是可选项。

实现红线（给 C/D 卡）：

1. `is` 只收 selector 表达式；`get/press/fill` 收裸 ref —— 动作白名单按命令分别声明。
2. 每次 CLI 调用都可能替换死 daemon（stderr `Replaced unreachable daemon`）；`close` rc=0 须区分真释放与 `source:"no-daemon"`。
3. stale claim 默认隐藏：判空闲必须 `device status` 与 `--stale` 都查。
4. 固定路径泄漏：即使 `AGENT_DEVICE_HOME`/`--state-dir`/claims 全部重定向，0.21.37 仍写 `~/.agent-device/{apple-runner,logs,snapshot-source}`（实测本次探针在宿主新建的完整内容，见下）；节点部署须把该前缀纳入预算与清理。
5. `open` stderr 恒有 248 字节 Metro 提示；stderr 非空不是失败。
6. snapshot stdout 为缩进多行 JSON（本卡最大单树 1531 行），解析按 JSON 文档读，不按行。

## 未入库的脚手架录制（去重说明）

录制共 66 条，入库 46 条；以下 20 条为流程脚手架或重复形状，字节未提交（元素计数等关键数字已录入本文）：

- 16/19/23（`wait` 恢复等待 ×3，形状同 12）；17/21（表单快照 ×2，748 行/帧，形状同 03 的树结构、含键盘收起后的字段值 `value="Aru Probe Contract"`）；39b/43/48/57（同一列表屏快照 ×4，元素计数 34/34/34/34，即探针 c 的对照基线）；08（含键盘子树（`Key` 元素、输入提示条）的表单快照，1531 行，本卡最大单文件）；27（press 成功 + settle diff，形状同 07）；28（联系人详情屏快照，503 行，`press` Done 后 iOS 直接进详情页）；56/58（probe-5 的 open/close，形状同 01/35）；50c（只读 state-dir 触发：嵌入式 runtime 下 SESSION_NOT_FOUND，形状同 36）；55b（释放后 `--stale` 空数组，形状同 33）。
- 宿主固定路径实测结构（已清除，仅存档此处）：
  `<HOME>/.agent-device/` 下 `logs/aru-probe-{1,2,3,x}`、`apple-runner/{derived,leases}`、`snapshot-source/b2caf86…`（XCTest runner、session 日志、snapshot bridge；全部由本探针在约 11 分钟内创建，无先前内容）。

## 现场还原证据（节点回读）

- `xcrun simctl list devices` 中本卡 UDID 计数 0（创建→boot→delete→回读确认）；
- `~/.aru-agentdevice-probe/` 与 `~/.agent-device/` 均已删除（回读 `test -d` 为否）；
- 无残留 agent-device daemon / snapshot-bridge 进程（ps 回读为空）；
- aru 租约已释放（`released_at` 已落，`reclaim_pending:true`）。

## testdata 索引

| 目录 | 变体 | rc | 脱敏 |
|---|---|---|---|
| 00-version | `--version` | 0 | 文本已脱敏 |
| 01-open-contacts | open 成功 | 0 | 文本已脱敏 |
| 02-session-state-dir | state-dir 路由验证 | 0 | 文本已脱敏 |
| 03-snapshot-i-blank | snapshot -i（空白列表，32 refs） | 0 | 文本已脱敏 |
| 04-screenshot-blank | screenshot + files/（PNG） | 0 | 文本已脱敏；PNG 未做字节替换 |
| 05-get-text | get text @ref | 0 | 文本已脱敏 |
| 06-is-visible | is 裸 ref 反例 | 1 | 文本已脱敏 |
| 06b-is-visible-selector | is selector 成功 | 0 | 文本已脱敏 |
| 07-press-add-settle | press --settle 成功（settle diff） | 0 | 文本已脱敏 |
| 09-fill-firstname | fill @ref text | 0 | 文本已脱敏 |
| 10-type-append | type 追加 | 0 | 文本已脱敏 |
| 11-scroll-down | scroll down（keyboardAvoided） | 0 | 文本已脱敏 |
| 12-wait-1500 | wait 时长 | 0 | 文本已脱敏 |
| 13-screenshot-form | screenshot + files/（PNG） | 0 | 文本已脱敏；PNG 未做字节替换 |
| 14-press-done-settle | expired ref frame 反例 | 1 | 文本已脱敏 |
| 15-get-old-ref-after-mutation | watchdog 超时反例 | 1 | 文本已脱敏 |
| 18-press-done-fresh | runner busy 反例 | 1 | 文本已脱敏 |
| 25-screenshot-truth | runner 忙时截图仍成功 + files/（PNG） | 0 | 文本已脱敏；PNG 未做字节替换 |
| 30-back-in-app | back --in-app 成功 | 0 | 文本已脱敏 |
| 31-session-list | session list | 0 | 文本已脱敏 |
| 32-device-status | claim live 视图 | 0 | 文本已脱敏 |
| 33-device-status-stale | --stale 空视图 | 0 | 文本已脱敏 |
| 34-open-s2-conflict | DEVICE_IN_USE 反例 | 1 | 文本已脱敏 |
| 35-close-success | close 成功 | 0 | 文本已脱敏 |
| 36-close-again-session-not-found | SESSION_NOT_FOUND | 1 | 文本已脱敏 |
| 37-device-status-post-close | claims 清空 | 0 | 文本已脱敏 |
| 38-open-probe2 | 第二 session open 成功 | 0 | 文本已脱敏 |
| 39-cross-session-ref | 无 frame 用 ref 反例 | 1 | 文本已脱敏 |
| 39c-cross-session-ref-oob | 越界 ref 反例 | 1 | 文本已脱敏 |
| 40-hardware-button-ios-sim | 平台不支持反例 | 1 | 文本已脱敏 |
| 41-close-probe2 | close 成功（第二 session） | 0 | 文本已脱敏 |
| 42-open-probe3 | open 成功（probe-3） | 0 | 文本已脱敏 |
| 44-wait-killed-cli | CLI 被 SIGKILL（rc=137） | 137 | 文本已脱敏 |
| 45-device-status-after-cli-kill | claim 仍 live | 0 | 文本已脱敏 |
| 46-session-list-after-cli-kill | session 存活 | 0 | 文本已脱敏 |
| 47-daemon-status | daemon 运行态（无敏感字段） | 0 | 文本已脱敏 |
| 49-close-probe3-after-cli-kill | 杀 CLI 后 close 成功 | 0 | 文本已脱敏 |
| 50-close-after-daemon-kill | 杀 daemon 后 close + Replaced unreachable daemon | 1 | 文本已脱敏 |
| 50b-close-no-daemon | 注册所有权失败反例 | 1 | 文本已脱敏 |
| 50d-close-no-daemon-startup-ceiling | no-daemon success rc=0 | 0 | 文本已脱敏 |
| 51-open-probe4 | open 成功（probe-4） | 0 | 文本已脱敏 |
| 52-device-status-after-daemon-kill | hiddenStaleClaims:1 | 0 | 文本已脱敏 |
| 53-device-status-stale-orphan | owner-process-dead 视图 | 0 | 文本已脱敏 |
| 54-device-release-stale | release 四数组 | 0 | 文本已脱敏 |
| 55-device-status-post-release | 释放后归零 | 0 | 文本已脱敏 |
| 59-daemon-stop | daemon stop 优雅退出 | 0 | 文本已脱敏 |
