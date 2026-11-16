# agent-remote-use（aru）

**状态：** alpha / 预发布 · **许可证：** [Apache-2.0](LICENSE) · **[English](README.md)**

`aru` 是一个薄网关，让多个 AI Agent 安全共用少量真实的 Windows、macOS 和 Linux 设备。
Agent 通过租约借用设备，操作它的桌面或已登录的浏览器 profile，传输文件，然后归还——
每一步都有认证、可审计。「在真实 Windows 上验证过」从一句口头话变成一份能核查的证据。

## 解决什么问题

跑 AI Agent 的团队需要真实桌面和真实已登录浏览器做验证和日常工作。现有的
computer use 与 browser use 上游工具出于安全考虑只听 `127.0.0.1`，只有本机能用；
把它们接到共享网络上通常意味着无认证端点和没有占用控制。`aru` 不动上游工具，
只加一层薄层，做五件事，别的都不做：

1. **认证** —— 三类令牌（`agent`、`node`、`admin`），只存哈希，可吊销。
2. **租约** —— 每台设备内的互斥：桌面租约独占；每个浏览器 profile 同一时刻
   只有一个持有者；不同 profile 可并行。
3. **转发** —— 工具调用原样转发到设备上的节点；`aru` 不自创统一动作词汇，
   适配器负责接入。
4. **文件** —— 与租约绑定的字节级上传/下载，构建包和产物不靠人工搬运就能到设备。
5. **审计** —— 每次调用记录谁、做了什么、在哪台设备、耗时多久。

桌面和浏览器操作仍由上游开源工具（agent-desktop、cua-driver、WebBridge、ego）
承担，以适配器方式接入。

## 适合与不适合

**适合：**

- 典型路径：Agent 跑在 Mac 上，去远控 Windows 或另一台 Mac。只在本机用的那台电脑
  不必装 `aru`。
- 你的 Agent（CLI 或 MCP 客户端）需要真实的 Windows/macOS/Linux 桌面和已登录浏览器
  profile，而且多个 Agent 共用少量机器。
- 手机目标：iOS 模拟器、安卓模拟器或 USB 连接的安卓真机，挂在 Mac 节点上，
  经 agent-device 适配器操控。
- 全部流量都在 Tailscale 这类私有overlay网络内。网关只讲明文 HTTP、不内置 TLS，
  定位是放在有 ACL 约束的可信网络里，不面向公网。

**不适合（第一版）：**

- 只有一台本机：Agent 和桌面已经共用回环地址，不必装 `aru`。
- 面向公网暴露。
- 无头机器：节点必须跑在已登录、未锁屏的桌面会话里。设备要保持自动登录、不自动锁屏；
  Windows/macOS 锁屏会把设备报为不可用，而 Linux 节点不探测锁屏和非交互会话。
- OIDC/SSO、Web 控制台、实时画面与人工接管、网关高可用、虚拟机快照回滚、
  现场交接、细粒度策略引擎都明确不在第一版范围。

## 架构

一个 Go 二进制，三种运行模式：`gateway`、`node` 和客户端命令。节点**主动**连网关；
设备不开任何入站端口，上游工具只听回环地址。

```mermaid
flowchart LR
    AG["AI Agent<br/>(aru CLI 或 stdio MCP)"]
    G["aru 网关<br/>认证 / 租约 / 转发 / 文件 / 审计"]
    N["aru 节点<br/>在已登录的桌面会话里"]
    U["上游工具，只听回环<br/>桌面：agent-desktop、cua-driver<br/>浏览器：WebBridge、ego<br/>exec：子进程（需显式开启）"]
    AG -- "HTTP + Agent 令牌<br/>租约 / 调用 / 文件 / 证据" --> G
    N -- "主动外连 WebSocket + 节点令牌" --> G
    N -- "仅 127.0.0.1" --> U
```

网关把租约和审计存进本地磁盘上的 SQLite 和文件存储。每次调用都带唯一 ID，
按至多一次执行——绝不自动重发；断线表现为 `RESULT_UNKNOWN`，由 Agent 自己决定下一步。

## 安全模型

- 节点主动外连网关；设备不暴露端口。设备上没有任何东西能从网络直达，除非经过网关。
- 上游工具继续只听 `127.0.0.1`；`aru node doctor` 会核验这一点，不满足时把设备
  报为不可用。
- 令牌只存哈希，创建时显示一次，可吊销。
- 审计默认只存工具参数的 HMAC；每个适配器单独声明哪些字段可以明文记录。
- `raw` 只由令牌能力授权。`exec`（在设备上执行命令）默认关闭，只有节点和
  Agent 令牌**两端**都开启才生效。
- 调用至多一次：重复的调用 ID 不会再次执行，任何地方都没有自动重发。

信任边界是「哪个令牌能碰哪台设备」；它防误操作，不防持有合法令牌的恶意 Agent。
完整信任模型与已接受风险见设计文档。

## 状态与适配器

Alpha / 预发布。桌面、浏览器（WebBridge 与 ego）和 cua-driver 链路已在真实的
macOS 与 Windows 机器上实测；每个预发布版本的细节见
[Releases 页](https://github.com/zlxlabs/agent-remote-use/releases)。单文件二进制
覆盖 linux/darwin/windows 的 amd64/arm64 六个平台。

| 资源 | 适配器 | 上游 | 部署 | 说明 |
|---|---|---|---|---|
| `desktop:agent-desktop` | 内置 | [agent-desktop](https://github.com/vercel-labs/agent-desktop) | [Mac](docs/deploy.zh-CN.md#mac-节点) / [Windows](docs/deploy.zh-CN.md#windows-节点) | 默认桌面后端。与 `desktop:cua` 不能同时被租用。 |
| `desktop:cua` | 内置 | [cua-driver](https://github.com/trycua/cua) | [cua-driver](docs/deploy.zh-CN.md#cua-driver-桌面后端可选) | 可选的第二套桌面后端，与 agent-desktop 互斥。 |
| `browser:webbridge:<profile>` | 内置 | [WebBridge](https://www.kimi.com/en/features/webbridge)（闭源） | [WebBridge](docs/deploy.zh-CN.md#webbridge-配置) | 用已登录的 Chrome 加扩展。 |
| `browser:ego:<profile>` | 内置 | [ego](https://github.com/citrolabs/ego-lite)（ego 本体闭源，仓库里是 skill 和文档） | [ego](docs/deploy.zh-CN.md#ego-浏览器配置) | 每个 profile 有独立数据目录；节点需开 `--allow-exec`，令牌需带 `exec` 能力。 |
| `ios-sim` / `android-emu` / `android-phone` | 内置 | [agent-device](https://github.com/callstack/agent-device) | [agentdevice](docs/deploy.zh-CN.md#agentdeviceios-模拟器--安卓模拟器--安卓真手机可选) | 挂在 Mac 节点上；安卓真机经 USB 连接。 |
| `exec` | 内置 | — | — | 进程执行，双端显式开启 |
| `echo` | 内置 | — | — | 测试替身，自动化测试与下方快速试用都用它 |

## 快速试用：不需要真实设备

用内置回显适配器，在一台机器上跑通完整闭环——申请、调用、归还。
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
./aru version   # → aru dev protocol 4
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
./aru lease acquire --device dev1 --resource echo
# {"lease_id":"l_…","resources":["echo"],"ttl_seconds":900,…}
./aru call --lease <租约ID> --resource echo --tool echo \
  --params '{"message":"hello from aru"}'
# {"call_id":"c_…","result":{"params":{"message":"hello from aru"},"tool":"echo"},
#  "status":"SUCCEEDED"}
./aru lease release --lease <租约ID>
# {…"reclaim_pending":true,"reclaim_reason":"release"…}
./aru status
# dev1 显示 status "online"
```

Ctrl-C 停掉网关和节点；`rm -rf "$HOME/aru-demo"` 清理现场。令牌只显示一次，
往下走之前先保存。

## 真实部署

典型两机路径：在跑 Agent 的那台 Mac 上前台跑网关（`aru gateway init` / `gateway run`），
节点装在 Windows（`install-node.ps1`）或另一台 Mac。网关听 overlay 地址——不要把
`127.0.0.1` 交给远程节点。Agent 令牌留在 Mac。合盖挂起不会走启动时停机顺延，
跨过到期的租约会丢。在同一台 Mac 上借本机桌面允许，但不作为推荐默认：重启、合盖
或 Agent 操作都会让网关和节点一起停。

24 小时常开仍用 Linux 网关 + systemd。网关、节点、客户端使用同一 Release，成组升级；
版本错配不受支持。Windows 节点：
`.\install-node.ps1 -Gateway http://<mac-overlay-ip>:8080 -Device win1 -TokenFile <token-file> -AgentDesktopExe <agent-desktop.exe> -AruExe aru_<version>_windows_<arch>.exe`
（仅当需要 Agent 执行命令时才加 `-AllowExec`）。不能跑命令行的客户端可走 stdio MCP
（`aru mcp`），配置形状和 `initialize` / `tools/list` 验证见
[docs/deploy.zh-CN.md](docs/deploy.zh-CN.md#mcp-stdio)。短路径见
**[docs/deploy.zh-CN.md](docs/deploy.zh-CN.md#短路径mac-控-windows-或另一台-mac)**；
24 小时 Linux 见
**[docs/deploy.zh-CN.md](docs/deploy.zh-CN.md#网关常开-linux-单文件--systemd)**。

## 第三方上游组件

版本以 [docs/deploy.zh-CN.md](docs/deploy.zh-CN.md) 当前固定或记载的为准；固定版本是为了能核对
校验和、能回滚。

| 组件 | 用途 | 何时需要 | 固定版本 | 许可证 |
|---|---|---|---|---|
| [agent-desktop](https://github.com/vercel-labs/agent-desktop) | `desktop:agent-desktop` 资源 | 桌面操控 | 1.0.2 | see upstream |
| [cua-driver](https://github.com/trycua/cua) | 可选的第二套桌面后端 | `desktop:cua` | `cua-driver-rs-v0.41.2` | MIT |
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

基于 [Apache-2.0](LICENSE) 授权。安全问题请按 [SECURITY.md](SECURITY.md) 负责任地
报告，不要开公开 issue。
