# 调研笔记：amontlabs/lcu 与 2026 年 macOS Computer Use 社区对比

- 调研日期：2026-11-26
- 调研目标：评估 [`amontlabs/lcu`](https://github.com/amontlabs/lcu)（解耦版 Codex Computer Use 运行时）在 macOS 上的真实效果，以及是否值得接入 `agent-remote-use`（`aru`）体系。
- 信息来源：
  1. `amontlabs/lcu` 仓库一手源码与文档（`README.md`、`docs/PARITY-STATUS.md`、`docs/PROVENANCE.md`、`docs/INSTRUCTIONS.md`、`docs/INSTALLATION.md`、`bin/lcu`、`adapters/client.mjs`）。
  2. 通过无头 Grok `x_search` 检索的 X 社区 2026 年 10–11 月一手实测原帖（12 条，均含原帖 URL、作者、日期与原文引用）。
  3. 本仓现有适配器代码（`adapter/desktop/`、`adapter/cua/`、`lease/lease.go`、`node/adapter_registry.go`）。

---

## 一、`amontlabs/lcu` 机制拆解

### 1. 定位与核心优势

`amontlabs/lcu`（MIT 协议，约 2.5k Star，活跃维护）将 OpenAI 官方 ChatGPT 桌面应用内置的 `unified-computer-use` 运行时（即 `cua_repl` MCP Server + 原生 helper / Sky CUA Service）解耦出来，以标准本地 stdio MCP Server 的形态暴露给任意宿主（Claude Code、Codex CLI、Pi、Oh My Pi、Hermes 等），且不需要 Codex 登录态。

其效果强的核心原因有两点：
- **Code Mode（JS REPL）而非原子单步调用**：向模型只暴露两个核心工具——`js` 和 `js_reset`。模型在单次调用里提交一段异步 JavaScript（调用 `cua.getState()`、定位元素、连串操作、等待、断言、截图），在本地沙箱 Node REPL 内批量执行，大幅减少多步操作时的往返轮次与上下文开销。
- **原版初始化指令与运行时**：直接复用本机已安装官方 ChatGPT App 中的二进制与 MCP `initialize` 指令，不自写外部 skill（LCU 早期版本曾尝试自写 skill，实测反而干扰模型首步行为，现已彻底移除）。

### 2. 平台边界与关键约束（一手源码核对）

| 维度 | 现状与约束 |
|---|---|
| **平台支持** | 正式支持 Apple Silicon macOS 与 Ubuntu 24.04 X11（arm64/x86-64）；**Windows 11 x64 目前处于延期/候选状态（deferred）**；不支持 Intel Mac、Wayland、musl Linux。 |
| **前置依赖** | 目标机必须预先安装官方 ChatGPT 桌面 App（macOS 需官方签名 App 并授予辅助功能与录屏权限）。LCU 不下载、不打包、不认证该 App。 |
| **审批模型** | `--approval auto` 只免除宿主（Claude Code / Codex CLI 等）的调用确认；**macOS 官方运行时强制 per-app 审批**，需用户在机器前通过 `lcu apps allow <App>`（触发 Touch ID 或密码）预批，Terminal / iTerm2 等被运行时硬拒。 |
| **macOS 主目录长度硬限制** | 官方签名 helper 绑定 `~/Library/Group Containers/2DC432GLL2.com.openai.sky.CUAService/IPC/computeruse.sock`，Unix socket 路径上限 103 字节，即 `/Users/` 后的用户名不能超过 13 个 ASCII 字符，否则启动直接失败（`Sky Computer Use native pipe startup failed`）。 |
| **`js_reset` 清理陷阱（关键源码发现）** | `adapters/client.mjs` 明确记载：`js_reset` 会停止原 trusted worker，而该 worker 持有各 turn 的 `turn_ended` hook。若未在 `js_reset` 之前先对运行过 `js` 的 turn 调用 `turn_ended`，macOS Sky 会残留键盘焦点 event tap，导致**全系统按键双击（double keystrokes system-wide）**。 |

---

## 二、X 社区一手实测对比（2026-10 至 2026-11）

### 1. 横评结论汇总

| 工具 | 35 任务 Mac 实测 | 速度与体验 | 强项 | 社区实测痛点 |
|---|---|---|---|---|
| **Codex Computer Use / LCU** | **34 / 35** | 真实点击与拖拽最稳 | 自绘界面、Canvas、复杂拖拽、读不到无障碍树的视觉兜底 | ChatGPT App 更新可能破坏 LCU；macOS Keychain/系统弹窗会卡住；软链 `CODEX_HOME` 有缺陷 |
| **cua (`cua-driver`)** | **33 / 35** | 常规任务 100% 准确，单步慢于 `agent-desktop`（计算器 5s vs 1.4s） | 11 月迭代后与 Claude/Gemini 配合极好，跨 Win/Mac | 早期纯后台无障碍树模式在 Canvas/拖拽上失手率高 |
| **agent-desktop** | **26 / 35** | **最快**（读界面 ~0.3s、后台输入 ~0.2s），不抢前台焦点 | 系统设置、Electron 应用、标准原生控件的静默后台操作 | 遇到读不到无障碍树的自绘 UI 无能为力 |

### 2. 一手原帖记录

1. **35 任务 Mac 横评**
   - URL: https://x.com/argofowl/status/2116818055607025905
   - 作者: `@argofowl` | 日期: `2026-11-01`
   - 原文引用:
     > i tested agent-desktop (opus 5.5) vs. cua (opus 5.5) and vs. codex's computer use (terra 6.1)
     >
     > agent-desktop finished 26 of 35 jobs on my mac
     >
     > cua finished 33, codex finished 34

2. **最新风向：cua 已基本追平，Codex 不再是一边倒碾压**
   - URL: https://x.com/argofowl/status/2125550644287479976
   - 作者: `@argofowl` | 日期: `2026-11-25`
   - 原文引用:
     > cua works great with gemini and claude, so codex computer use isn't the clear winner it used to be
     >
     > with fowlbrowser, neon and opus drive chrome cleanly so i don't miss their codex browser extension

3. **早期 8 任务对比（Canvas 与拖拽差异）**
   - URL: https://x.com/argofowl/status/2106389732322091475
   - 作者: `@argofowl` | 日期: `2026-10-03`
   - 原文引用:
     > same 8-task test: opus 5.5 on codex's engine got 6/8, codex itself got 6/8, cua driver got 3-4/8 at 4x the cost
     >
     > cua's background mode on mac only goes through accessibility, so canvases and drags just don't land

4. **社区推荐的三层组合打法**
   - URL: https://x.com/gengdaJ/status/2124138464434364909
   - 作者: `@gengdaJ` | 日期: `2026-11-21`
   - 原文引用:
     > 第一层原生接口：AE 跑 ExtendScript、剪映改草稿文件、Obsidian 改本地 Markdown、飞书和企微走官方 CLI
     > 第二层结构化后台：Obsidian、企业微信、访达和各软件菜单栏用 agent-desktop 读无障碍树静默点，不抢鼠标焦点
     > 第三层视觉兜底：只有剪映自绘导出面板、AE 弹窗、FocuSee、iPhone 镜像这类读不到树的地方，才切LCU（Codex的Computer Use）截图点击

5. **LCU 更新脆弱性与 agent-desktop 静默速度实测**
   - URL: https://x.com/Pluvio9yte/status/2119080693233754506
   - 作者: `@Pluvio9yte` | 日期: `2026-11-07`
   - 原文引用:
     > 我在自己的 Mac 上实测了一轮：
     > - 打开系统设置，读完整个界面 0.3 秒左右
     > - 点击「蓝牙」0.17 秒，页面切过去了，设备列表也读出来了
     > - 给不在前台的文本编辑输入一段中英文加数字，0.15 秒，读回来一字不差
     > - Electron 写的 App 也能读，侧栏、对话列表的文字都拿得到
     > - 整个过程我一直在用微信，前台一次都没被抢
     >
     > 我原来用 LCU，它要借 ChatGPT 桌面端里面的运行时，ChatGPT 一更新就可能坏，也卡过。今天卸了，换成 agent-desktop。

6. **agent-desktop vs cua 常规任务速度对比**
   - URL: https://x.com/Pluvio9yte/status/2119258980199682161
   - 作者: `@Pluvio9yte` | 日期: `2026-11-08`
   - 原文引用:
     > ① 系统设置，「通用」「蓝牙」来回切 20 次：agent-desktop 20/20，每次约 2.2 秒；Cua 20/20，每次约 2.0 秒
     > ② 计算器算 6×7=42，10 轮，每轮先清零：agent-desktop 10/10，每轮约 1.4 秒；Cua 10/10，每轮约 5 秒
     > ③ 后台给文本编辑输入中英混排，10 次：agent-desktop 10/10，约 0.2 秒；Cua 10/10，约 0.7 秒
     > 准确率：常规任务打平，都是全对。速度：点击和输入 agent-desktop 明显更快。

7. **Codex Computer Use 综合评价与现实坑点**
   - URL: https://x.com/blueemi99/status/2106719671688855681（`@blueemi99`，`2026-10-04`）
     > Only two things where they brutally lose to Codex are:
     > - Computer Use. I think everyone knows that, but Codex’s computer use is by far SOTA, better, faster, more capable than any other on the market, especially claude’s which is very bad
   - URL: https://x.com/BenjaminBadejo/status/2106801715689242819（`@BenjaminBadejo`，`2026-10-04`）
     > YOLO mode in the Codex desktop app is not true YOLO mode, and we all know it.
     > You need to let sudo/admin passwords be used by Codex for macOS Keychain prompts.
   - URL: https://x.com/_devalias/status/2125742453429084163（`@_devalias`，`2026-11-26`）
     > Fixing support for symlinked CODEX_HOME across browser use / computer use / JS REPL / etc would be a great start… has been crippled forever.

---

## 三、对 `agent-remote-use` 体系的决策结论

1. **定位**：将 LCU 作为 **仅限 macOS 的第三个可选桌面适配器（`desktop:lcu`）** 接入 `aru`，与现有的 `desktop:agent-desktop`（高速无障碍树静默操作）和 `desktop:cua`（通用跨平台桌面操作）并存、共用桌面互斥租约，专门补齐 macOS 自绘 UI、Canvas 与复杂拖拽场景的视觉兜底能力。
2. **明确边界**：只做 macOS（Apple Silicon 优先），不做 Windows/Linux；不启用 LCU 的 Chrome 表面（浏览器继续走 `webbridge` / `ego`）；目标机需预先安装 ChatGPT 桌面 App 与 LCU，并提前 `lcu apps allow` 预批被测 App。
3. **后续设计**：详见 [docs/sessions/lcu-macos-adapter/design.md](../sessions/lcu-macos-adapter/design.md)。
