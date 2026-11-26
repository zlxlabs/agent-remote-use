# DESIGN-note：macOS 专属 LCU 桌面适配器（`desktop:lcu`）接入方案（v2，融合 Codex 与 Claude Opus 5 架构咨询）

## 目标

在专供 Agent 接管、已安装 `amontlabs/lcu` 与官方 ChatGPT 桌面端的 Apple Silicon macOS 节点（如专用 Mac Studio）上，通过配置 `lcu.json` 按需挂载 `desktop:lcu` 桌面资源，让远程 Agent 经 `aru` 网关申请租约后调用 Codex Computer Use（`cua_repl` 的 `js` / `js_reset` 与官方初始化引导），在**常规受支持 App 接近零人工授权**的前提下，补齐自绘 UI、Canvas 与复杂拖拽场景的视觉兜底能力，并与 `desktop:agent-desktop`、`desktop:cua` 及浏览器资源保持严格的桌面互斥与租约隔离。

## 非目标

- **不支持 Windows 或 Linux**：本方案只面向 macOS（`darwin`）；非 `darwin` 节点若存在 `lcu.json` 直接启动报错，不做静默跳过。
- **不启用 LCU 的 Chrome 扩展表面（`--chrome`）**：浏览器操作继续走 `webbridge` 与 `ego`，避免两套浏览器状态管理与站点审批弹窗冲突。
- **不把审批弹窗转给远端 Agent**：不提供远程交互式审批 UI；上游发来的 `elicitation/create` 一律按 `lcu.json` 中设备所有者预先配置的 `app_approval` 策略在节点本地即时响应（受管 Mac 选 `session`），未知形状或不在预期范围的请求一律 `cancel`。
- **不打包、不下载、不复制闭源组件或指令**：`aru` 仓内不保存任何 ChatGPT App 字节或拷贝版 Codex 指令文档，官方引导通过 `instructions` 动作从本机运行时的 MCP `initialize` 响应动态透传。
- **不做跨桌面后端自动降级（fallback）**：`desktop:agent-desktop`、`desktop:cua`、`desktop:lcu` 彼此独立声明、显式选择，绝不因其中一个失败而静默回退到另一个。

## 为什么不是分区 / 删除 / 约定

- **分区**：能否靠「给每个远程 Agent 单独配一台 Mac 直连 LCU」消除共享冲突？不行。`aru` 的核心场景是少量共享 Mac（如一台 Mac Studio）被多个远程 Agent 轮流借用，必须经过网关认证、租约互斥、文件通道与审计；且 LCU 本机 stdio MCP Server 不支持跨机共享。
- **删除**：能否直接砍掉 `desktop:lcu`，只靠现有的 `desktop:agent-desktop` + `desktop:cua`？在常规 App 场景可以，但在自绘 UI、Canvas、复杂拖拽等视觉兜底场景下，Codex Computer Use（社区 35 任务横评 34/35）仍为当前天花板，且用户明确要求以 Mac Studio 实测为准拉满 macOS 视觉能力上限。
- **约定**：能否靠「让 Agent 通过 `exec` 自己跑 `lcu`」的流程约定代替独立适配器？不行。`lcu` 是有状态双向 stdio MCP Server，需要节点处理 `elicitation/create` 审批、按序执行 `turn_ended` → `js_reset` 防止 macOS Sky 残留键盘焦点 event tap（否则引发全系统按键双击）、将大体积 base64 截图落盘走 `aru` 文件通道，并受桌面租约互斥约束；这些都无法靠 `exec` 约定可靠保证。

## 方案要点与已否决方案

### 方案要点

1. **资源命名与租约互斥（零改动 `lease/`）**
   - 声明 `Name: "lcu"`, `Resource: "desktop:lcu"`。
   - `lease.IsDesktop("desktop:lcu")` 已天然返回 `true`（`lease/lease.go`），自动与 `desktop:agent-desktop`、`desktop:cua` 及任意 `browser:*` 资源互斥（`fs` 为现有伴随资源例外）。

2. **显式配置与仅 macOS 准入（fail fast）**
   - 节点数据目录存在 `lcu.json` 时启用，缺失则完全不挂载。非 `darwin` 节点存在 `lcu.json` 直接启动报错。
   - `lcu.json` 形状（`DisallowUnknownFields` 严格校验，无隐式默认）：
     ```json
     {
       "bin": "/Users/mac/.local/share/lcu/current/bin/lcu",
       "version": "<pinned-lcu-version>",
       "app_approval": "session",
       "deny_bundle_ids": ["com.openai.chat"],
       "max_timeout_ms": 20000
     }
     ```
   - `app_approval` 必填，三选一：`session`（受管专用 Mac 推荐：自动接受当前有效租约内唯一在途 `js` 发起的合规原生 App 审批，范围限 `session`）、`cancel`（人机共享 Mac：一律取消并提示本机预批）、`always`（仅在实测证明 `session` 往返有明显性能问题时启用）。
   - `deny_bundle_ids` 可选，仅作防误操作护栏（非安全边界）；命中时回 `decline`。所有未知形状、URL/凭据表单或非在途调用的 `elicitation/create` 一律回 `cancel`。
   - `max_timeout_ms` 须与 `aru` 三层预算匹配（网关 `ui` 默认 60s、`aru mcp` 45s 返回预算、节点非可中止调用 30s 排空上限）：默认 15000ms、上限 ≤20000ms（可在卡 0 实测后微调，严禁设到 120000ms）。
   - `Start()` 预检：校验 `bin` 绝对路径可执行、版本比对、有效 Sky socket 路径字节数 ≤103 字节、并执行一次轻量 `initialize` + `tools/list` 握手后退出；失败按 `adapterLifecycle.Start()` 标为资源级不可用，不拖垮同机其他资源。

3. **进程形态：每租约一个 `lcu` 子进程（首调启动、归还退出）**
   - 租约内首次获准调用（`instructions` 或 `js`）时启动专属 `lcu` stdio 子进程，由节点生成新的上游 `(sessionId, turnId)`。
   - 节点通过 `registerCallAdapter` 获取可信 `CallContext`（`LeaseID`、`DispatchID`、`LeaseDir`），不经 `sessionBinder` 篡改调用参数。
   - 同租约内对 `js` / `js_reset` 串行化，并发请求直接返回 `BUSY`（不排队、不重试）。
   - 进程意外退出时通过 `OnLost` 上报 `resource_lost`（对齐 PR #318）。

4. **对外动作声明（`adapter/lcu/decl`，纯数据，网关与节点共用）**
   - 注册入口：`gateway/decl_lcu.go` + `node/adapter_lcu.go`（不改 `gateway.go` / `node.go` 列表）。
   - 保留 3 个动作（均 `Capability: "ui"`、`Abortable: false`）：
     - `instructions`：无入参；返回当前握手取得的官方 `instructions` 原文、运行时版本及工具摘要，并在 `js` 描述中提示首调/压缩后读取。
     - `js`：透传真实录制的普通对象参数（`code` 必填、`timeout_ms` 可选且受 `max_timeout_ms` 约束、`title` 可选 1..80 字符；实测 ChatGPT `26.1120.50957` 无 `completion_summary` 与 `oneOf`）；`code` 与 `title` 默认走 HMAC 审计，仅 `timeout_ms` 进 `AuditPlainFields`；返回结果附带本次自动审批的审计摘要（`{bundle_id, decision, scope}`）。
     - `js_reset`：会话内清空 REPL 变量（内部先 `turn_ended` 再 `js_reset` 并轮换 `turnId`），语义写明不会撤销 App 上已产生的界面改动。
   - `turn_ended` 与 `elicitation/create` 响应全部由节点内部持有，不暴露给远端 Agent。

5. **截图文件通道（适配 `node/stage_finish.go` 现有契约）**
   - `node/stage_finish.go` 只替换顶层或 `data` 下声明的**单个绝对路径字符串**，不支持数组与相对路径。
   - 节点解析 MCP `content` 中的 `type: "image"`（base64 PNG/JPEG），对单帧/字节数/图片数设界，用 `json.Decoder` 或大缓冲避免 `bufio.Scanner` 64 KiB 爆帧，解码落盘到 `CallContext.LeaseDir` 下的绝对路径，填入声明在 `FileFields.Output` 的固定标量槽位（如 `image_1`…`image_4`；若超出则显式返回 `images_omitted: N`，不静默丢弃），响应正文绝不夹带原始 base64。

6. **按序回收与防双击（`CleanupSession`）**
   - 发出 `js` 前即登记该租约使用过的 `(sessionId, turnId)`，覆盖报错、审批拒绝、超时与断线路径；`LeaseReleased` 回调不得提前清除清理所需的 turn 记录。
   - 回收顺序：**停止接纳新调用 → 等在途返回 → 在原 worker 上确认 `turn_ended` 成功 → 调用 `js_reset` → 关闭 stdin 并等待子进程退出**。
   - 任一步失败、超时、`isError` 或进程提前崩溃导致无法证明 Sky 已清洁时，返回清理错误交由网关隔离（`quarantined`），绝不伪造成功；迟到在途调用返回后经 `healInflightReclaim` 走补清理。

### 已否决方案

- **跨租约常驻单 `lcu` 进程**：已否决。跨租约完全依赖 `js_reset` 隔离风险高；ChatGPT 后台自动更新会导致常驻进程 `native pipe` 失效，逼出复杂重启/重试逻辑；且 `session` 审批会跨租约泄漏。改用每租约一个子进程后，`session` 审批与 REPL 状态天然随租约销毁。
- **使用 `always` 作为默认自动审批**：已否决。会持久化写入宿主用户 Group Container JSON，脱离 `aru` 回收体系并污染人工使用；配合每租约子进程，自动答复 `session` 已能实现常规 App 零人工。
- **未预批 App 一律 `cancel` 等人工跑 `lcu apps allow`**：已否决（仅保留为共享人机场景的 `app_approval: "cancel"` 选项）。不符合专用 Mac Studio 全自动接管目标。
- **复用 `adapters/client.mjs`（引入 Node 桥接层）**：已否决。扩大运行时依赖，且其 `reset` 在 `turn_ended` 失败后会继续重置，不满足 `aru` 严苛回收证明要求。
- **在 `aru` 仓内内置拷贝版 Codex 指令文档**：已否决。版权边界不清且随 App 升级漂移。

## 关键不变式

1. [实测] 桌面互斥复用现有状态机：`lease.IsDesktop("desktop:lcu") == true`（`lease/lease.go`），在 `lease/lease_test.go` 补充 `desktop:lcu` 互斥用例锁死。
2. [实测] 文件通道契约：`node/stage_finish.go` 仅替换声明的单个绝对路径字符串，不处理数组（已核实源码 `node/stage_finish.go:54-57`）。
3. [待实现] 网关依赖隔离：`go list -deps ./gateway` 不得依赖 `adapter/lcu` 非 `/decl` 包（`make lint` + `gateway/decl_lcu.go` 锁死）。
4. [待实现] 仅 macOS + 显式配置 fail fast：非 `darwin` 存在 `lcu.json` 或缺 `app_approval` / `version` 时拒绝挂载（`adapter/lcu/config_test.go`、`node/adapter_lcu_test.go` 锁死）。
5. [待实现] 审批策略与未知请求 fail-closed：`session` 模式仅对当前唯一在途 `js` 的已录制原生 App 审批回 `accept(session)`；命中 `deny_bundle_ids` 回 `decline`；未知形状/URL/凭据表单回 `cancel`（`adapter/lcu/lcu_test.go` 锁死）。
6. [待实现] 顺序回收防双击：只要发出过 `js`，`CleanupSession` 必须先确认 `turn_ended` 成功，再 `js_reset` 并等待子进程退出；任一步失败即报错不伪造清洁（`adapter/lcu/lcu_test.go` 跨边界帧序列断言锁死）。
7. [待实现] 同租约串行 + 超时有界 + 零 base64 泄漏：同租约并发 `js`/`js_reset` 立即 `BUSY`；`timeout_ms` 超出 `max_timeout_ms` 拒绝；MCP `image` 落盘到 `LeaseDir` 绝对路径并经 `FileFields.Output` 映射，响应不含 base64（`adapter/lcu/lcu_test.go` + e2e 锁死）。

## 卡 0 真机实证结论（2026-11-26，Apple Silicon Mac Studio）

已在真实 Apple Silicon Mac Studio（`macOS 26.7.2`、`ChatGPT.app 26.1120.50957` / `com.openai.codex`、`LCU 0.15.0` `--runtime-only`、经 `aru` LaunchAgent 会话执行）完成协议录制与核心假设验证，脱敏夹具存入 `adapter/lcu/testdata/macos-lcu-0.15.0/recorded_frames.json`：

1. [实测] **冷启动与延迟极低**：`initialize` + `tools/list` 冷启动仅 **0.29s**；首次 `cua.getApp("com.apple.finder")`（含自动审批与读回完整无障碍树）总耗时 **0.61s**（REPL 201ms）；`takeScreenshot()` 仅 **137ms**。每租约起一个子进程几乎无感。
2. [实测] **精确协议与参数形状**：
   - `tools/list` 返回 `js`、`js_add_node_module_dir`、`js_reset`、`turn_ended` 四个工具。
   - `js` 入参：`code`（必填）、`timeout_ms`（可选 integer ≥1，默认 30000）、`title`（可选 string 1..80）。
   - `turn_ended` 入参：`hook_event_name`（必填 `"Stop"`）、`session_id`（必填）、`turn_id`（必填）。
   - 上游在 `elicitation/create` 的 `_meta.x-codex-turn-metadata` 中给出连接级 `{session_id, turn_id}`（形如 `lcu-<uuid>` / `lcu-<uuid>-connection`）。
3. [实测] **`session` 自动审批全程零弹窗且不污染持久白名单**：收到 `elicitation/create`（`_meta.codex_approval_kind: "mcp_tool_call"`, `_meta.connector_id: "computer-use"`, `_meta.persist: ["session", "always"]`, `_meta.tool_params.app`）后，回传 `{"action":"accept","content":{},"_meta":{"persist":"session"}}` 立即通过，无任何人工弹窗，结束后 `ComputerUseAppApprovals.json` 仍不存在。
4. [实测] **真实截图与多图行为**：`takeScreenshot()` 返回 `{"type":"image","mimeType":"image/jpeg","data":"<base64 ~184KB>"}`（远小于 MCP `file_get` 5 MiB 上限）；若脚本同时调 `takeScreenshot()`（默认自动 emit）和 `nodeRepl.emitImage()` 会产出多张图，验证了固定多图槽位（`image_1`…`image_4` + `images_omitted`）的必要性。
5. [实测] **清理顺序与 REPL 留存**：调用 `turn_ended` 后 REPL 变量完整保留（`AFTER_TE=123`）；用连接真实 `(session_id, turn_id)` 按 `turn_ended` → `js_reset` → 关闭退出的顺序，stderr 零错误、零 SIGKILL、零未结束 turn 告警。
6. [实测] **硬拒 App 与 TCC 归属**：`com.apple.Terminal` 27ms 立即报错 `Computer Use is not allowed to use the app 'com.apple.Terminal' for safety reasons.`；TCC 辅助功能与录屏权限归属签名后的 `Codex Computer Use.app` 与 `ChatGPT.app`，在 `aru` LaunchAgent 会话下已直接生效。
7. [实测] **Socket 路径长度**：实测 `SOCK_LEN=101`（≤103 字节上限）。

## 剩余待验证前提

1. [推断] 强杀 `lcu` 子进程（`kill -9`）后物理键盘是否残留双击以及恢复方式（留待 Card 3 手工验收清单确认）。
2. [推断] ChatGPT App 后台自动更新后在途/新租约的实际行为与关闭自动更新方式（留待 Card 3 部署文档确认）。

## 拆卡路线图

0. **Card 0（前置 · Mac Studio 真机勘察与录制，不写 `aru` 代码）**
   - 完成上述 5 项真机验证，产出脱敏协议夹具（`testdata`）与实测结论回填本设计单；确认「普通新 App 零人工 + 清理无双击 + 视觉效果有明确收益」后再进入编码。
1. **Card 1（`adapter/lcu/decl` 与核心客户端）**
   - 基于录制夹具实现配置校验、双向 stdio MCP 客户端（大帧支持）、每租约子进程管理、审批策略（`session`/`cancel`/`always` + `deny_bundle_ids` + 未知形状 `cancel`）、顺序清理（`turn_ended` → `js_reset` → 退出）、并发返回 `BUSY` 与图片槽位落盘；全表驱动单测 + 跨边界帧断言。
2. **Card 2（网关/节点接线与端到端闭环）**
   - 新增 `gateway/decl_lcu.go`、`node/adapter_lcu.go`（`registerAdapterAttacher` + `registerCallAdapter` + `adapterLifecycle` + `SessionCleaner` + `OnLost`）；补 `lease/lease_test.go` 互斥用例、回收/迟到自愈与真实网关+节点 e2e 测试。
3. **Card 3（部署文档与 LaunchAgent 手工验收）**
   - 更新 `docs/deploy.md`、`docs/deploy.zh-CN.md`（Mac Studio 一次性 TCC 授权、关闭自动更新、`lcu.json` 配置、103 字节 socket 路径约束与更新恢复），并在真实 LaunchAgent 会话完成手工验收。

## 验收路径

1. **入口**：远程客户端经 `aru` CLI / `aru mcp` 向已配置 `lcu.json`（`app_approval: "session"`）的 Mac Studio 节点申请 `desktop:lcu` 租约。
2. **步骤**：
   - `aru lease acquire --device <mac> --resource desktop:lcu --ttl 15m`，验证另一持有者申请 `desktop:agent-desktop` / `desktop:cua` 返回 `BUSY`。
   - 调用 `instructions` 取回官方原版引导。
   - 调用 `js` 操作一个未在持久白名单中的普通 Mac App（含自绘 UI / 拖拽与截图），验证全程零人工弹窗，并通过 `aru file get` 取回截图验证图片非空且进入模型。
   - 触发命中 `deny_bundle_ids` 与未知 elicitation 用例，验证即时 `decline`/`cancel` 不挂死。
   - `aru lease release` 后验证 `turn_ended` → `js_reset` → 子进程退出顺序，检查物理键盘无双击；二次申请新租约验证旧 REPL 变量与旧 `session` 授权不泄漏。
   - 验证版本不符报 `tool_unavailable`、长时间 `js` 期间归还先隔离后自愈。
3. **预期**：`make lint`、`make test` 全绿，Mac Studio LaunchAgent 实机验收清单逐项通过。
