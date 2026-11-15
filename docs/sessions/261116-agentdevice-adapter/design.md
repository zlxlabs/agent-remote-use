# DESIGN-note：agentdevice 适配器——经 aru 租约让 Agent 操作 Mac 节点上的一台 iOS 模拟器

依据：`docs/ref/agentdevice-integration-feasibility.md`（调研）、`docs/ref/agentdevice-contract-0.21.37.md` 与 `adapter/agentdevice/testdata/0.21.37/`（mac-studio LaunchAgent 下真实录制，PR #122）。

## 目标

Agent 用 `aru` 申请某 Mac 节点的 `agentdevice` 资源后，能对该节点上一台固定的 iOS 模拟器执行打开 App、读界面、点按、填写、滚动、等待、截图；归还租约时节点确认上游会话与设备占用都已释放，确认不了就隔离该资源等人工清理。

## 非目标

- iOS 真机、Android、多台手机同节点调度、云设备、remote proxy、MCP 托管。
- 录屏、日志、回放脚本（.ad）、replay/test/batch、install、任意 URL/deep link、launch 参数。
- 桌面控制（已有 desktop/cua）；Windows 节点。
- 自动重授不确定状态的资源；自动 daemon stop / `device release --stale` 补偿链。

## 为什么不是分区 / 删除 / 约定

- **分区**：每个租约一个上游 session（`aru-<leaseID>`，节点注入，调用方不可指定），ref frame 与 claim owner 天然按租约分开；但上游 daemon 与 claim store 每节点一份（每租约起 daemon 会被 claim 互斥挡住，且 `~/.agent-device/` 固定路径无法分区，契约文档红线 4），所以 daemon/claim 层不分区。
- **删除**：砍掉 Agent 侧的 `close` 动作——会话生命周期完全归节点（open 建会话、回收时节点 close），从而消除「Agent 已 close、回收再 close 得 SESSION_NOT_FOUND 怎么判」这一歧义（feasibility 文档末节张力）；砍掉 `daemon stop`、`device release`、所有脚本/录屏类命令。
- **约定**：资源名固定 `agentdevice`（无冒号，`lease.ValidateResource` 已接受）；CLI 版本钉死 0.21.37，升级须重录 testdata 后人工改钉；部署由运营者预装 Node/Xcode/agent-device 到固定绝对路径，节点不安装任何东西。

## 方案要点与已否决方案

- **要点**：
  1. 接法：节点逐调用 exec 固定绝对路径的 agent-device CLI（argv 数组、不经 shell），固定 env（`AGENT_DEVICE_NO_UPDATE_NOTIFIER=1`、`CI=1`、`AGENT_DEVICE_HOME`/`AGENT_DEVICE_CLAIMS_DIR`/`--state-dir` 指向节点配置的专属目录）、固定 `--daemon-transport socket`、`--json`、`--udid <配置>`、`--session aru-<leaseID>`；清空继承的 `AGENT_DEVICE_*` 其余变量。调用至多一次，无重试。
  2. Agent 动作（声明同名上游命令，参数子集按 testdata 录制）：`open`（仅 bundle id，正则校验）、`snapshot`（`-i`）、`get`（text，ref）、`is`（selector，不收裸 ref——契约红线 1）、`press`（ref，可选 settle）、`fill`（ref、text）、`type`（text）、`scroll`（方向、幅度）、`back`（in-app）、`wait`（毫秒，上限）、`screenshot`（输出文件走 aru 文件通道，节点分配路径，核对 `data.path` 等于分配路径）。全部 `Abortable=false`。
  3. 结果：解析 `{success,data|error}` envelope；`success:false` 映射为调用失败并只带 `error.code`/`message`（不回传 `logPath`/`diagnosticId` 等宿主路径）；rc 与 envelope 矛盾、非 JSON、rc=137 一律 RESULT_UNKNOWN 级失败，不重试。`open` 的 stderr Metro 提示不算失败。
  4. 审计明文白名单：枚举类与 ref（严格 `@e\d+` 语法）、数值；`text`、selector、bundle id 以外的字符串一律 HMAC。
  5. 回收（`CleanupSession`）：对 `aru-<leaseID>` 发一次 plain `close`；**结论只认 claim store 后置状态**——随后 `device status` 与 `device status --stale` 两个视图里都不存在 owner session 为 `aru-<leaseID>` 的 claim 才返回成功。close 返回 `Closed`、`SESSION_NOT_FOUND`（从未 open 或已失）、`source:"no-daemon"` 都只是线索；后置核验失败、输出不可解析、claim 归属不明一律返回错误，交给现有回收引擎隔离资源。不调 daemon stop、不调 release --stale。
  6. 健康检查/启动：`Start` 时执行 `--version` 必须等于钉死版本，否则 TOOL_UNAVAILABLE；不在调用路径上自动拉起或修复任何东西。
- **已否决**：
  - 托管 MCP stdio / 直连 daemon 协议：需要 Go 重写协议、MCP schema patch 版就破坏性变化（0.21.37 release notes）。
  - remote proxy：与 aru 认证/租约/文件/审计重复，且引入第二套 lease TTL。
  - 让 Agent 调 `close`：引入回收歧义（见删除）。
  - 以 close 的 rc/success 判回收：no-daemon 假绿（testdata `50d-close-no-daemon-startup-ceiling`）。
  - 回收时自动 `device release --stale`：会把不确定状态洗成「已释放」，违反「不确定即隔离」。

## 关键不变式

1. [实测] close rc=0 不等于释放（testdata 50d）→ 代码：`adapter/agentdevice` 的 CleanupSession；测试：喂 50d 原样 stdout + claim 仍存在的 device status，断言返回错误。
2. [实测] stale claim 默认视图隐藏（testdata 52/53）→ 测试：默认视图 `claims:[]`、`hiddenStaleClaims:1` + stale 视图有本 session 的 claim 时，断言回收返回错误。
3. [实测] SESSION_NOT_FOUND 不是失败也不是成功（testdata 36/50）→ 测试：36 + 两视图皆无本 session claim → 成功；36 + stale 视图有本 session claim → 错误。
4. 节点注入 session/udid/state-dir/env，调用方不可覆盖 → 测试：从适配器入口传入含 `session`/`udid`/`state-dir` 的参数，断言 fake CLI 实际收到的 argv/env 仍为节点值（或参数被拒）。
5. 至多一次 → 测试：fake CLI 记录调用次数；超时、坏 JSON、rc=137 都只调用一次。
6. 审计不泄漏 → D 卡测试：经真实 gateway 审计落库字节，`fill` 的 text 只出现 HMAC。
7. gateway 不依赖执行包 → 现有 `make lint` 的 `go list -deps ./gateway` 守卫。
8. 文件闭环 → D 卡测试：screenshot 经文件通道下载的字节 SHA 等于 fake CLI 写入的字节。

## 待验证前提

1. [推断] mutation 类动作（press/fill）在途被杀后不会晚到生效——卡 A 只测了被动 wait；E 卡在 mac-studio 手工清单中补测一次（press 进行中杀 CLI → 回收应隔离或后置核验通过且无晚到界面变化）。在此之前回收引擎对在途非 Abortable 调用的处理（超时即隔离）已兜底。
2. [推断] 节点 LaunchAgent 环境下 `~/.agent-device/{apple-runner,logs,snapshot-source}` 的增长可接受——E 卡记录一次完整验收后的体积。
3. [推断] 跨租约 ref 静默绑定（契约文档 39c 注）：因每租约新 session 且新 session 首次无 frame（testdata 39），旧 ref 只有在新租约已 snapshot 且编号碰撞时才会误绑；本期在文档与动作说明中明示「ref 只在本租约最新 snapshot 内有效」，不做额外机制。

## 验收路径

1. 入口：真实 `aru` CLI → 网关 → mac-studio 节点（LaunchAgent）。
2. 步骤：`aru lease acquire --device <mac 节点> --resource agentdevice` → `open com.apple.MobileAddressBook` → `snapshot` → `press` → `fill` → `screenshot`（下载文件核对字节）→ `aru lease release`。
3. 预期：每步返回上游 data；截图可下载；release 后节点日志显示回收成功，`device status` 两视图无残留；人为制造 claim 残留时资源进入 quarantined，`aru admin device clear` 后恢复。

## 拆卡

| 卡 | 目标 | 文件范围 | 依赖 |
|---|---|---|---|
| C | 声明 + 节点侧适配器（Invoke/BindSession/CleanupSession/Start 版本检查/config），用 testdata 原样字节作假上游 | `adapter/agentdevice/**`（不含 testdata，可读）、`docs/sessions/261116-agentdevice-adapter/design.md`（本文件入库） | 无（消费已合并的 testdata） |
| D | 注册与入口闭环：`gateway/decl_agentdevice.go`、`node/adapter_agentdevice.go` + 节点/网关端到端测试（租约→调用→文件→回收/隔离、审计 HMAC） | 上述文件及其 `_test.go` | C 合并后的 `adapter/agentdevice` 包 API |
| E | 部署文档 + mac-studio 手工验收（含待验证前提 1、2） | `docs/agentdevice-deployment.md`、`docs/agentdevice-manual-acceptance.md` | D 合并 |
