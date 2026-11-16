# agent-device 0.21.37 钉住 ref（`@eN~s<n>`）真实契约录制（卡 A2d）

- producer：已装于节点的 npm 包 `agent-device@0.21.37`，入口 `<HOME>/.aru-agentdevice/node_modules/.bin/agent-device`（与 0.21.37-android 卡同一安装，未重装、未改生产 `state`/`claims`/`agentdevice.json`）。
- 宿主与设备：macOS 节点（LaunchAgent 进程树，全部设备侧命令经 aru 租约 + `exec` 下发，无 SSH）。安卓模拟器 AVD `aru-android-emu`（`-no-window -no-audio -no-boot-anim`，冷启动后 `sys.boot_completed=1`）；iOS 临时模拟器 `aru-ad-pin-probe`（设备类型 iPhone 15，runtime iOS 17.0，本卡新建，录完即删；生产模拟器 `aru-agentdevice` 未触碰）。安卓真机触发安全闸未录制（见「真机安全闸」）。
- 探针：每设备独立目录 `<HOME>/.aru-agentdevice-pin-probe/{emu,ios,phone}/{state,claims,work}`；会话 `aru-pin-emu-1`、`aru-pin-ios-1`；env 固定 `AGENT_DEVICE_NO_UPDATE_NOTIFIER=1`、`CI=1`，argv 固定 `--json --daemon-transport socket --state-dir <探针 state>`；安卓带 `--serial <EMU_SERIAL> --platform android`，iOS 带 `--udid <UDID>`。
- 上游帮助原文（`agent-device help workflow`，与 pin 相关的两句）：

> Refs look like @e12; use the exact ref from the latest snapshot -i, never a placeholder (@ref, @eN, @Label_Name). Pin with ~s<n> (press @e12~s4); every platform rejects a stale pinned ref -- refresh with snapshot -i or use a selector.

> Mutating selector ambiguity: ... Retry one printed candidate ref (pinned to refsGeneration) or narrow the selector with role/id/longer text.

`press --help` 无 pin 专门段落。语法错误 hint 给出权威定义（emu 18 / ios 16 实录）：

> Refs look like @e12, optionally pinned to the snapshot generation that minted them: @e12~s3 (the ref, then "~s" and the refsGeneration reported by the issuing snapshot/find response).

## 录制方法与产物语义

每条录制一个目录（`adapter/agentdevice/testdata/0.21.37-pinned/{emu,ios}/<编号>-<名称>/`），含 `argv.json`（完整 argv，argv[0] 为二进制绝对路径）、`env.json`（白名单：`CI`、`AGENT_DEVICE_NO_UPDATE_NOTIFIER`、`AGENT_DEVICE_HOME`、`AGENT_DEVICE_CLAIMS_DIR`、`HOME`、`PATH`、`TMPDIR`）、`stdout`/`stderr`（producer 原样字节）、`rc`。无 screenshot，无 PNG。

脱敏（对四个文本文件统一执行）：真实 UDID → `<UDID>`；模拟器 serial → `<EMU_SERIAL>`；真机 serial → `<SERIAL>`（本卡产物未出现）；节点 home 前缀 → `<HOME>`；macOS 每用户临时目录前缀 → `<TMPDIR>`。逐文件声明：34 个目录均已执行；对节点设备名/主机名、节点 home 绝对路径、tailnet 域名、`100.` 开头的 tailnet IP、macOS 每用户临时目录绝对前缀、真实 serial/UDID/home 各自的字面量做全文扫描，全部零命中。快照 stdout 的**两处文本**（结构化 `label`/`value` 字段与文字摘要行 `"text": "@eN [type] \"...\""`）均已抽取比对：剩余非系统文本只有本卡自己输入的探针文本 `Aru Pin`（fill 载荷，预期保留）；其余全部为系统 UI 文案或平台 fixture（模拟器默认 SSID `AndroidWifi`、模拟运营商 `T-Mobile`、Apple 预置样例联系人 John Appleseed 等，与 0.21.37/0.21.37-android 两卡的保留口径一致）。本卡无真机产物，故 `<PHONE_NAME>`/`<ACCOUNT_NAME>`/`<SEARCH_HISTORY>`/`<IME_CANDIDATE>`/`<IME_CLIPBOARD>`/`<IME_CLIPBOARD_WORD>` 均未用到。

## 代数来源与递增（卡面步骤 1，安卓模拟器实测）

- pin 的 `<n>` 取自 snapshot 响应的顶层字段 **`refsGeneration`**（iOS 同名字段同语义）。语法错误 hint 的原文（上引）为权威佐证。
- 同一 session 内：每次 `snapshot -i` 使 `refsGeneration` **+1**（emu：753104→753105；ios：163663→163664，同界面连拍亦然）。`press --settle` 内部的 settle 捕获也会推进代数（emu：press 前帧 753105 → 下一 snapshot 753111，+6），即**任何产生新树的 agent-device 调用都推进代数，不限于显式 snapshot**。数值是跨调用持续的单调大计数器（本卡 emu 会话 753104 起、ios 会话 163663 起；0.21.37-android 卡 14 号录制里 `currentGeneration: 566060`），不能假设从 0 或小值开始。
- **只做 snapshot（零 mutation）也会使旧 pin 失效**：emu 03 / ios 03——对同一界面连拍两次后，钉着第一次代数的 press 被拒（`mintedGeneration:753104` vs `currentGeneration:753105`）。「钉住」的语义是「钉到发出该 ref 的那次 snapshot 的代数」，不是「钉到界面内容」。

## 失败与成功形状（按情形）

失败 envelope 与两卡既有契约一致：rc=1，`error.code`、`message`、`hint`、`diagnosticId`、`logPath`、`diagnosticsRecord{session,requestId}`、`details`。pin 引入的新 `details` 字段：`reason:"ref_generation_mismatch"`、`ref`、`currentGeneration`、`mintedGeneration`、`dispatched:"no"`、`scope`（`"all"` 或当前帧 ref 数组，两种都出现过）。

### 安卓模拟器（emu）

| 录制 | 情形 | rc | 形状要点 |
|---|---|---|---|
| 01/02-snapshot-home(-again) | 步骤 1 | 0 | `refsGeneration` 753104→753105（+1/snapshot）；33 nodes |
| 03-press-pinned-superseded-by-snapshot | 连拍后旧 pin | 1 | `ref_generation_mismatch`，minted 753104 / current 753105，`scope:"all"`，`dispatched:"no"` |
| 04-press-pinned-home | a：pin=当前代 press 导航项 | 0 | `Tapped @e11`，`refLabel:"Network & internet"`，`settle.settled:true` |
| 05-snapshot-sub + 06-get-pinned | b：pin=当前代 get text | 0 | `text:"AndroidWifi"`，无 warning |
| 07-press-pinned-sub | c 的 mutation（press Navigate up） | 0 | 成功导航；帧被取代 |
| 08-press-pinned-expired | c：旧代 press | 1 | `ref_generation_mismatch`，minted 753111 / current 753116，`scope` 为 ref 数组，`dispatched:"no"`——派发前拒绝，无原生副作用 |
| 09-get-pinned-expired | c：旧代 get | **0** | **成功 + `warning`**（warning 文本同 08 的 message），且**按编号解析进新树**：mint 时是 `Navigate up`，解析到的是新帧 `search_action_bar` LinearLayout，`text:""`。安卓普通 ref 过期 get 的「成功+warning」形状对钉住 ref **同样成立**，不能把钉住 get 的 rc=0 当「ref 仍有效」 |
| 10-snapshot-fresh + 11-press-pinned-wronggen | 新帧 + 捏造代数 | 1 | `ref_generation_mismatch`，minted 999999 / current 753117——代数是纯数值比对，钉住值不需要真的 mint 过 |
| 12-press-pinned-drift | **d：外部漂移（adb swipe 滚动列表）后旧 pin press** | **0** | **未被拒**。落点 `(540,739)` 与 `refLabel:"Network & internet"` 均取自**漂移前旧帧**（旧帧 e10/e11 中心 y≈739）；漂移后树中该 y 附近已是滚动过来的其他行（post-press 快照 13 显示列表已滚动、未发生导航），即 A2c 错位机制的复现：**tap 坐标与 refLabel 都来自旧帧，实际落在漂移后屏幕的同坐标** |
| 13-snapshot-after-drift | 12 的落点证据 | 0 | 主页已滚动（Storage/Battery 可见），gen 753118 |
| 14-press-pinned-drift-home | **d：剧变漂移（adb KEYCODE_HOME 回桌面）后旧 pin press** | **1** | 不同失败形状：**tap 已派发**（`details.dispatchedSteps:1`、`dispatched:"unknown"`）后被 post-dispatch 守卫抓住：`press @e13 left com.android.settings and foregrounded com.google.android.apps.nexuslauncher. The tap likely escaped the app.`，details 带 `expectedPackage`/`foregroundPackage`/`activity`。**rc=1 但原生 tap 已落屏**，客户端失败 ≠ 输入未发生 |
| 15-snapshot-after-drift-home | 14 落点证据 | 0 | 桌面树（15 nodes），gen 753119 |
| 16-snapshot-search + 17-fill-pinned | e：带 pin fill | 0 | `fill @e2~s753126 "Aru Pin"` → `Filled 7 chars`，`targetKind:"ref"`，`refLabel:"Search settings"`，`selectorChain[]`，`resolution{source:"ref",phase:"pre-action",kind:"exact"}` |
| 18-press-pin-syntax-error | f：`@e3~s` | 1 | **`INVALID_ARGS`** / `Invalid ref "@e3~s" — malformed generation suffix.`，`dispatched:"no"`（解析期拒绝，早于帧/设备逻辑） |

### iOS 模拟器（ios）

| 录制 | 情形 | rc | 形状要点 |
|---|---|---|---|
| 01/02-snapshot-home(-again) | 步骤 1 | 0 | `refsGeneration` 163663→163664（+1/snapshot）；17 nodes |
| 03-press-pinned-superseded-by-snapshot | 连拍后旧 pin | 1 | 同 emu：`ref_generation_mismatch`，minted 163663 / current 163664 |
| 04-press-pinned-home | a | 0 | press `通用` cell 成功，settle diff 正常 |
| 05-snapshot-sub + 06-get-pinned | b | 0 | `text:"关于本机"`，无 warning |
| 07-press-pinned-sub | c 的 mutation（press `键盘`） | 0 | 成功导航 |
| 08-press-pinned-expired | c：旧代 press | 1 | `ref_generation_mismatch`，minted 163668 / current 163671，`scope` 为 ref 数组，`dispatched:"no"`——与 emu 同构 |
| 09-get-pinned-expired | c：旧代 get | **0** | **成功 + `warning`**，按编号解析进新树（e7 在键盘页解析到 `StaticText "5"`）。**修正 0.21.37 iOS 契约 15 号录制的泛化**：「iOS 过期 get 必 watchdog 超时」只在那一屏的 AX 捕获上成立；普通界面下 iOS 过期（含钉住）get 与安卓同为成功+warning |
| 10-snapshot-fresh + 11-press-pinned-wronggen | 新帧 + 捏造代数 | 1 | `ref_generation_mismatch`，minted 999999 / current 163672 |
| 12-press-pinned-drift | **d：外部漂移（`xcrun simctl launch` 把 Safari 拉到前台）后旧 pin press** | **0** | **未被拒**，但 iOS 有独有兜底链：响应带 `targetActivation{priorState:3, reason:"stale_target", otherActiveApplicationPid:<Safari pid>}`——runner 发现目标 App 不在前台，**先把它拉回前台再按旧帧坐标落点**；本例 App 回前台后仍在原屏幕，tap 正确命中 `实体键盘`。`dispatched` 无失败痕迹 |
| 13-snapshot-after-drift | 12 落点证据 | 0 | Preferences/键盘 页，gen 163673 |
| 14-snapshot-contacts-search + 15-fill-pinned | e：带 pin fill | 0 | `fill @e3~s163680 "Aru Pin"`（通讯录搜索框，可编辑已聚焦）→ `Filled 7 chars`，形状同 emu 17 |
| 16-press-pin-syntax-error | f：`@e3~s` | 1 | 同 emu 18：`INVALID_ARGS` / `malformed generation suffix`，`dispatched:"no"` |

### 安卓真机（phone）：安全闸，未录制

开工检查与真机阶段开始前的复查（隔约 25 分钟）两次读到前台均非桌面：`mCurrentFocus`/`topResumedActivity` 为 `app.resound/.MainActivity`（第二次检查任务号 t86→t89 变化，说明该 App 在此期间持续活动），`mWakefulness=Awake`。按卡面「若开工时前台不是桌面（可能有人在用手机），不发送任何按键，停下报告」，真机侧零操作（未按任何键、未启动/切换任何 App、未改任何状态，仅 dumpsys 被动读取）。a/b/c/d/f 六情形在真机上的形状**待录**；从 emu/phone 同构性（0.21.37-android 卡 14/15 与 emu 同构）推测代数校验同构，但按卡面锁定决策「录制原样字节为唯一形状依据」，真机结论必须以实测为准，本卡不给。

## 与上游帮助文本的差异（以实测为准）

1. 帮助称「every platform rejects a stale pinned ref」。实测成立范围是**「stale」由 agent-device 自己的代数定义**：snapshot/其他推进代数的调用之后旧 pin 被拒（三类已录平台一致）；**外部漂移（不经 agent-device 的树变化）不推进代数，pin 不拒绝**（emu 12/14、ios 12 三个反例）。A2c 事故场景（两次 CLI 之间界面被外部手段改变）**不能**靠 pin 解决，只能靠适配器在下发前重新 snapshot。
2. 帮助未写明 get 对旧 pin 的形状；实测 press 拒、get 不拒（成功+warning），两平台一致。
3. 帮助称 `~s<n>` 拒绝「stale pinned ref」，实测代数校验是纯数值比对（`@e8~s999999` 从未 mint 过也返回同形状 mismatch），适配器不能把 mismatch 当「上游确认了 ref 曾经存在」。

## 对适配器的实现建议

1. **何时取代数**：适配器在「本租约最新一次 snapshot」时记录 `refsGeneration`，把调用方给的裸 ref 拼成 `@eN~s<该代数>` 下发。**每次 snapshot 后必须刷新**该值——连拍同屏也会使旧 pin 全部失效（03 号形状）；`press/fill --settle` 内部推进代数后，下一个调用方的 ref 仍按「适配器自己记录的最近 snapshot 代数」钉——该代数此时已过期，会被上游拒绝（`ref_generation_mismatch`），这是期望行为：适配器收到该错误码后应触发一次重新 snapshot 再重试一次（适配器层的单次恢复，不是上游重试），或者更简单：适配器在下发任何 ref 前，若自己记录的 snapshot 之后发生过任何 mutation/新 snapshot，就直接先 snapshot。
2. **过期如何映射错误**：`COMMAND_FAILED` + `details.reason:"ref_generation_mismatch"`（含 `mintedGeneration`/`currentGeneration`）→ 映射为「ref 相对最新 snapshot 过期，需重新 snapshot」；`INVALID_ARGS` + `malformed generation suffix` → 适配器自身拼参 bug，fail fast。两者都 `dispatched:"no"`，无原生副作用，可安全重试（新调用 ID）。
3. **外部漂移必须另行防护，pin 不覆盖**（本卡最重要的否定性结论）：任何不经 agent-device 的树变化（系统弹窗、来电、IME、别的进程操作设备）都不会推进代数，钉住 ref 会照常派发且**坐标/label 来自旧帧**（emu 12）。缓解分层：(a) 适配器每次下发前对返回的 `refLabel`/`resolution` 做期望校验（与 A2c 的 fill 红线同思路，press 同样适用——emu 12 的 refLabel 是旧帧值，校验 label 不能完全兜住，但配合新 snapshot 可收敛）；(b) 高风险动作（fill、真机）下发前强制重新 snapshot，把「漂移」转成「代数过期」交给上游拒绝；(c) iOS 12 的 `targetActivation.reason:"stale_target"` 与 emu 14 的 `dispatchedSteps` 是漂移已发生的可观测信号，适配器可检测后隔离或重新 snapshot。
4. **get 的过期形状不能当判据**：钉住 get 过期仍 rc=0（两平台），唯一线索是 `warning` 文本；适配器判 ref 有效性只能看自己记录的代数与 `press/fill` 的 `ref_generation_mismatch`，不能看 get。
5. 真机（MIUI）行为待补录：代数机制与平台无关（帮助称 every platform），但按锁定决策，真机形状必须实测后才可在真机链路启用 ref 钉住。

## go/no-go

**模拟器（安卓+iOS）：go。** pin 语法、代数来源、四类拒绝/接受形状全部稳定可解析，34 条实录可直接作假上游 fixture。适配器可以实现「自动钉到本租约最近 snapshot」，但必须同时实现「过期→重 snapshot→重试一次」与「外部漂移另行防护」两条配套（见上），pin 单独不足以消除 A2c 事故。**真机：no-go（暂）**——安全闸未录，形状未知，真机链路暂不启用 ref 钉住，待补录。

## 未入库的脚手架

设备端 `zz-*` 目录（两次 open、导航返回用的 press/snapshot、通讯录搜索进出、模拟器/iOS 的 open/close/daemon stop）、`help workflow`/`press --help` 全文、`emulator-5554` 启动与 `adb input swipe`/`input keyevent 3`、`simctl create/boot/launch` 命令及其输出：均未入库，形状与两卡既有同名条目一致或已在本文引用。

## 现场还原证据

- 会话：`aru-pin-ios-1` close（`Closed: aru-pin-ios-1`）+ `daemon stop`（`mode:"graceful"`，claims 余 0）。`aru-pin-emu-1` close + `daemon stop --state-dir <emu>`（`stopped:true`）。
- `~/.aru-agentdevice-pin-probe/` 已删除（`test -d` 否）；三个探针 daemon 无残留（pgrep 复核）。
- 安卓模拟器：`adb -s <EMU_SERIAL> emu kill` 后 `adb devices` 无 `emulator-*` 行；AVD `aru-android-emu` 保留（卡 E2 资产）。
- iOS 临时模拟器：`xcrun simctl delete <UDID>` 后 `simctl list devices` 回读无 `aru-ad-pin-probe` 行、无该 UDID；生产模拟器 `aru-agentdevice` 全程未动。
- 本卡固定路径泄漏清理：`~/.agent-device/logs/{aru-pin-emu-1,aru-pin-ios-1}` 已删除；`~/.agent-device` 其余内容（先前会话与 runner 资产）保持原样。
- 生产 `~/.aru-agentdevice/{state,claims}`：开工基线（state 3 项：daemon-shutdown.json/daemon.log/sessions，mtime 10:17–10:24；claims 0 项）与收尾回读一致，无增删改。
- 真机：零操作（见安全闸节），无需还原；输入法与设置未被触碰。
- aru 租约已释放（`released_at` 落盘）。

## testdata 索引

`adapter/agentdevice/testdata/0.21.37-pinned/emu/`（18 条）与 `ios/`（16 条）见上文两表；`phone/` 目录未创建（无产物）。全部 rc 与逐条形状以目录内原样字节为准。
