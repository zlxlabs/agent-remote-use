# callstack/agent-device 接入 aru 的可行性（2026-11-15）

> 调研材料，只作参考，不是契约。
>
> 调研日期 2026-11-15。上游 [callstack/agent-device](https://github.com/callstack/agent-device)：稳定版 0.21.37（2026-11-12 发布），机制分析基于 commit `7848a1a`（当时 HEAD，0.21.38-dev）。证据来自只读调研：75 个命令的真实 `help` 输出、GitHub releases API、npm 包元数据与源码阅读；没有运行任何真实设备动作。标注「推断，待证」的条目未经验证，不得当已满足的保证。
>
> 引用缩写：`U/<path>:Lx-Ly` = `https://github.com/callstack/agent-device/blob/7848a1a9283fe36626f5cb6bb62423b9a084f09d/<path>` 对应行；本仓引用写相对路径:行。完整链接示例：close 的 no-daemon 转成功行为在 <https://github.com/callstack/agent-device/blob/7848a1a9283fe36626f5cb6bb62423b9a084f09d/src/cli.ts#L672-L677>。

## 结论与 MVP 范围

**有条件能接。** 推荐作为**移动设备动作适配器**接入；首期只覆盖 **macOS LaunchAgent 宿主上一台固定 udid 的 iOS Simulator + 自有测试 app**，节点逐命令执行固定版本的 CLI。不接它的公共云、remote proxy 隧道、桌面操控（已有 desktop/cua 覆盖）、脚本执行与全量 MCP。

主要难点不是把参数拼成 argv，而是让**四件事被分别确认**：aru 租约结束、上游 session 结束、device claim 释放、在途动作终止。任一件不能确认就沿用 aru 隔离机制，不报回收成功。

工作量（规划估算，非已验证工期）：窄 MVP 约 **4–7 工程日**（前提是已有可验收的 Mac/Xcode 环境）；加入 iOS 真机、Android 多宿主、录屏/回放、云设备时约 **2–4 周或更多**。先做真实契约录制/回收探针卡（下文卡 A），通过后再落实现卡。

版本策略：固定 `0.21.37` 或后续经重录核对的版本；不在每次调用中 npx latest，不自动升级 daemon。上游发布节奏快（2026-10-15 至 11-12 之间 8 个 release），**patch 版也没有 schema 稳定保证**——0.21.37 自身就带 MCP breaking changes（#4355/#4459/#4468/#4466）。上游无根 CHANGELOG，变更史以 GitHub release notes 和 git log 为准；0.22 已预告将改 daemonLifecycle 默认值（`U/src/commands/schema/cli-help.ts:L418`）。

MVP 命令边界：

- **对 Agent 开放**：`open`（仅 app identifier，不接任意 URL/launch flags）、`snapshot`、`get`、`is`、`press`、`fill`、`type`、`scroll`、`back`、`wait`、`screenshot`、`close`。每条命令只收已录制参数子集；`--settle` 仅在上游允许的动作上放行。
- **节点内部管理，不给 Agent**：`--version`、固定帮助/准备检查、`session list`、`device status`、回收用的 plain close。不开放 `daemon stop`、`device release`、`proxy`/`connect`/`auth`/`plugins`/`install`/`record`/`replay`/`test`/`batch`/raw JS。
- 调用固定本地 `--daemon-transport socket`；argv 一律 exec 参数数组不经 shell；无自动重试、无自动换 transport/endpoint、无 session 丢失后透明重开。

## 三套状态必须分开

| aru | agent-device | 关系 |
|---|---|---|
| 网关签发租约、节点倒计时授权 | named session（`--session`） | 适配器把 lease ID 映射为 session 名；上游不认识 aru 租约 |
| resource leased/draining/quarantined | device claim（host-local 文件） | 双层独占：aru 空闲不代表上游无 claim，反之亦然 |
| 在途 dispatch、至多一次 | CLI 进程 + daemon 请求 + 平台 helper/runner | 杀 CLI 不等于 native 操作已终止 |
| reclaim/clear | `close`、`daemon stop`、`device release --stale` | 没有一个可无条件互换的「释放一切」命令 |

关键机制事实：

- CLI 退出不等于 daemon 或 session 结束。daemon 常驻是有条件的：无阻塞 session、无在途请求时空闲 5 分钟退出，普通打开的 session 通常阻止退出——**不能拿「五分钟空闲退出」当租约回收保障**（`U/packages/daemon/src/sessions/server/daemon-idle-reap.ts:L20-L107`）。daemon 监听 127.0.0.1 随机端口，socket 指的是 newline-delimited JSON over TCP，不是 Unix domain socket（`U/packages/daemon-contracts/src/daemon-resolution.ts:L136-L153`）。
- 状态存储是**三套独立定位逻辑**：daemon state（默认 `~/.agent-device/`）、用户配置、device claims（默认 `~/.agent-device/device-claims/<sha256(deviceKey)>.json`，可用 `AGENT_DEVICE_CLAIMS_DIR` 覆盖）。claims 默认**不跟** `--state-dir` 走，改 HOME 或 state-dir 不等于隔离了所有状态（`U/packages/daemon-contracts/src/device-claim-paths.ts:L11-L30`）。
- claim 记录含 device、session、workspace、stateDir、ownerPid/ownerStartTime/ownerToken 等（schema 3）；清理必须核对 owner，不是按 session 名删文件（`U/packages/daemon-contracts/src/device-claim-record.ts:L9-L68`）。claim 是同一 claim store 下**合作客户端的仲裁**，不是内核设备锁，拦不住直接 adb/xcrun；不能替代 aru 的认证与租约。
- ref（`@e2`）属于具体 daemon session 的 ref frame：可能改变 element identity 的副作用使 frame expired，失败也不回滚；这是 frame/副作用语义，不是 CLI 进程寿命或固定秒数（`U/packages/daemon/src/core/ref-frame.ts:L17-L33`）。aru 只原样承载上游 ref，不把旧 lease 的 ref 注入新 session。
- 显式 `--session` 优先；隐式 session 按 cwd 的 git worktree 哈希推导。适配器应始终由节点注入 `--session aru-<leaseID>`，并给 daemon state/claims 使用节点拥有的稳定专属目录，不放在会被回收删除的 lease 目录里（`U/packages/daemon/src/sessions/session-routing.ts:L35-L84`）。

## close 与 `device release --stale` 的真实语义

- `close` 有正式会话结束实现：成功 teardown/provider release 后清 claim、retire session；**cleanup 未确认时保留 session 和 claim**，供显式后续处理（`U/packages/daemon/src/sessions/session-lifecycle/internal/session-close.ts:L389-L487`）。
- plain close 不等于关闭当前 app：只有带 app positional 或 web session 才派发 closeApplication；它也不擦除模拟器、不卸载业务 app、不清用户数据（同文件 `:L76-L77,L197-L218`）。
- 两个回收判据的反例：对已无 session 的 plain close，daemon 返回 `SESSION_NOT_FOUND`，不是无条件成功；而 daemon startup failure 时 CLI 反而把 close 转成 `{success:true,data:{closed:"session",source:"no-daemon"}}`（exit 0）——这不是「claim 已清」的证明（完整链接见文首示例；上游测试 `U/src/__tests__/cli-close.test.ts:L34-L87` 锁住该行为）。
- claim 清理底层对同一 owner 可重复，但也会返回 ownership-changed/unattributable；**底层幂等不等于 CLI close 整体幂等**（`U/packages/daemon-contracts/src/device-claims.ts:L643-L670`）。
- `device release` **必须**带 `--stale`，只处理能证明无法自行释放的 owner：活 owner、PID 复用、生存不确定、坏记录均拒绝；资源未 settle 返回 retained，竞态返回 changed。正常处理完成 exit=0，**必须解析 refused/retained/changed 等数组**，不能只看 exit code（`U/src/cli/commands/device.ts:L145-L207`）。不能靠 `--stale` 抢当前 daemon 的活 session。
- `daemon stop` 是停止整个 detached daemon 的管理操作，不是按租约释放；共享 daemon 时会伤及其他租约。

### 回收判据（实现前置条件）

冻结此 lease 新调用 → 用 aru 现有 drain 等待（不重发动作）→ 对**节点注入的同一 session、同一 daemon**发一次 plain close → 验证 JSON 语义与 session/owner claim 后置状态 → 才报 reclaim ok 并清理 lease 文件。检查失败、`source=no-daemon` 但 claim 未定、身份变化、残留资源或在途状态不明，一律报错并 quarantined。查状态只是回收后置证据，不是跨进程的原子占有保证；核验必须匹配 deviceKey、session、stateDir、owner lifetime；claim 已换成外部新 owner 不是可重授的空闲。发生不确定后**不得用「补偿链」掩盖原始失败**（新建 daemon/session、先删 state-dir、自动 retry close、stop 后 stale release 等），清理授权留给管理员明确流程。本仓现状：回收先处理在途再调 CleanupSession，非可中止调用超时即隔离（`node/reclaim_engine.go:L24-L31,L95-L120,L156-L202`，测试 `node/reclaim_test.go:L426-L552`）；agent-device 动作首期应全部 `Abortable=false`。

**推断，待证（上线阻断项）**：固定 Simulator、禁用长期 capture 的窄集，可通过上述 close + 结构化后置核验接入现有 SessionCleaner；但调研未在真实模拟器上验证断连/close 超时后是否还会产生晚到副作用。若无法用真实 fixture 证明，MVP 改为「失败保持隔离，人工清场」，不宣布自动安全回收。

## 三种集成形态比较

| 接法 | 收益 | 主要代价/约束 | 判断 |
|---|---|---|---|
| (a) 每命令 exec CLI | 无需 Go 重写 TS client；真实帮助可直接锁契约；符合 desktop/cua 的短进程模型 | 实际仍依赖 daemon；需固定 cwd/env/session；close 有 no-op success；node 启动开销 | **首选窄 MVP**，不是无状态 shell wrapper |
| (b1) 托管 daemon 后直连本机协议 | 可持有 daemon 身份与请求 ID，减少 CLI 开销 | 需 Go 实现 TCP/HTTP wire、握手/版本/错误；startup/crash/取消更复杂 | 后续有吞吐或强生命周期需求再做，不同时保留两套调用路径 |
| (b2) 托管 MCP stdio | 标准 JSON-RPC，schema 结构化 | 仍借 daemon；默认 text-only；75 命令动态透传会扩大授权；schema patch 版也变（`U/src/mcp/server.ts:L10-L29`） | 不选首期；若以后选必须 `mcp --structured`、静态白名单并锁 schemas |
| (c) remote proxy HTTP | 现成 JSON-RPC/认证/上传下载/租约 | 与 aru 网络、认证、租约、文件、审计重复；proxy 可能公开设备端口或引入第三方 tunnel（`U/src/cli/commands/proxy.ts:L44-L86`） | 不推荐 aru 的默认接法，只可作另行授权的后端集成 |

**至多一次的准确表述**：上游 client 内有 transport fallback 与 remote instance mismatch 后重发（`U/packages/daemon-client/src/daemon-client-transport.ts:L445-L510`），`open` 等命令内部还有平台自带重试/URL 再交付。「aru 至多调用一次 CLI」不能宣传成「设备永远只收到一个 native input」；若产品要求连 native 步骤都严格一次，需逐命令核验，不能靠 wrapper 消除。

## 文件与审计边界

- 产物路径：screenshot 指定 positional/`--out` 才写指定路径，不指定时由 daemon 落 OS tmp（`U/packages/daemon/src/execution/screenshot-artifact-adapter.ts:L17-L27`）；record/trace 返回 outPath 与 artifacts 数组，不总是一个 mp4，另有 gesture telemetry sidecar 写在视频同目录（本地文件，不是上报）。`open --save-script` 的 .ad 先 arm 后在 close 或 `session save-script` 发布，不能假设每个 session 自动产生。remote 模式的路径语义不同（客户端下载目标，下载后/15 分钟清除），不能套用到本地 exec。
- aru 文件通道（`proto/file.go:L24-L33`，prepare/finish：`node/stage_prepare.go:L16-L21`、`node/stage_finish.go:L13-L15`）只覆盖顶层单文件：screenshot 可声明 `Output:["path"]` 走通，节点不指定时适配器必须自行分配受管 lease 路径，不能落回上游 tmp 默认；record stop 的 artifacts[]/sidecar 不是平铺单文件，需按真实契约归档为单个输出文件或逐一声明，**不新增泛化嵌套文件 DSL**。open/snapshot 可能附带 fallback 截图，必须录制后声明/收集，或首期拒绝该形状。
- 日志与 .ad 可能含输入文本、页面与凭据，按敏感附件管理，不进明文 audit；首期不开放日志、record、save-script/replay。
- 审计白名单（未列字段整字段 HMAC，`proto/protocol.go:L40-L48`）：

| 参数类别 | 处理 |
|---|---|
| 受限枚举（direction/button/scope/orientation/platform 等）、合法 ref/pinned ref、数值坐标 | 明文白名单 |
| `fill`/`type` 的 text、clipboard 内容、alert 输入、SMS/push payload | 只记 HMAC |
| selector/query/label/text/value、wait text、find 查询 | HMAC（可含界面私密内容，不是「只是定位信息」） |
| open 的 appOrUrl、URL/deep-link、launch args、环境变量、headers/token/provider config | HMAC 或直接不允许传（URL query/fragment 常含 token） |
| replay/batch/JS/脚本/.ad 内容 | 整字段 HMAC，且首期不暴露 |
| 产物路径、serial/udid | 节点内部字段，不进 caller audit |

- 上游 `--debug` 在失败时读取日志尾（最多 64KB/200 行）并追加输出（`U/src/cli/failure-output.ts:L100-L132`）；生产禁开该模式，错误只上报安全白名单字段与计数。通用 `target` 字段可能是 selector、UI 文本或 @ref 混合体，整体应 HMAC；要明文 ref 须用上游真实 ref 字段并做严格语法校验，不自创选择器。

## 平台依赖与 Windows 结论

- 运行时依赖 Node >=22.12（web 场景 >=24）：aru 节点安装不再只是一个静态 Go 文件，部署依赖必须写明（`U/package.json:L82-L84`）。
- iOS Simulator：macOS + Xcode simctl；首用可能构建 XCTest runner，需固定 DEVELOPER_DIR、预构建预热；一次 `--help` 成功不代表 XCTest 可用。真机另需 pairing/Developer Mode/签名，首期不接。Android 需 SDK + adb + 设备授权，是后续第二优先。macOS/Linux 桌面能力与现有 desktop/cua 明显重叠，不为手机接入新增桌面后端。
- **Windows 必须拆成两个问题**：(1) Windows 桌面作为被控目标——**没有支持**，platform enum 无 windows（`U/packages/kernel/src/device.ts:L27-L43`），不能从「Node 能在 Windows 跑」推出 Windows UI 自动化；(2) Windows 作为宿主控制 Android——有源码适配（win32 进程分支、本机 adb 路径），但未做真 Windows 交互会话实测，不能宣布完整支持（`U/packages/host-kit/src/internal/host-process.ts:L443-L462`；WSL 需 Linux platform-tools，`U/website/docs/docs/known-limitations.md:L49-L53`）。
- macOS 节点及其 CLI/helper 必须在真实 LaunchAgent 进程树下验收（PATH/HOME/DEVELOPER_DIR/TCC 权限），SSH 会话成功不算。范围建议：**仅补移动端**（先 iOS Simulator，后 Android，再真机），不替代既有桌面适配器，也不抢 webbridge/ego 的浏览器范围。

## 风险排序

1. **上线阻断**：真 LaunchAgent 下执行/回收证据不足、close 假绿或晚到动作、claim 未释放即重授。
2. **上线阻断**：Agent 注入 session/endpoint/宿主路径，或 fallback screenshot/原始日志绕过文件与审计边界。
3. **可控成本**：Node/Xcode/helper 预置与版本冻结、冷启动时延、上游 patch 的 schema 漂移。
4. **首期范围排除**：cloud/proxy 双租约、replay/test/batch 隐含动作、持久录制与敏感 HAR、多手机同宿主资源调度。

## 本仓落点与后续卡 A–F

资源名 `agentdevice` 为精确无冒号单资源，现有 `lease.ValidateResource` 已接受，不必改 lease/proto；`mobile:<serial>` 不是当前合法资源命名（`lease/lease.go:L87-L99`）。注册走现有契约：`gateway/decl_agentdevice.go` 仅 import decl（gateway 不依赖 adapter 执行包，make lint 的 go list 守卫锁死）、`node/adapter_agentdevice.go` init 注册并经 session binder 注入 lease session（`node/adapter_registry.go:L11-L39`、`node/session_binder.go:L3-L21`），不改 `gateway.go`/`node.go` 的适配器列表。可借鉴 desktop 的白名单 argv 与受管 screenshot（`adapter/desktop/desktop.go:L146-L186`）、cua 的短 CLI 调 daemon 与全动作不声明 Abortable（`adapter/cua/cua.go:L620-L661`）、webbridge 的受管 Start/Close 与 session bind、exec 的进程树取消——但不要把 agent-device 的有状态 daemon 当普通无会话 subprocess，也不复用 webbridge 的自动重启路径来掩盖 session 丢失。

| 卡 | 目标 | 独占文件范围 | 依赖 |
|---|---|---|---|
| A 真实契约与部署探针（M） | 在专用 Mac LaunchAgent + Simulator 录制 MVP argv/env/stdout/PNG/claim/close 与崩溃后置证据，先裁掉不可证明回收的分支 | `adapter/agentdevice/testdata/**`、`docs/ref/agentdevice-contract-*.md` | 无（需真设备操作授权）；**go/no-go 卡** |
| B 纯声明（S） | 按 A 录制定义同名动作子集、文件与敏感字段白名单，默认不 Abortable | `adapter/agentdevice/decl/**` | A |
| C 节点侧实现（M） | 固定 CLI 版本与目标，argv/env/session/文件/cleanup 后置验证且无重试 | `adapter/agentdevice/*.go`（不含 decl/testdata） | A、B |
| D 注册与入口闭环（S/M） | 经现有 registries 接入，真实入口验证 lease→call→file→reclaim/quarantine | `gateway/decl_agentdevice.go`、`node/adapter_agentdevice.go` + 各测试 | B、C |
| E 部署与手工验收（M） | 外置 Node/Xcode 安装与版本冻结；复跑 LaunchAgent 环境验收 | `docs/agentdevice-deployment.md`、`docs/agentdevice-manual-acceptance.md` | D |
| F Android/真机扩展设计（后续 M/L） | 决定 Android/真机及同宿主多手机资源模型 | `docs/designs/agentdevice-mobile-expansion.md` | E |

A 未结束前不猜成功 JSON 并行造 fake；E 不能与 A 混为「只 SSH 跑过一次」。自动测试要锁的可证伪不变式：不越权指定 session/endpoint/设备（断言 fake executable 实际收到的 argv/env）、至多发一次无 fallback、CLI 成功不等于清理成功（用真实 no-daemon/retained/refused 形状，改坏后置判据即红）、文件字节经网关下载核对 SHA、审计落库字节中秘密只出现 HMAC。

## 原报告内部张力（照录，未裁决）

原报告把 `close` 列入对 Agent 开放的 MVP 命令，同时又把「CleanupSession 的 plain close」列入节点内部管理；而其 close 语义一节指出：对已无 session 的 plain close 返回 `SESSION_NOT_FOUND`，daemon startup failure 时 CLI 会转成 no-daemon success。若 Agent 在租约内先自行 close 了 session，节点回收时对同一 session 再发 plain close 会落入哪种结果、按回收成功还是验证失败处理，原报告两处均未组合回答。此处照录原文两个说法，留待实现卡裁决。
