# 多端验证闭环里的设备操控（2026-11-05）

## 范围与结论

问题：Agent 开发要做验证闭环，软件又要在 Windows、macOS，以及手机上检查。Agent 能不能操控这些平台上的设备。

结论：能。桌面侧已有同一套计算机使用接口覆盖 macOS、Windows 与 Linux，本机直接操作，配对或中继后可以控制另一台机器。手机侧已有按无障碍树或截图驱动模拟器、真机和托管设备的开源客户端。多个 Agent 争用同一台设备时，现成的授权形态是独占租约、按角色签发的令牌，以及把客户端绑到云账号的 OAuth 或 API key。还没有一套已经统一三端、并带统一授权的产品。

另一类产品让人用手机、平板或浏览器续接跑在自己电脑上的编码会话。代码执行和文件系统留在那台电脑上。它们解决的是人怎么远程接着干，不是把 Windows、Mac 或手机交给 Agent 操控。

证据等级：**Partial**。下列说法来自各项目 README、文档或论文。这次没有在真机、模拟器或云设备上实际执行点击和输入。能力矩阵页、云端控制面是否开源、以及部分许可证，按文末「未核实」处理，不写成已确认。

## 桌面：同一接口覆盖三套系统

| 项目 | 许可证 | 被控端 | 接到另一台机器的方式 |
|---|---|---|---|
| [OpenDesk](https://github.com/vitalops/opendesk) | MIT | macOS、Windows、Linux，同一套 Computer 接口 | 局域网配对。帧为 msgpack，配对用 X25519，帧加密为 ChaCha20-Poly1305。三系统都支持局域网远程控制与 mDNS 发现。安装项 `opendesk[remote]` |
| [Cua](https://github.com/trycua/cua) | SDK 与 Cua Driver 为 MIT；cua-spacesd 为 FSL-1.1-MIT，源码可用 | 本地虚拟机、容器，以及任何运行 cua-spacesd 的计算机。Driver 经 CLI、MCP 或类型化 SDK 覆盖这三套桌面 | spacesd 是沙箱内守护进程，在 3211 端口以 gRPC 提供进程、文件与桌面能力。`cua host setup` 让主机经 cua.ai 中继可达，不必做端口转发 |
| [E2B Desktop](https://docs.e2b.dev/use-cases/computer-use) | 这篇计算机使用文档没写许可证。desktop 仓库根 LICENSE 是 Apache-2.0；SDK 源码已迁到 E2B monorepo，那份许可证本次未核对 | 新建的 Ubuntu 22.04 加 XFCE 沙箱。文档没写 Windows 或 macOS 桌面 | 画面经 VNC 流到浏览器。鼠标、键盘和截图走 Desktop SDK |
| [OSWorld](https://github.com/xlang-ai/OSWorld) | Apache-2.0 | `provider_name` 在 VMware、VirtualBox、Docker、AWS、Modal、Daytona 之间切换。Docker 路径的客户机为 Ubuntu 或 Windows | AWS 上需开放 5000（后端）、5910（NoVNC）和 8006（VNC） |
| [Windows Agent Arena](https://github.com/microsoft/WindowsAgentArena) | MIT | 只面向 Windows。在 Docker 里跑 Windows 11 虚拟机，需要 Windows 11 Evaluation ISO，黄金镜像约 30GB。虚机内的 Python 服务接收并执行 Agent 命令 | 本地可在 http://localhost:8006 观看，也可用 Azure ML 并行部署 |
| [vnc-computer-use](https://github.com/EYHN/vnc) | MIT | 任何已经开着 VNC 的桌面。连接示例包含 macOS 屏幕共享。它不自带桌面系统，也不启动 Windows、macOS 或 Linux 桌面 | 后台用 vncdotool 保持连接。CLI 经 Unix domain socket 与该进程通信，做截图、点击和键盘输入。README 没有 RDP |

桌面侧要单独记住的边界：

- OpenDesk 已读 README 把远程控制写成局域网配对和 mDNS 发现，没有看到跨公网中继的说明。
- Cua 主 README 把 Space 描述为本机 macOS 虚拟机或 Linux/Omarchy 镜像，以及自有云账号中的实例。不能据此认为产品化 Space 镜像已经与 Windows 客户机并列。Windows 作为被控端来自 Driver 表述，以及另行读过的 cua-spacesd 平台表。
- OSWorld 只在 VirtualBox 注意事项中提到 Apple 芯片上的 macOS 可能支持不好。不能把它写成与 Ubuntu、Windows 同等可用的第三种客户机。
- Apache Guacamole、RustDesk、rdp-cli 这次没有读到面向 Agent 的统一计算机使用接口和对应许可证原文，因此没有列入上表。RustDesk 作为给人用的远程桌面，见后文。

## 手机，以及和桌面是否走同一套动作

| 项目 | 许可证 | 被控端 | 动作从哪来 |
|---|---|---|---|
| [agent-device](https://github.com/callstack/agent-device)（Callstack） | MIT | iOS 模拟器/真机、Android 模拟器/真机。同一 CLI 还通过无障碍树操控 macOS，通过 AT-SPI 操控 Linux，并用同一批命令驱动 BrowserStack、AWS Device Farm、TestMu AI 和 Limrun 上的托管设备 | 同一套 CLI、内置 MCP 和 Node.js API。读取无障碍树快照，按 ref 执行 press、fill，并保存截图。各目标支持深度和命令子集不同 |
| [Midscene.js](https://github.com/web-infra-dev/midscene) | 以仓库为准，本次结论不依赖其许可证原文 | ADB 上的 Android 设备与模拟器、WebDriverAgent 上的 iOS 设备与模拟器，以及 macOS、Windows、Linux 桌面 | 同一套 Agent API。先按截图的外观和位置定位，再点击、输入或滚动。README 未覆盖无障碍树或第三方设备农场 |
| [mobilerun](https://github.com/droidrun/mobilerun)（droidrun） | MIT | 只做移动端：Android 与 iOS 的真机、模拟器，以及它自己的云端 Android 与 iOS 手机。平台表没有桌面操控目标 | 界面/无障碍树加截图，完成点击、滑动和输入 |
| [UI-TARS](https://github.com/bytedance/UI-TARS)（字节） | 以仓库为准，本次结论不依赖其许可证原文 | 桌面和手机不在同一动作接口里。`COMPUTER_USE` 面向 Windows、Linux、macOS 的鼠标键盘。`MOBILE_USE` 面向移动设备或 Android 模拟器 | 移动端额外包含 long_press、open_app、press_home、press_back。桌面应用主要提供本地和远程的 computer 与 browser 操作器。本次没有看到 iOS 真机或设备农场执行器 |

手机侧要单独记住的边界：

- agent-device 的能力矩阵页面本次未逐项打开。只能确认命令覆盖随目标变化，不能断定桌面与手机的每个命令参数完全一致。
- mobile-mcp 与 Mobilerun 的云真机由各自托管服务提供。本次只核对开源客户端 README，没有核实云端控制面本身是否开源。
- Midscene README 未提及 BrowserStack 等第三方设备农场。这不能证明其 SDK 完全无法接入云手机。

## 一头设备、一头 Agent 授权

多个 Agent 同时要同一台设备时，读到的是三种现成形态，外加一篇架构论文。

### Simlock：独占租约

[Simlock](https://incubator.callstack.com/simlock/docs/introduction/how-it-works) 调度多个 Agent 共享的模拟器、仿真器和已登记真机。持有期间不再分给别人。默认 TTL 15 分钟，最长 4 小时。结束后模拟器或仿真器先擦除，真机则卸载登记之后新装的应用。没有可用设备时按到达顺序排队。

这是约定式独占：不隐藏其他设备，也不拦截直接调用 `xcrun simctl`。

跨机时，网关按 worker、agent、operator 签发令牌。secret 只显示一次，且只保存哈希。agent 令牌就是一个 requester，默认同时只能持有一份租约。本机从 Claude Code、Codex、pi 的会话取出 requester，同一会话里的子代理共用这一身份。其他工具设置 `SIMLOCK_AGENT_ID`，重复申请返回 `REQUESTER_ALREADY_LEASED`。本次没有读 Access control 页，不能列出三种令牌各自允许的完整操作。

### Phone Harness：绑到云账号

[Phone Harness](https://github.com/phone-harness/mcp) 的托管 MCP 不在设备上做配对，也不要求本机有 Mac 或 adb。用 OAuth 范围 `phone:drive` 或 Bearer API key 把 Agent 客户端绑到云账号。自建 HTTP 模式不保存凭据，每个请求的 bearer 原样转发到 Phone Harness Cloud，没有 bearer 则返回 401。

已读文档没有说明两个 Agent 同时对同一个 `device_id` 调用 `phone_start_device` 时谁占用、是否互斥。核对中排除过一条过宽的说法：除列出设备外的工具都要带 device id 并不成立。README 写明前两个工具都不要该 id，`phone_start_device` 可以不指定设备并启动临时 Android 模拟器。按分钟计费、等待就绪，以及停止云端 Android 按分钟计费，有原文；打开 URL、安装应用、读剪贴板或录屏，已读 README 里没有。

### phongent/Mika：局域网发现后明文 HTTP

[phongent 的 REMOTE-IOS.md](https://github.com/mylea1/phongent/blob/main/REMOTE-IOS.md) 写的局域网接入是：UDP mDNS/Bonjour 发现 `_mika-agent._tcp`，安卓端允许后把授权凭据存进 iOS 钥匙串，之后用无 TLS、无证书或指纹校验的明文 HTTP 传申请和指令，默认是带认证的 `GET /events?heartbeat=30`。文档自己写明，当时安卓机离线，真实局域网配对尚未验证。配对流程只能当作仓库内的设计说明。

### Aura：论文里的身份证件

[Aura（arXiv:2602.10915）](https://ar5iv.labs.arxiv.org/html/2602.10915) 提出用 Agent Identity Card 连接设备侧内核与 Agent。证件绑定开发者身份、应用包代码签名和终端用户账号，并用静态能力边界 `S_max` 限制该 Agent 所能请求的最大域和语义权限。System Agent 与 App Agent 的通信都经 TEE 支撑的 Agent Kernel，高影响操作留下不可否认的端上审计。这是架构提案。评估在模拟设备和 mock API 上，不是已交付产品的运行记录。

阿里云无影 Agentic Mobile 的已读文档只写每个实例独立容器、自定义镜像和网络黑白名单，以及 MobileUseAgent 与 OpenClaw 可一起用。没有写多 Agent 如何调度或租用同一台云手机，所以不放入上表。

## 人用手机续接自己电脑上的会话

这些产品的手机端是人的窗口。Agent 仍在已连接的电脑上运行。

| 产品 | 人在手机上能做什么 | 任务实际跑在哪 |
|---|---|---|
| [Claude Code Remote Control](https://code.claude.com/docs/en/remote-control) | 用手机、平板或浏览器续接本机正在运行的 Claude Code 会话 | 代码执行和文件系统留在本机。电脑必须保持开机，且本机进程继续运行 |
| [Happy](https://happy.engineering/mobile-app/) | 查看并指挥电脑上的编码 Agent：开会话、发消息、处理权限请求、停止回合或切换模型 | Agent 在电脑上运行。手机本身不运行 Agent，也不是被 Agent 操控的设备 |
| [Agents Anywhere](https://www.agents-anywhere.com/) | 跨桌面、手机和浏览器管理并续接电脑上已有的 Codex、Claude Code 或 DeepSeek Harness 会话 | 手机负责人的操作。任务在已连接的工作设备上执行 |
| [Every Agent](https://github.com/qinhaiqinshui/everyagent) | 用手机、平板或浏览器查看并接管跑在自己电脑上的任务 | 被遥控的是经出站 WebSocket 连上来的本机 worker。README 列出 26 个内置插件，本次只核到产品定位，以及沙箱、git、模型池、子 Agent 等描述，没有逐个插件排除设备操控插件 |
| [ChatGPT / Codex Remote connections](https://developers.openai.com/codex/remote-connections) | 在主机项目里新开或继续聊天、发后续指令、批准动作，并查看输出和截图 | 这一层是人用手机访问已连接电脑上的会话。主机上可以另行启用 Computer Use，远程操作者仍是使用手机的人 |
| [RustDesk](https://rustdesk.com/llms.txt) | 人用的控制端远程查看和操作主机。支持无人值守访问、双向文件传输、会话内文字聊天和会话录制 | 主机与控制端覆盖 Windows、macOS、Linux 和 Android。iOS 应用只作为控制端。官方产品说明没有把它定义成供 Agent 调用的异构设备中间件 |

AgentsRoom 不能整站划进这一类。它的手机同步页把手机描述成人的遥控器，工作仍在桌面执行；同站 Chrome control 明确让代理通过 MCP 驱动另一台机器上的真实 Chrome。

## 按要验的一端来选

按文档里已经写明的能力选，不必先找一个三端统一产品。下面是选型，不是实测排名。

1. 已有的 Mac、Windows 或 Linux 开发机、测试机：OpenDesk 做局域网配对。目标已经开着 VNC 时，用 vnc-computer-use。
2. 云端或虚拟机里的干净桌面：Linux 用 E2B Desktop 或 OSWorld。只要 Windows 11，用 Windows Agent Arena。
3. iOS / Android 模拟器、真机或设备农场，并且希望命令和桌面尽量同形：agent-device。多个 Agent 抢设备时加上 Simlock 的独占租约。
4. 只想按截图点，桌面和手机走同一套 API：Midscene.js。
5. 本机没有 Mac，也不想装 adb，只要云端手机：Phone Harness 的托管 MCP。它的已读文档没有写同一 `device_id` 的互斥。

## 来源

- [S1] vitalops/opendesk README — https://raw.githubusercontent.com/vitalops/opendesk/main/README.md
- [S2] trycua/cua README，并对照 cua-spacesd README — https://raw.githubusercontent.com/trycua/cua/main/README.md
- [S3] E2B Docs: Computer use — https://docs.e2b.dev/use-cases/computer-use
- [S4] xlang-ai/OSWorld README，并对照 AWS provider 指南 — https://raw.githubusercontent.com/xlang-ai/OSWorld/main/README.md ；https://raw.githubusercontent.com/xlang-ai/OSWorld/main/desktop_env/providers/aws/AWS_GUIDELINE.md
- [S5] microsoft/WindowsAgentArena README 与 LICENSE — https://raw.githubusercontent.com/microsoft/WindowsAgentArena/main/README.md
- [S6] EYHN/vnc README、LICENSE 与 pyproject.toml — https://raw.githubusercontent.com/EYHN/vnc/main/README.md
- [S7] [S8] callstack/agent-device README — https://raw.githubusercontent.com/callstack/agent-device/main/README.md
- [S9] Midscene.js README — https://raw.githubusercontent.com/web-infra-dev/midscene/main/README.md
- [S10] droidrun/mobilerun README — https://raw.githubusercontent.com/droidrun/mobilerun/main/README.md
- [S11] bytedance/UI-TARS README — https://raw.githubusercontent.com/bytedance/UI-TARS/main/README.md
- [S12] Simlock: How it works — https://incubator.callstack.com/simlock/docs/introduction/how-it-works
- [S13] Simlock: Set up a gateway — https://incubator.callstack.com/simlock/docs/gateway/setup
- [S14] phone-harness/mcp README 与 self-hosting — https://raw.githubusercontent.com/phone-harness/mcp/main/docs/self-hosting.md
- [S15] phongent REMOTE-IOS.md — https://raw.githubusercontent.com/mylea1/phongent/main/REMOTE-IOS.md
- [S16] Blind Gods and Broken Screens，arXiv:2602.10915 — https://ar5iv.labs.arxiv.org/html/2602.10915
- [S17] Claude Code Remote Control — https://code.claude.com/docs/en/remote-control
- [S18] Happy mobile app — https://happy.engineering/mobile-app/
- [S19] Agents Anywhere — https://www.agents-anywhere.com/
- [S20] qinhaiqinshui/everyagent README — https://raw.githubusercontent.com/qinhaiqinshui/everyagent/main/README.md
- [S21] Codex Remote connections — https://developers.openai.com/codex/remote-connections ；https://learn.chatgpt.com/docs/remote-connections
- [S22] RustDesk llms.txt — https://rustdesk.com/llms.txt

原始调研报告在本次 deep-research 运行的 scratch `report.md`。正文引用的是该报告里核对后保留的说法。两条被验证排除的过宽表述是：mobilerun「必要时改为键入」（文档回退只是截图加坐标点击）；Phone Harness「除列出设备外的工具都要带 device id」（前两个工具不要该 id，`phone_start_device` 可以不指定设备）。
