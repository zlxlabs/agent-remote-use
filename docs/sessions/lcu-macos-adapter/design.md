# DESIGN-note：macOS 专属 LCU 桌面适配器（`desktop:lcu`）接入方案

## 目标

在安装了 `amontlabs/lcu` 与官方 ChatGPT 桌面端的 Apple Silicon macOS 节点上，通过配置 `lcu.json` 按需挂载 `desktop:lcu` 桌面资源，让远程 Agent 经 `aru` 网关申请租约后调用 Codex Computer Use（`cua_repl` 的 `js` / `js_reset` 与官方初始化引导），补齐自绘 UI、Canvas 与复杂拖拽场景的视觉兜底能力，同时与 `desktop:agent-desktop`、`desktop:cua` 和浏览器资源保持严格的桌面互斥与租约隔离。

## 非目标

- **不支持 Windows 或 Linux**：本方案只面向 macOS（`darwin`）；非 `darwin` 节点若放了 `lcu.json` 直接启动报错，不做静默跳过。
- **不启用 LCU 的 Chrome 扩展表面（`--chrome`）**：浏览器操作继续走 `webbridge` 与 `ego`，避免两套浏览器状态管理与站点审批弹窗打架。
- **不做远程交互式 App 审批弹窗**：无人值守场景无法在远端按 Touch ID；遇到未预批 App 发出的 MCP `elicitation/create` 时一律立即取消（`cancel`）并返回清晰错误提示，由人工提前在目标 Mac 上执行 `lcu apps allow <App>`。
- **不打包、不下载、不复制闭源组件或指令**：`aru` 仓内不保存任何 ChatGPT App 字节或拷贝版 Codex 指令文档，官方引导通过 `instructions` 动作从本机运行时的 MCP `initialize` 响应动态透传。
- **不做跨桌面后端自动降级（fallback）**：`desktop:agent-desktop`、`desktop:cua`、`desktop:lcu` 彼此独立声明、显式选择，绝不因其中一个失败而静默回退到另一个。

## 为什么不是分区 / 删除 / 约定

- **分区**：能否靠「给每个远程 Agent 单独配一台 Mac 直连 LCU」消除共享冲突？不行。`aru` 的核心场景就是少量共享 Mac 被多个远程 Agent（分布在 tailnet 内 Linux 开发机）轮流借用，必须经过网关认证、租约互斥、文件通道与审计；且 LCU 本机 stdio MCP Server 只服务本机宿主，天然不支持跨机共享。
- **删除**：能否直接砍掉 `desktop:lcu`，只靠现有的 `desktop:agent-desktop` + `desktop:cua`？在纯常规 App 场景可以，但在自绘 UI、Canvas、复杂拖拽等读不到无障碍树的 macOS 场景下，社区 2026-11 一手实测表明 Codex Computer Use（34/35）仍为视觉兜底天花板，用户已明确要求在 macOS 上接入以拉满效果上限。
- **约定**：能否靠「让 Agent 通过 `exec` 自己跑 `lcu`」的流程约定代替独立适配器？不行。`lcu` 是有状态常驻 stdio MCP Server，需要维护 JSON-RPC 会话、拦截 `elicitation/create` 防止挂死、在租约回收时按序执行 `turn_ended` → `js_reset` 防止 macOS Sky 残留键盘焦点 event tap（否则会导致全系统按键双击），且需把 MCP 返回的 base64 截图转为 `aru` 文件 ID；这些都无法靠 `exec` 约定保证，且会绕过桌面互斥与细粒度审计。

## 方案要点与已否决方案

### 方案要点

1. **资源命名与租约互斥（零改动 `lease/`）**
   - 声明 `Name: "lcu"`, `Resource: "desktop:lcu"`。
   - `lease.IsDesktop("desktop:lcu")` 已天然返回 `true`（`lease/lease.go` 按 `desktop:` 前缀判定），自动与 `desktop:agent-desktop`、`desktop:cua` 以及任意 `browser:*` 资源互斥，排队、防饿死与隔离语义全部复用现有状态机。

2. **显式配置与仅 macOS 准入（fail fast）**
   - 节点数据目录存在 `lcu.json` 时启用，缺失则完全不挂载（与 `cua.json` 一致）。
   - `lcu.json` 形状（`DisallowUnknownFields` 严格校验）：
     ```json
     {
       "bin": "/Users/mac/.local/share/lcu/current/bin/lcu",
       "max_timeout_ms": 120000
     }
     ```
   - `bin` 必须是绝对路径且可执行；`runtime.GOOS != "darwin"` 时若存在 `lcu.json` 直接返回配置错误，不静默忽略。
   - 启动探活校验：检查当前用户 `$HOME` 对应的 Sky socket 路径长度不超过 103 字节（规避官方 helper 硬限制导致静默启动失败），并拉起 `lcu` 完成一次 MCP `initialize` 握手，失败则按 `adapterLifecycle.Start()` 契约将 `desktop:lcu` 标为不可用（不拖垮同机其他资源）。

3. **动作声明（`adapter/lcu/decl`，纯数据，网关与节点共用）**
   - 注册入口：`gateway/decl_lcu.go` + `node/adapter_lcu.go`（遵守 `AGENTS.md` 规范，不改 `gateway.go` / `node.go` 列表）。
   - 所有动作 `Capability: "ui"`、`Abortable: false`（单次 JS 执行在外部原生 helper 中不可安全中断）。
   - 暴露 3 个动作：
     - `instructions`：无入参；返回上游 MCP `initialize` 响应里的 `instructions` 原文及 `tools/list` 摘要，供远程 Agent 首调或上下文压缩后获取官方原版引导。
     - `js`：透传合并后的官方 `js` 入参（`code` / `completion_summary` / `timeout_ms`，与 `amontlabs/lcu` 的 `mergedToolDescriptor` 对齐）；节点注入本租约绑定的 `(sessionId, turnId)` 元数据；参数 `code` 与 `completion_summary` 默认走 HMAC 审计（不进明文白名单），仅 `timeout_ms` 进 `AuditPlainFields`。
     - `js_reset`：无入参；节点先对当前租约执行 `turn_ended` 再执行上游 `js_reset` 并轮换 upstream `turnId`，安全清空 JS 沙箱变量。

4. **MCP 截图与二进制结果转 `aru` 文件通道**
   - 上游 `js` 工具返回的 MCP `content` 数组中若包含 `type: "image"`（base64 PNG/JPEG），节点侧解码落盘到本调用专属输出目录，并在返回 JSON 中输出相对路径数组/字段（经 `FileFields.Output` 由 `node/finish.go` 统一映射为 `aru` 文件 ID），避免大体积 base64 撑爆网关载荷与 Agent 上下文。

5. **未预批 App 快速失败（防挂死）**
   - 节点侧 stdio MCP client 注册 `elicitation/create` 处理器：收到上游审批请求时，立即回复 `{action: "cancel"}`，同时从请求参数提取 App 名称/提示文本记录到当前在途调用上下文，调用结束后向 Agent 返回明确错误（提示目标 App 未预批，需在目标 Mac 本机运行 `lcu apps allow <App>`）。

6. **常驻进程生命周期、按序回收与故障上报**
   - `adapter/lcu` 实现 `adapterLifecycle`（`Start()` / `Close()`）与显式 `CleanupSession(leaseID, "desktop:lcu")`（满足 PR #315 清理契约）。
   - 每次租约内调用 `js` 时记录当前租约对应的 `(sessionId, upstreamTurnId)` 是否已跑过 `js`。
   - **租约归还 / 过期回收（`CleanupSession`）严格按序执行**：
     1. 若该租约运行过 `js`，先向仍在存活的 worker 发送 host-only `turn_ended`（释放 macOS Sky 的键盘焦点 event tap）；
     2. 再调用 `js_reset` 清空 JS 沙箱状态并轮换 turnId；
     3. 若上述步骤任一步超时或进程异常，强制终止子进程并报错（让网关按清理失败走隔离 `quarantined`，绝不伪造清理成功）。
   - 常驻 `lcu` 子进程在活跃租约期间意外退出时，通过 `OnLost` 回调上报 `resource_lost`（对齐 PR #318）。

### 已否决方案

- **每次 `js` 调用临时启停一次 `lcu` 进程**：已否决。每次冷启动需重新签名校验、握手与拉起 `cua_node`，延迟高达数秒，且破坏同租约内多步 `js` 共享变量的 Code Mode 核心优势。
- **在 `aru` 仓内内置一份静态 Codex Computer Use Skill 文档**：已否决。闭源指令版权边界不清且随 ChatGPT App 升级漂移，LCU 上游自己也已验证静态 skill 会干扰模型首步行为并彻底删除。
- **同时启用 `--chrome` 表面替代 `webbridge`/`ego`**：已否决。LCU 的 Chrome 路径依赖外部扩展连接和按站点审批弹窗，无多 profile 并发隔离，不如 `aru` 现有 `webbridge`/`ego` 适合多 Agent 共享。

## 关键不变式

1. [实测] 桌面互斥无需改写 `lease/`：`lease.IsDesktop("desktop:lcu") == true` 已由 `lease/lease.go` 的 `desktop:` 前缀逻辑保证，后续在 `lease/lease_test.go` 补充 `desktop:lcu` 互斥用例锁死。
2. [待实现] 网关包依赖隔离：`go list -deps ./gateway` 不得依赖 `adapter/lcu` 非 `/decl` 包（由 `make lint` 现有检查与 `gateway/decl_lcu.go` 锁死）。
3. [待实现] 非 `darwin` 平台 fail fast：`lcu.LoadConfig` / `attachLcu` 在非 `darwin` 节点遇到 `lcu.json` 返回明确错误，不静默忽略（由 `adapter/lcu/config_test.go` 与 `node/adapter_lcu_test.go` 锁死）。
4. [待实现] 清理顺序不变式：`CleanupSession` 在存在已执行的 `js` turn 时，必须严格先发 `turn_ended`、成功后再发 `js_reset`；绝不跳过 `turn_ended` 直接 `js_reset`（由 `adapter/lcu/lcu_test.go` 断言跨边界 JSON-RPC 帧序列锁死）。
5. [待实现] 审批不挂死不变式：上游发来 `elicitation/create` 时，节点侧必须立即回 `{action: "cancel"}` 并在结果中带回目标 App 预批提示，不阻塞等待至超时（由 `adapter/lcu/lcu_test.go` 锁死）。
6. [待实现] 截图落盘不变式：上游返回 `type: "image"` content block 时，节点写入当前调用输出目录并通过 `FileFields.Output` 暴露，响应正文不夹带原始 base64（由 `adapter/lcu/lcu_test.go` 与 `node` e2e 测试锁死）。

## 待验证前提

1. [推断] 真实 Apple Silicon Mac 上 `lcu`（stdio MCP Server）的实际 JSON-RPC 2.0 报文形状（`initialize` 响应结构、`tools/list` 的 `js`/`js_reset` schema、`js` 调用时 `_meta` 中 session/turn 字段名、`turn_ended` 工具名与入参、截图 `image` block 字段、`elicitation/create` 参数形状）尚未在本机录制。**实现 Card 1 前必须先在真实 Mac 上录制一组真实夹具存入 `adapter/lcu/testdata/`**，遵循 `AGENTS.md`「假上游的请求和响应形状必须来自真实上游的录制」规则。
2. [推断] `node/finish.go` 的 `FileFields.Output` 当前是否支持字符串数组字段（一次 `js` 脚本可能返回多张截图）还是仅支持单路径字段；Card 1 实现前需核对 `node/finish.go` 实际实现，决定输出结构是单图字段还是支持多图数组。

## 拆卡路线图（3 张有界卡）

1. **Card 1（前置录制 + `adapter/lcu/decl` 与核心 MCP 客户端）**
   - 范围：真机录制 `testdata` 协议夹具；新增 `adapter/lcu/decl/decl.go`、`adapter/lcu/config.go`、`adapter/lcu/mcp.go`、`adapter/lcu/lcu.go` 及完整表驱动单测（含跨边界 JSON-RPC 帧断言、清理顺序、`elicitation` 即时拒绝、截图落盘、socket 路径长度校验）。
2. **Card 2（网关/节点接线 + 端到端闭环测试）**
   - 范围：新增 `gateway/decl_lcu.go`、`node/adapter_lcu.go` 及测试；接入 `adapterLifecycle`、`CleanupSession`、`OnLost`（`resource_lost`）；补充 `lease/lease_test.go` 互斥用例与真实网关+节点 e2e 测试（申请 `desktop:lcu` → 调 `instructions` / `js` 取回截图文件 ID → 归还验证先 `turn_ended` 再 `js_reset`）。
3. **Card 3（部署文档与 macOS 真机手工验收）**
   - 范围：更新 `docs/deploy.md`、`docs/deploy.zh-CN.md`（`lcu.json` 配置、ChatGPT App + LCU 安装、`lcu apps allow` 预批流程、用户名 13 字符限制），沉淀真机手工验收清单并在真实 Apple Silicon Mac 上完成端到端实测。

## 验收路径

1. **入口**：远程 Linux 客户端通过 `aru` CLI（或 `aru mcp`）向已配置 `lcu.json` 的 Apple Silicon macOS 节点申请 `desktop:lcu` 租约并执行调用。
2. **步骤**：
   - 执行 `aru lease acquire --device <mac> --resource desktop:lcu --ttl 15m`；同时验证另一持有者申请 `desktop:agent-desktop` 或 `desktop:cua` 返回 `BUSY`。
   - 调用 `instructions` 取回官方初始化引导文本。
   - 调用 `js` 对一个已预批的 Mac App（如 TextEdit 或自绘 UI 测试窗口）执行 `cua.getState()` + 截图，并用 `aru file get` 拉回截图文件验证 PNG 非空。
   - 对一个未预批的 App 调用 `js`，验证立即快速失败并返回 `lcu apps allow` 提示，不卡死。
   - 调用 `aru lease release`，验证节点日志与录制断言按序完成 `turn_ended` → `js_reset`，且目标 Mac 物理键盘无双击异常。
3. **预期**：全链路 `make lint`、`make test` 绿，真机手工验收清单逐项通过。
