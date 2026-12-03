# agent-remote-use（aru）

**状态：** 0.x · **许可证：** [FSL-1.1-MIT](LICENSE) · **[English](README.md)**

`aru` 是一个薄网关，让多个 AI Agent 安全共用少量真实的 Windows、macOS 和 Linux 设备。
Agent 通过租约借用设备，操作它的桌面或已登录的浏览器 profile，传输文件，然后归还——
每一步都有认证、可审计。「在真实 Windows 上验证过」从一句口头话变成一份能核查的证据。

https://github.com/user-attachments/assets/d63fafed-16ab-4ca5-a325-91a3a96dc78c

<sub>60 秒介绍。动画是流程示意，不是真机演示。[下载 MP4](https://github.com/zlxlabs/agent-remote-use/releases/download/v0.1.0/aru-intro-zh.mp4)</sub>

## 解决什么问题

跑 AI Agent 的团队需要真实桌面和真实已登录浏览器做验证和日常工作。接入 `aru` 前，
应把 computer use 与 browser use 上游工具配置为只听 `127.0.0.1`：WebBridge 的 profile
参数必须显式给回环 `--addr`，缺失或外绑会使该资源不可用；节点不扫描操作系统套接字，
其他上游的绑定行为需在部署时核验。把无认证端点暴露到共享网络有被直接访问的风险，
也没有占用控制。`aru` 不动上游工具，只加一层薄层，做五件事，别的都不做：

1. **认证** —— 三类令牌（`agent`、`node`、`admin`），只存哈希，可吊销。
2. **租约** —— 每台设备内的互斥：桌面租约独占；每个浏览器 profile 同一时刻
   只有一个持有者；不同 profile 可并行。
3. **转发** —— 工具调用原样转发到设备上的节点；`aru` 不自创统一动作词汇，
   适配器负责接入。
4. **文件** —— 与租约绑定的字节级上传/下载，构建包和产物不靠人工搬运就能到设备。
5. **审计** —— 每次调用记录谁、做了什么、在哪台设备、何时发生、结果与状态。

桌面和浏览器操作仍由上游工具（agent-desktop、cua-driver、WebBridge、ego、amontlabs/lcu）
承担，以适配器方式接入。可选的 `desktop:lcu` 需要本机安装官方 ChatGPT 桌面 App（提供
Codex Computer Use 运行时），且仅支持 Apple Silicon macOS。

## 适合与不适合

**适合：**

- 典型路径：Agent 跑在 Mac 上，去远控 Windows 或另一台 Mac。只在本机用的那台电脑
  不必装 `aru`。
- 你的 Agent（CLI 或 MCP 客户端）需要真实的 Windows/macOS/Linux 桌面和已登录浏览器
  profile，而且多个 Agent 共用少量机器。
- 手机目标：iOS 模拟器、安卓模拟器或 USB 连接的安卓真机，挂在 Mac 节点上，
  经 agent-device 适配器操控。
- 全部流量都在私有网络内——局域网，或跨网时用 Tailscale 这类 overlay。网关用自生成的
  TLS 身份提供 HTTPS，只监听私网地址（不面向公网）；客户端与节点都固定（pin）该身份。

**不适合（第一版）：**

- 只有一台本机：Agent 和桌面已经共用回环地址，不必装 `aru`。
- 面向公网暴露。
- 无头 Linux 可运行网关和客户端角色。使用桌面工具的节点必须运行在已登录且未锁定的桌面会话中；Linux 节点不检测锁屏或非交互会话。
- OIDC/SSO、Web 控制台、实时画面与人工接管、网关高可用、虚拟机快照回滚、
  现场交接、细粒度策略引擎都明确不在第一版范围。

## 架构

一个 Go 二进制，三种运行模式：`gateway`、`node` 和客户端命令。节点**主动**连网关；
设备不开任何入站端口。WebBridge 的 profile 参数必须显式给回环 `--addr`（缺失或外绑
会使该资源不可用）；节点不扫描操作系统套接字，其他上游的绑定行为需在部署时核验。

```mermaid
flowchart LR
    AG["AI Agent<br/>(aru CLI 或 stdio MCP)"]
    G["aru 网关<br/>认证 / 租约 / 转发 / 文件 / 审计"]
    N["aru 节点<br/>在已登录的桌面会话里"]
    U["上游工具<br/>WebBridge --addr 必须回环，其余上游部署时核验<br/>桌面：agent-desktop、cua-driver、lcu（仅 Apple Silicon macOS）<br/>浏览器：WebBridge、ego<br/>exec：子进程（需显式开启）"]
    AG -- "HTTPS + Agent 令牌<br/>租约 / 调用 / 文件 / 证据" --> G
    N -- "主动外连 WSS + 节点令牌" --> G
    N -- "连接上游端点；WebBridge --addr 必须回环" --> U
```

网关把租约和审计存进本地磁盘上的 SQLite 和文件存储。每次调用都带唯一 ID，
按至多一次执行——绝不自动重发；断线表现为 `RESULT_UNKNOWN`，由 Agent 自己决定下一步。

## 安全模型

- 节点主动外连网关；设备不暴露端口。设备上没有任何东西能从网络直达，除非经过网关。
- `aru up --install`、`aru up --run` 与 `gateway run --tls` 以自生成的长期 TLS 身份提供
  HTTPS；客户端与节点固定（pin）该身份（公钥的 SHA-256），不匹配即拒绝连接——没有明文回退，也不静默
  接受新证书。`gateway run` 不带 `--tls` 仍是明文 HTTP，放在你自己的 TLS 反代后面。
- WebBridge 的 profile 参数必须显式给回环 `--addr`；缺失或外绑会使该资源不可用。
  节点不扫描操作系统套接字，其他上游的绑定行为需在部署时核验。
  控制端或目标机配置完成后可运行 `aru doctor`，检查服务、连通性和设备状态；节点角色
  会对数据目录的 `webbridge.json` 做同一回环判定（检查项 `node-webbridge-loopback`，
  未配置 webbridge.json 时不输出该项）。
- 令牌只存哈希，创建时显示一次，可吊销。
- 审计默认只存工具参数的 HMAC；每个适配器单独声明哪些字段可以明文记录。
- `raw` 只由令牌能力授权。`exec`（在设备上执行命令）默认关闭，只有节点和
  Agent 令牌**两端**都开启才生效。
- 调用至多一次：重复的调用 ID 不会再次执行，任何地方都没有自动重发。

信任边界是「哪个令牌能碰哪台设备」；它防误操作，不防持有合法令牌的恶意 Agent。
完整信任模型与已接受风险见设计文档。

## 状态与适配器

接入 Agent 请看 [Agent 接入指南](skills/aru/SKILL.md)；升级步骤见[部署升级指南](docs/deploy.zh-CN.md#升级)。

0.x 软件。桌面、浏览器（WebBridge 与 ego）和 cua-driver 链路已在真实的
macOS 与 Windows 机器上实测；每个预发布版本的细节见
[Releases 页](https://github.com/zlxlabs/agent-remote-use/releases)。单文件二进制
覆盖 linux/darwin/windows 的 amd64/arm64 六个平台。

| 资源 | 适配器 | 上游 | 部署 | 说明 |
|---|---|---|---|---|
| `desktop:agent-desktop` | 内置 | [agent-desktop](https://github.com/vercel-labs/agent-desktop) | [Mac](docs/deploy.zh-CN.md#mac-节点) / [Windows](docs/deploy.zh-CN.md#windows-节点) | 默认桌面后端。与 `desktop:cua` 不能同时被租用。 |
| `desktop:cua` | 内置 | [cua-driver](https://github.com/trycua/cua) | [cua-driver](docs/deploy.zh-CN.md#cua-driver-桌面后端可选) | 可选的第二套桌面后端，与 agent-desktop 互斥。 |
| `desktop:lcu` | 内置 | [amontlabs/lcu](https://github.com/amontlabs/lcu) | [macOS `desktop:lcu`](docs/deploy.zh-CN.md#macos-desktoplcu-桌面后端可选) | 可选；仅支持 Apple Silicon macOS；与 `desktop:agent-desktop`、`desktop:cua` 互斥；已验证 LCU 版本 `0.15.0`。 |
| `browser:webbridge:<profile>` | 内置 | [WebBridge](https://www.kimi.com/en/features/webbridge)（闭源） | [WebBridge](docs/deploy.zh-CN.md#webbridge-配置) | 用已登录的 Chrome 加扩展。 |
| `browser:ego:<profile>` | 内置 | [ego](https://github.com/citrolabs/ego-lite)（ego 本体闭源，仓库里是 skill 和文档） | [ego](docs/deploy.zh-CN.md#ego-浏览器配置) | 每个 profile 有独立数据目录；节点需开 `--allow-exec`，令牌需带 `exec` 能力。 |
| `ios-sim` / `android-emu` / `android-phone` | 内置 | [agent-device](https://github.com/callstack/agent-device) | [agentdevice](docs/deploy.zh-CN.md#agentdeviceios-模拟器--安卓模拟器--安卓真手机可选) | 挂在 Mac 节点上；安卓真机经 USB 连接。 |
| `exec` | 内置 | — | — | 进程执行，双端显式开启 |
| `echo` | 内置 | — | — | 测试替身，自动化测试与下方快速试用都用它 |

## 快速试用：不需要真实设备

运行 `aru call` 与 `aru lease release` 时使用 JSON 中的 `lease` 句柄（`--lease <lease-handle>`），不要把跟踪用的 `lease_id` 当句柄。
全程不涉及桌面、浏览器或任何上游工具。下面的 `--platform linux` 节点只是
echo 演示用的标签，不涉及真实桌面节点。

构建当前宿主平台的二进制（宿主机不需要 Go 工具链）。Docker 里传入宿主的
`GOOS`/`GOARCH`；本机已有 Go 1.25 时直接
`CGO_ENABLED=0 go build -o aru ./cmd/aru`（Windows 产物名为 `aru.exe`）。

Docker `-e GOOS=` / `-e GOARCH=` 取值：Linux 为 `linux`/`amd64` 或 `arm64`；
macOS 为 `darwin`/`arm64`（Intel 为 `amd64`）；Windows 为 `windows`/`amd64`。

```bash
docker run --rm --user "$(id -u):$(id -g)" -e HOME=/tmp -e GOFLAGS=-buildvcs=false \
  -e GOOS=<host-goos> -e GOARCH=<host-goarch> \
  -v "$PWD":/src -w /src golang:1.25 \
  bash -ec 'CGO_ENABLED=0 go build -o aru ./cmd/aru'
./aru version   # → aru dev protocol 5
```

初始化并启动网关（终端 1）：

```bash
./aru gateway init --data-dir "$HOME/aru-demo/gw"
# 打印一次管理员令牌，并写入 "$HOME/aru-demo/gw/admin.token"（权限 0600）
./aru gateway run --listen 127.0.0.1:8090 --data-dir "$HOME/aru-demo/gw"
# … listening on 127.0.0.1:8090
```

注册演示设备和 Agent 令牌（终端 2，需管理员令牌）：

```bash
export ARU_GATEWAY=http://127.0.0.1:8090 ARU_TOKEN=<管理员令牌>
./aru admin device add --name dev1 --platform linux
# {"name":"dev1","platform":"linux","tags":null,"token":"aru_node_…"}
./aru admin token create --kind agent --user agent-a --resources dev1:echo
# {…,"token":"aru_agent_…"}
```

启动只提供回显资源的节点（终端 3）：

```bash
./aru node run --gateway http://127.0.0.1:8090 \
  --token <device add 返回的节点令牌> --device dev1 \
  --data-dir "$HOME/aru-demo/node" --enable-echo
# … device=dev1 connected boot_id=boot_…
```

跑通闭环（终端 2，Agent 令牌）：

```bash
export ARU_GATEWAY=http://127.0.0.1:8090 ARU_TOKEN=<Agent 令牌>
./aru lease acquire --device dev1 --resource echo --holder demo-a
# {"lease_id":"l_…","lease":"…","resources":["echo"],"ttl_seconds":900,…}
# lease_id 是跟踪标识；lease 才是 call/release 使用的句柄。
./aru call --lease <lease-handle> --resource echo --tool echo \
  --params '{"message":"hello from aru"}'
# {"call_id":"c_…","result":{"params":{"message":"hello from aru"},"tool":"echo"},
#  "status":"SUCCEEDED"}
./aru lease release --lease <lease-handle>
# {…"reclaim_pending":true,"reclaim_reason":"release"…}
./aru status
# dev1 显示 status "online"
```

Ctrl-C 停掉网关和节点；`rm -rf "$HOME/aru-demo"` 清理现场。令牌只显示一次，
往下走之前先保存。

## 让你的 Agent 带你装

让 Claude Code、Codex 或 Cursor 代办控制机上的操作，但信任根授权必须由你亲自完成：

```text
请帮我把 aru 配置为控制端。先阅读部署指南 https://raw.githubusercontent.com/zlxlabs/agent-remote-use/main/docs/deploy.zh-CN.md 和 Agent Skill https://raw.githubusercontent.com/zlxlabs/agent-remote-use/main/skills/aru/SKILL.zh-CN.md。公开仓库地址是 https://github.com/zlxlabs/agent-remote-use。使用下面的命令安装控制端：
curl -fsSL https://github.com/zlxlabs/agent-remote-use/releases/latest/download/install.sh | ARU_ROLE=control sh
然后帮我检查当前机器，并安装、启动 aru 控制端及 MCP/Skill 集成。如果需要我批准 `aru pair`、在另一台设备运行 `aru join`，或点击操作系统权限弹窗，请先停下来，明确告诉我需要执行的命令或批准事项。等我确认后，再帮我运行 `aru doctor --device <name> --test` 验收。不要绕过证书 pin 或安全提示。
```

| Agent 可以代劳 | 必须由你亲自操作 |
|---|---|
| 安装/管理网关、配置 MCP、运行诊断、创建资源受限令牌 | 批准 `aru pair`；携带一次性邀请运行 `aru join`；批准 macOS 签名/TCC（辅助功能与屏幕录制）以及 Windows SmartScreen/UAC 或交互桌面提示 |

部署完成后查看[日常使用速查](docs/usage.zh-CN.md)。完整步骤见[真实部署](docs/deploy.zh-CN.md)。

## 真实部署

控制端、目标机和客户端按五步接入；配对前先让三台机器安装同一 Release。**控制端**（Mac
或 Linux）承载网关；**目标机**（Windows、macOS 或 Linux）是 Agent 操作的设备。`aru up`
在 [Tailscale](https://tailscale.com) 可用时使用其地址，并以内置 TLS 身份提供 HTTPS，只监听私网地址。
跨网络访问时，在所有需要连接网关的机器上安装 Tailscale。

1. **控制端：安装 aru 并让网关常驻**（安装到 `~/.local/bin`；不在 `PATH` 时请补上）：

   ```bash
   curl -fsSL https://github.com/zlxlabs/agent-remote-use/releases/latest/download/install.sh | ARU_ROLE=control sh
   aru up --install
   ```

   控制端安装不会安装 agent-desktop，也不做代码签名。`aru up --install` 会安装并启动
   macOS 用户级 LaunchAgent 或 Linux systemd 用户服务；关闭终端后仍会运行。用户级服务要求
   开机自动登录：重启后要等用户登录才会恢复。Mac 合盖挂起会暂停网关，休眠期间过期的租约会丢。
   `aru up --run` 留作前台调试。

2. **控制端：生成邀请。**

   ```bash
   aru pair
   ```

   `aru pair` 先打印与控制端二进制 Release 版本固定的 macOS、Windows 安装命令，再打印单次
   有效的 `aru1:` 邀请串并等待。目标机直接执行打印的命令即可保证版本一致；邀请 10 分钟过期。

3. **目标机：安装该版本并加入。** 执行第 2 步打印的安装命令，然后运行：

   ```bash
   aru join
   ```

   Windows 安装器按 `SHA256SUMS` 校验 aru 二进制，并按锁定的 SHA-256 校验 agent-desktop 压缩包；
   二进制未签名，可能出现 SmartScreen 提示。macOS 节点安装也会安装 agent-desktop、校验其锁定 SHA-256，
   并检查本地签名 setup（仅当证书尚未受信任时才会出现系统确认框）。
   将邀请串粘贴到 `aru join`；它从 stdin 读取，核对网关证书 pin、注册设备并安装常驻服务。
   macOS 节点 LaunchAgent 也会启动授权引导：每次进程启动至多请求一次授权，并对未就绪的必授权项
   各打开一次对应系统设置页；`aru join` 最多显示 10 分钟授权进度。请在系统设置里给 aru 本体授权
   （TCC 负责进程；agent-desktop 作为其子进程沿用该授权），不要把 agent-desktop 拖进列表；未就绪时
   服务仍会运行，可稍后排查。旧手工部署的 Mac/Windows 设备重新运行 `aru join` 会替换原有
   `com.zlxlabs.aru-node` LaunchAgent 或 `aru-node` 计划任务，旧节点令牌文件不会被删除。
   服务定义不含令牌、网关地址或 pin。`aru pair` 打印 macOS 和
   Windows 安装命令；Linux 目标机需先安装相同 Release，再运行 `aru join`。

4. **控制端：批准设备。**`aru pair` 显示设备、平台、请求资源和授权含义：Agent 可看屏幕、控制键鼠、
   使用当前登录态。输入 `y` 批准（`exec` 不经配对授予）。
   批准后会等待节点上线，最长 60 秒；成功时打印「节点已连接」和下一步命令。超时不会撤销批准；
   到目标机运行 `aru doctor` 检查节点服务和网关连通性。

5. **验证并使用设备。**跑一次真实桌面调用；测试只报告窗口数量并归还租约：

   ```bash
   aru doctor --device <device-name> --test
   aru status
   aru status --watch
   ```

   终端里的 `aru status` 显示表格，`--watch` 每两秒刷新；输出到管道或加 `--json` 时仍输出 JSON。
   CLI 租约与调用示例：

   ```bash
   aru lease acquire --device <device-name> --resource desktop:agent-desktop --holder demo-a
   aru call --lease <lease-handle> --resource desktop:agent-desktop --tool list-windows --params '{}'
   aru lease release --lease <lease-handle>
   ```

   MCP 客户端可用 `aru mcp install` 把 `aru mcp` 注册为 stdio MCP 服务器（Claude Code；写配置前会预览）。

### 设备退出

在目标机运行 `aru leave`（可用 `--config <node.json>` 指定配置）。网关可达时会先原子吊销节点令牌、删除所有 Agent 对该设备的授权并断开节点；存在有效或待回收租约时拒绝退出，保留本地配置。退出成功后会停止并删除 aru 常驻服务、`node.json` 和节点令牌文件；数据目录里的其他配置（如 `lcu.json`、cua、ego、WebBridge）会保留并在输出中列出。

若网关连接失败，`aru leave` 仍会卸载本地节点并以非零退出，提示「本地已移除，控制端仍待吊销」及补偿命令。网关恢复可达后，在控制端执行 `aru admin device remove --name <设备名>`。同名设备之后可重新配对加入，但旧 Agent 授权不会恢复。

### 故障排查与审计

控制端和目标机都可运行 `aru doctor` 检查本机已配置的角色；加 `--json` 输出结构化结果。
节点角色定位实际的 node.json：显式 `--config <路径>` 优先，其次读已安装节点服务定义
（`aru join --data-dir` 写出的那份），最后才是默认数据目录。
查询近期调用审计记录请在命令行运行 `aru admin audit list`，需要管理员令牌（不提供 MCP 操作）。
返回调用、租约、设备、资源、工具标识，状态、创建时间、持有者用户名和参数哈希；不返回参数值或结果原文。

本路径的信任模型：控制端本机 Agent 视为受信（同一用户、令牌在同一磁盘）；邀请串单次有效；
节点令牌只存在目标机的节点配置里，网关只存哈希。

## 第三方上游组件

版本以 [docs/deploy.zh-CN.md](docs/deploy.zh-CN.md) 当前固定或记载的为准；固定版本是为了能核对
校验和、能回滚。

| 组件 | 用途 | 何时需要 | 固定版本 | 许可证 |
|---|---|---|---|---|
| [agent-desktop](https://github.com/vercel-labs/agent-desktop) | `desktop:agent-desktop` 资源 | 桌面操控 | 1.0.2 | see upstream |
| [cua-driver](https://github.com/trycua/cua) | 可选的第二套桌面后端 | `desktop:cua` | `cua-driver-rs-v0.41.2` | MIT |
| [amontlabs/lcu](https://github.com/amontlabs/lcu) | 可选视觉桌面后端 | `desktop:lcu` | `0.15.0` | MIT；需要本机官方 ChatGPT 桌面 App 提供的 Codex Computer Use 运行时 |
| [WebBridge](https://www.kimi.com/en/features/webbridge) 守护进程 + 浏览器扩展（闭源） | `browser:webbridge:<profile>` | 浏览器操控 | 守护进程 2.0.32，见 docs/deploy.zh-CN.md | 闭源 |
| [ego](https://github.com/citrolabs/ego-lite)（ego 本体闭源，仓库里是 skill 和文档） | 备选的 `browser:ego:<profile>` 后端 | 浏览器操控 | 未验证，见 docs/deploy.zh-CN.md | 本体闭源 |

## 开发

宿主机不需要 Go 工具链——两个目标都在 Docker `golang:1.25` 镜像里跑：

```bash
make lint   # gofmt、go vet、三个发布目标的交叉编译
make test   # go test -race ./...
```

`make dist VERSION=x.y.z` 产出六个发布平台二进制和 `SHA256SUMS`。入门见
[CONTRIBUTING.md](CONTRIBUTING.md)；权威设计、验收反例与真机验证记录见
[设计文档](docs/designs/agent-remote-use.md)。

## 许可证

本项目采用 [FSL-1.1-MIT](LICENSE) 许可，允许内部使用、修改及非竞争性用途，但禁止将本软件作为竞争性商业产品或服务提供。
每个版本在发布两年后自动转为 MIT 许可。安全问题请按 [SECURITY.md](SECURITY.md) 负责任地
报告，不要开公开 issue。
