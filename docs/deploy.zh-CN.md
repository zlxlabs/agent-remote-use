# 从零部署 aru

[English](deploy.md) · 简体中文

> **接入新设备请先用 README 的五步新流程**（`aru up --install` → `aru pair` →
> 钉版本安装 + `aru join` → 控制端批准 → 验证与使用）：见[真实部署](../README.zh-CN.md#真实部署)。
> 本文是手工部署指南（旧方案），仍然可用：覆盖 24 小时 Linux 网关、手工注册设备与令牌、
> 可选上游组件、升级、卸载与排障。
>
> **迁移在役的手工部署设备：**
>
> 1. 管理员确认设备没有活跃租约、没有处于隔离（quarantined）中的资源。
> 2. 管理员执行 `aru pair --replace <设备>`。
> 3. 在设备上执行 `aru join --device-name <原设备名> --data-dir <旧数据目录> [--allow-exec]`。
>    旧数据目录：Windows 为 `%USERPROFILE%\aru\data`；macOS 为旧脚本中 `ARU_DATA_DIR` 的值。
>    旧部署带了 `--allow-exec` 的，执行 `aru join` 时也要带 `--allow-exec`。
> 4. 管理员批准替换请求。替换模式下的批准不会改变设备已有授权。
>
> 适配器配置（如 `ego-profiles.json`）留在数据目录里原地生效。旧节点令牌文件不删除，
> 但其中的令牌已经被网关吊销。

aru 由网关、每台设备一个节点、Agent 侧客户端组成：网关负责认证、租约、转发、文件和审计；节点从已登录的桌面会话主动连网关，并调用本机的桌面工具或 WebBridge。典型路径是 Mac 上的 Agent 去远控 Windows 或另一台 Mac。24 小时常开仍用 Linux systemd。

## 前置条件

- 节点和 Agent 都能到达的网络。推荐私有 overlay（如 Tailscale）：先配 ACL，只放行预期客户端访问网关端口。`aru up --install` 在私网地址提供带 pin 的 HTTPS。下文旧手工方案中，不带 `--tls` 的 `gateway run` 是明文 HTTP：只放在私有 overlay 内，或在前面放 TLS 反向代理；绝不直接监听公网。24 小时常开用一台持续在线的 Linux 主机（见「网关」）。交互式使用跑 Agent 的 Mac 执行 `aru up --install`（见「Mac 网关」）。
- 待用设备已安装上游 `agent-desktop`（以及需要时的 WebBridge），并能保持登录桌面会话；节点不能作为系统服务或容器运行。Windows、macOS、Linux 都是受支持的节点平台；Linux 节点不探测锁屏和非交互会话，需保持图形会话登录且不锁屏。
- 网关、节点、客户端使用同一 GitHub Release，成组升级；版本错配不受支持。到 [Releases](https://github.com/zlxlabs/agent-remote-use/releases) 取最新 pre-release，把下文 `<version>` 换成该版本号。
- 从该 Release 下载单文件与附件。资产名为 `aru_<version>_<linux|darwin|windows>_<amd64|arm64>`（Windows 带 `.exe`），共六种，另有 `SHA256SUMS`。`aru version` 输出单行 `aru <version> protocol <ProtocolVersion>`，未注入时为 `aru dev protocol <ProtocolVersion>`。

Release 附件与 `.github/workflows/release.yml` 的 `gh release create` 逐字一致：

```
dist/*
packaging/windows/install-node.ps1
packaging/upstream.lock.json
packaging/macos/aru-node.zsh
packaging/macos/com.zlxlabs.aru-node.plist
packaging/macos/com.zlxlabs.aru-gateway.plist
packaging/macos/aru-signing.zsh
packaging/linux/aru-gateway.service
```

下载后在下载目录里用这些路径的 basename（`dist/*` 展开为 `SHA256SUMS` 和六个 `aru_<version>_<os>_<arch>` 单文件）。下文命令一律写下载目录里的文件名，不写仓库源码路径。

## 上游获取

| 组件 | 项目地址 | 已验证版本 | 获取方式 | 许可证 |
|---|---|---|---|---|
| agent-desktop | https://github.com/vercel-labs/agent-desktop | 1.0.2 | GitHub Releases 下载对应平台原生二进制 | 见上游仓库 |
| cua-driver | https://github.com/trycua/cua | `cua-driver-rs-v0.41.2` | 见下文「cua-driver」小节（GitHub Releases 固定 tag，核 checksums.txt） | MIT |
| WebBridge | https://www.kimi.com/en/features/webbridge | 守护进程 2.0.32 + 扩展 2.0.22 | 闭源；从官方页面获取守护进程和浏览器扩展 | 闭源 |
| ego | https://github.com/citrolabs/ego-lite | 0.6.3（build 14 与 17 均在生产运行） | 本体闭源；按该仓库官方说明获取 ego 与 `ego-browser`（仓库本身是 skill 和文档） | 本体闭源 |

## 网关：常开 Linux 单文件 + systemd

以下是 24 小时常开的推荐网关部署。Mac 前台短路径见 [短路径：Mac 控 Windows 或另一台 Mac](#短路径mac-控-windows-或另一台-mac)。数据目录用本地磁盘（SQLite WAL 不支持网络文件系统）。systemd 模板是 Release 附件 `aru-gateway.service`。先用 SHA256SUMS 校验所选单文件，再安装：

```bash
set -o pipefail
VERSION=<version>; ARCH=amd64; ASSET="aru_${VERSION}_linux_${ARCH}"
grep -F "  ${ASSET}" SHA256SUMS | sha256sum --check -
sudo useradd --system --home-dir /var/lib/aru --create-home --shell /usr/sbin/nologin aru
sudo install -o root -g root -m 0755 "$ASSET" /usr/local/bin/aru
sudo install -d -o aru -g aru -m 0700 /var/lib/aru
sudo install -d -o root -g root -m 0755 /etc/aru
sudoedit /etc/aru/gateway.env
```

`/etc/aru/gateway.env` 只写实际值，不留默认值：`ARU_DATA_DIR=/var/lib/aru`；`ARU_LISTEN` 在 overlay 上写成 `<gateway-ip>:8080`，走 TLS 反代时写成 `127.0.0.1:8080`。禁止让网关直接监听公网地址。可选地在此文件设置 `ARU_ALERT_WEBHOOK_URL` 为企业微信群机器人的完整 HTTPS URL；它属于凭据，不要提交到仓库。配置后，资源隔离满 15 分钟开始告警，之后每小时重发；用 `aru admin alert test` 检查告警通道。然后安装模板并初始化网关；初始化会在数据目录写入权限为 `0600` 的 `admin.token`，只显示一次的明文令牌须安全保管：

```sh
sudo install -o root -g root -m 0644 aru-gateway.service /etc/systemd/system/aru-gateway.service
sudo -u aru /usr/local/bin/aru gateway init --data-dir /var/lib/aru > /dev/null
sudo systemd-analyze verify /etc/systemd/system/aru-gateway.service
sudo systemctl daemon-reload
sudo systemctl enable --now aru-gateway.service
sudo systemctl is-active aru-gateway.service
```

网关在与 `/v1/...` 相同的监听上提供免认证的 `GET /healthz`，返回 `200` 与固定文本
`ok`，不查数据库也不查节点状态，可用于 liveness 检查。

初始化后，网关主机上的 `/var/lib/aru/admin.token` 由 `aru` 用户持有且权限为 `0600`。在管理终端用 SSH 加密传输到仅当前用户可读的文件，不回显令牌；远端管理账号需能非交互执行 `sudo -u aru cat`：

```bash
install -d -m 0700 "$HOME/.config/aru"
umask 077
ssh '<gateway-host>' 'sudo -n -u aru cat /var/lib/aru/admin.token' > "$HOME/.config/aru/admin.token"
export ARU_GATEWAY='http://<gateway-ip>:8080'
export ARU_TOKEN="$(< "$HOME/.config/aru/admin.token")"
```

在同一管理终端使用 `ARU_TOKEN` 环境变量而非命令行参数；注册响应也重定向到上述权限保护目录，安全交接其中的节点/Agent 令牌，不写入日志或源码。网关支持用 `--tls` 提供原生 HTTPS，`aru up --install` 会启用它；本节旧手工命令运行的是明文 HTTP。请只在 ACL 严格的私有 overlay 内使用，或在前面放 TLS 反向代理并让网关只听回环。节点 WebSocket 路径是 `/v1/node/ws`，反代必须转发 Upgrade 头。最小 nginx 示例（证书由运维配置）：

```nginx
server {
    listen 443 ssl;
    server_name aru.example.com;
    location / {
        proxy_pass http://127.0.0.1:8080;
        proxy_http_version 1.1;
        proxy_set_header Host $host;
        proxy_set_header Upgrade $http_upgrade;
        proxy_set_header Connection "upgrade";
    }
}
```

Caddy 对 WebSocket 默认升级，等价写法：`aru.example.com { reverse_proxy 127.0.0.1:8080 }`。

Docker 仅支持 Linux 宿主且只绑定 overlay 或回环地址；示例见 [`deploy/docker-compose.example.yml`](../deploy/docker-compose.example.yml)。

## 短路径：Mac 控 Windows 或另一台 Mac

新 Mac 控制端首选 `aru up --install`；仅前台调试时用 `aru up --run`。用户级服务在关掉终端后仍运行，但重启后要求自动登录才会恢复。合盖挂起会暂停 Mac，休眠期间过期的租约会丢。以下命令保留旧手工方案；远程节点不能把 `127.0.0.1` 当网关地址。Agent 令牌留在 Mac。在同一台 Mac 上借本机桌面允许，但不作为推荐默认：重启、合盖或 Agent 操作都会让网关和节点一起停。

在 Mac 上，于 Release 下载目录执行：

```bash
VERSION=<version>; ARCH=arm64 # Intel 改为 amd64
ASSET="aru_${VERSION}_darwin_${ARCH}"
grep -F "  ${ASSET}" SHA256SUMS | shasum -a 256 --check -
chmod +x "$ASSET"
DATA="$HOME/Library/Application Support/aru/gateway"
mkdir -p "$DATA"
./"$ASSET" gateway init --data-dir "$DATA"
# 打印一次管理员令牌，并写入 "$DATA/admin.token"（权限 0600）
./"$ASSET" gateway run --listen '<mac-overlay-ip>:8080' --data-dir "$DATA"
```

在 Mac 的另一个终端、同一下载目录里注册远程设备，Agent 令牌留在本机：

```bash
VERSION=<version>; ARCH=arm64 # Intel 改为 amd64
ASSET="aru_${VERSION}_darwin_${ARCH}"
export ARU_GATEWAY='http://<mac-overlay-ip>:8080'
export ARU_TOKEN="$(< "$HOME/Library/Application Support/aru/gateway/admin.token")"
umask 077
mkdir -p "$HOME/.config/aru"
./"$ASSET" admin device add --name win1 --platform windows > "$HOME/.config/aru/win1-node.json"
./"$ASSET" admin token create --kind agent --user agent-a \
  --resources win1:desktop:agent-desktop > "$HOME/.config/aru/win1-agent.json"
```

只把节点令牌交给 Windows（不要交 Agent 令牌）。然后在 Windows 上用 Release 附件 `install-node.ps1`：

```powershell
.\install-node.ps1 -Gateway 'http://<mac-overlay-ip>:8080' -Device win1 -TokenFile 'C:\secure\node-token.txt' -AgentDesktopExe 'C:\tools\agent-desktop-win32-x64.exe' -AruExe aru_<version>_windows_<arch>.exe
```

另一台 Mac 做节点时，注册 `--platform darwin`，按 [Mac 节点](#mac-节点) 操作，网关 URL 写成 `http://<mac-overlay-ip>:8080`。24 小时常开仍走 [Linux systemd](#网关常开-linux-单文件--systemd)。

## Mac 网关用户级常驻

**首选：用 `aru up --install` 安装并启动用户服务。** 它会创建并加载 macOS 用户级
LaunchAgent，关掉终端后网关仍运行。用户级服务要求重启后自动登录；合盖会暂停 Mac，休眠期间
过期的租约会丢。24 小时常开仍走 [Linux systemd](#网关常开-linux-单文件--systemd)。

```bash
aru up --install
```

**手工 plist 备选：** 仅在需要手动管理服务定义时使用；这是独立方案，不要与 `aru up --install` 混用。
Release 附件 `com.zlxlabs.aru-gateway.plist` 直接启动 `aru gateway run --tls`（不经 zsh；网关无 TCC），
且不含令牌。二进制和数据目录放在 `$HOME/Library/Application Support/aru/` 下，不要放 Desktop 或 Documents。

在 Mac 上，于 Release 下载目录执行：

```bash
VERSION=<version>; ARCH=arm64 # Intel 改为 amd64
ASSET="aru_${VERSION}_darwin_${ARCH}"
grep -F "  ${ASSET}" SHA256SUMS | shasum -a 256 --check -
DATA="$HOME/Library/Application Support/aru/gateway"
BIN="$HOME/Library/Application Support/aru/bin"
mkdir -p "$DATA" "$BIN" "$HOME/Library/LaunchAgents"
install -m 0755 "$ASSET" "$BIN/aru"
"$BIN/aru" gateway init --data-dir "$DATA"
# 打印一次管理员令牌，并写入 "$DATA/admin.token"（权限 0600）
install -m 0600 com.zlxlabs.aru-gateway.plist "$HOME/Library/LaunchAgents/com.zlxlabs.aru-gateway.plist"
```

在 plist 中把 `__ARU_BIN__` 换成 `$BIN/aru`，把 `__ARU_LISTEN__` 换成 overlay 监听地址（`<mac-overlay-ip>:8080`，走 TLS 反代时写成 `127.0.0.1:8080`），把 `__ARU_DATA_DIR__` 换成 `$DATA`。模板已包含 `--tls`。限制 plist 仅当前用户可读，并在当前登录用户的桌面会话加载 LaunchAgent：

```sh
launchctl bootstrap "gui/$(id -u)" "$HOME/Library/LaunchAgents/com.zlxlabs.aru-gateway.plist"
```

停止：`launchctl bootout "gui/$(id -u)" "$HOME/Library/LaunchAgents/com.zlxlabs.aru-gateway.plist"`。

## 建设备和令牌

先在管理终端设置 `ARU_GATEWAY`、`ARU_TOKEN`（`admin.token` 中的管理员令牌），然后按 `aru admin device add --help`、`aru admin token create --help` 所列参数操作。注册设备会返回该设备唯一的节点令牌；安全保存后交给对应节点。为 Agent 建单独令牌并精确限制资源，例如：

`umask 077 && aru admin device add --name mac1 --platform darwin > "$HOME/.config/aru/mac1-node.json" && aru admin token create --kind agent --user agent-a --resources mac1:desktop:agent-desktop,mac1:browser:webbridge:work > "$HOME/.config/aru/mac1-agent.json"`

创建命令返回的明文令牌只显示一次。`ui` 默认开启且不可声明；可声明能力只有 `exec`、`raw`。`raw` 只由令牌能力授权（`--capabilities raw`），节点侧没有对应开关。`exec` 才需要节点和令牌两端同时开启（节点 `--allow-exec` / `ARU_ALLOW_EXEC=1` / Windows `-AllowExec`，且令牌 `--capabilities exec`）。遵循 `aru admin token create --help` 的参数定义；不要把管理员令牌交给 Agent。

## 节点令牌轮换

已注册设备不要再次 `aru admin device add` 同名设备。令牌泄露或人员交接时，在管理终端执行：

```sh
umask 077
aru admin device retoken --name mac1 > "$HOME/.config/aru/mac1-node.json"
```

设备名和该设备上已有的 Agent 资源授权不变。旧节点令牌立即失效，已建立的节点 WebSocket 会被网关关掉；新令牌只在这条命令的输出里出现一次。把新令牌写进节点配置（Mac LaunchAgent plist 的 `__ARU_TOKEN__`，或 Windows 安装脚本的 `-TokenFile`）后重启节点。`aru admin token revoke --id <节点令牌id>` 同样会立即断开该令牌的在线连接；吊销后必须再 `retoken` 才能重新建连。

## Mac 节点

下载匹配架构的 `aru_<version>_darwin_<arch>`、`aru-signing.zsh` 和上游 `agent-desktop`。

**必须先签名后授权。** 已有的 ad-hoc 签名会让隐私授权开关失效。先运行 setup，再安装两个二进制；它们会放在 `$HOME/.aru-signing/bin/aru-node` 和同目录的 `agent-desktop`：

```sh
VERSION=<version>; ARCH=arm64 # Intel Mac 改为 amd64
zsh aru-signing.zsh setup
zsh aru-signing.zsh install "aru_${VERSION}_darwin_${ARCH}" /path/to/agent-desktop
```

在网关侧运行 `aru pair` 为新设备生成邀请并复制邀请串。在 Mac **图形桌面会话**的终端里运行签名目录中的程序，按提示粘贴邀请：

```sh
"$HOME/.aru-signing/bin/aru-node" join --allow-exec
```

按需增加 `--data-dir <路径>`、`--device-name <名称>`。`join` 从 stdin 读取邀请，从 `aru-node` 同目录定位 `agent-desktop`，写入含 `desktop_bin` 的 `node.json`，安装 `com.zlxlabs.aru-node` LaunchAgent，并直接启动 `aru-node node run --config <数据目录>/node.json`。join 输出会显示授权进度：节点握手后检查桌面权限、每项权限只请求一次、在 `permissions.json` 记录状态、提示拒绝状态，并在权限就绪后复查。使用 `--allow-exec` 时，Agent 令牌也必须授予 `exec`。

必须用签名目录里的 aru-node 执行 join，因为服务指向的就是这个授权对象；路径和签名身份保持不变，升级重签后无需重新授权。

### 旧方式：手工 LaunchAgent（无授权引导）

此旧方式**不会启用 join 授权引导**，不推荐新装；已有节点请按[迁移步骤](#从手工-mac-节点迁移到-join)迁到 join。除 aru 外，还需下载 `aru-node.zsh`、`aru-signing.zsh`、`com.zlxlabs.aru-node.plist` 和 `agent-desktop`。

```sh
VERSION=<version>; ARCH=arm64 # Intel Mac 改为 amd64
DATA="$HOME/Library/Application Support/aru/data"
mkdir -p "$DATA/bin" "$HOME/Library/LaunchAgents"
zsh aru-signing.zsh setup
zsh aru-signing.zsh install "aru_${VERSION}_darwin_${ARCH}" /path/to/agent-desktop
ln -sf "$HOME/.aru-signing/bin/agent-desktop" "$DATA/bin/agent-desktop"
install -m 0755 aru-node.zsh "$HOME/Library/Application Support/aru/aru-node.zsh"
install -m 0600 com.zlxlabs.aru-node.plist "$HOME/Library/LaunchAgents/com.zlxlabs.aru-node.plist"
```

在 plist 中把 `__ARU_BIN__` 换成 `$HOME/.aru-signing/bin/aru-node`，把
`__ARU_ZSH_SCRIPT__`、`__ARU_GATEWAY__`、`__ARU_TOKEN__`、`__ARU_DEVICE__`、
`__ARU_DATA_DIR__` 换成实际值。限制 plist 仅当前用户可读，并在已登录的桌面会话
bootstrap。LaunchAgent 必须启动 `aru-node.zsh`，由它 exec `aru node`；改变二进制路径或
从隐私列表删除旧项后都要重新授权。此路径需要 wrapper 和下方的手工授权请求；不要从终端
调用 `aru node request-permissions`，否则终端会成为 TCC responsible 进程。

```sh
launchctl bootstrap "gui/$(id -u)" "$HOME/Library/LaunchAgents/com.zlxlabs.aru-node.plist"
zsh aru-signing.zsh request   # 第一次弹辅助功能
# 在系统设置中给 aru-node 授权辅助功能和屏幕录制后，再请求一次
zsh aru-signing.zsh request
```

TCC 授权对象是 `aru-node`，`agent-desktop` 作为子进程继承授权。在同一桌面登录会话
运行 `aru doctor` 可辅助诊断（`aru node doctor` 也可用）；SSH 下检查权限不算。需要
`exec` 时，在 plist 的 `EnvironmentVariables` 设置 `ARU_ALLOW_EXEC`=`1`；默认关闭。

### 从手工 Mac 节点迁移到 join

先在网关运行 `aru pair --replace <device>` 生成替换邀请。设备上不得有活跃租约、正在
运行的调用或隔离资源；已有授权保持不变。保持 `aru pair` 等待并批准请求。在 Mac 图形
会话的终端里，用签名二进制和原数据目录运行 join，以保留 `cua.json`、`ego`、
`webbridge`、`agentdevice` 等配置。join 会把当前终端 PATH 记入 `node.json`，节点启动时
用它启动适配器及子进程，因此应在已验证工具可用的图形终端里 join：

```sh
DATA="$HOME/Library/Application Support/aru/data" # 改成该节点现有数据目录
"$HOME/.aru-signing/bin/aru-node" join --allow-exec --data-dir "$DATA" --device-name "<existing-device>"
```

按提示粘贴邀请。join 会替换同名 `com.zlxlabs.aru-node` LaunchAgent；签名二进制路径
不变，因此原授权继续有效。

`join` 会在兑换邀请前检查 macOS 服务安装所需的 Aqua 图形会话；若数据目录存在
`agentdevice.json`，还会用节点将记录的 PATH 执行配置中 agentdevice 的 `<bin> --version`
版本检查。任一预检失败，旧令牌仍有效，邀请也不会被消耗。**仅能通过 SSH 操作时：**
不要直接在 SSH shell 运行 join；图形会话预检会在兑换前拒绝它。改为准备 0600 邀请文件，
再让一次性 LaunchAgent 在 GUI 域执行 join。该 launchd 上下文的 PATH 很精简，须显式传
`--env-path`，例如 `/opt/homebrew/bin:/usr/bin:/bin:/usr/sbin:/sbin`。若预检失败，修正
会话或 agentdevice 的 PATH/版本后，继续使用同一邀请即可。

```sh
umask 077
cat > "$HOME/.aru-join-invite" # 粘贴邀请后按 Ctrl-D
chmod 0600 "$HOME/.aru-join-invite"
```

将以下最小 plist 保存为 `$HOME/Library/LaunchAgents/com.zlxlabs.aru-join-once.plist`。
`StandardOutPath` 和 `StandardErrorPath` 中的 `$HOME` 要替换为绝对路径（launchd 不会展开）；
zsh 命令字符串中的 `$HOME` 保留供运行时展开。把 `<existing-device>` 和数据目录换成原值。

```xml
<?xml version="1.0" encoding="UTF-8"?>
<plist version="1.0"><dict>
  <key>Label</key><string>com.zlxlabs.aru-join-once</string>
  <key>ProgramArguments</key><array>
    <string>/bin/zsh</string><string>-c</string>
    <string>exec "$HOME/.aru-signing/bin/aru-node" join --allow-exec --env-path "/opt/homebrew/bin:/usr/bin:/bin:/usr/sbin:/sbin" --data-dir "$HOME/Library/Application Support/aru/data" --device-name "&lt;existing-device&gt;" &lt; "$HOME/.aru-join-invite"</string>
  </array>
  <key>RunAtLoad</key><true/>
  <key>StandardOutPath</key><string>$HOME/.aru-join-once.out.log</string>
  <key>StandardErrorPath</key><string>$HOME/.aru-join-once.err.log</string>
</dict></plist>
```

在 GUI 域 bootstrap；从输出日志确认 join 完成后 bootout 并删除一次性文件：

```sh
launchctl bootstrap "gui/$(id -u)" "$HOME/Library/LaunchAgents/com.zlxlabs.aru-join-once.plist"
# join 完成后：
launchctl bootout "gui/$(id -u)" "$HOME/Library/LaunchAgents/com.zlxlabs.aru-join-once.plist"
rm -f "$HOME/Library/LaunchAgents/com.zlxlabs.aru-join-once.plist" "$HOME/.aru-join-invite"
```

之前手工在 plist 的 `EnvironmentVariables` 加过 `PATH` 的节点，重新 join 时带
`--env-path "/opt/homebrew/bin:/usr/bin:/bin:/usr/sbin:/sbin"`（或实际验证过的值），即可把它记入
`node.json`，无需修改服务模板。之后重新 join 若不带该参数，会沿用已有 `node.json` 中记录的 PATH。

### 免人工提权

安装 `.pkg` 时，节点账户应属于 macOS `admin` 组；一次性配置 sudoers 免密。节点仍以已登录的普通用户运行，不要以 root 运行。执行 `sudo visudo -f /etc/sudoers.d/aru`，写入以下行（可按需收窄命令）：

```text
<user> ALL=(ALL) NOPASSWD: ALL
```

Agent 可用 `sudo -n installer -pkg <pkg> -target /` 非交互安装。若 `sudo -n` 失败，立即停止；不要尝试输入密码。这是以便利换安全，只用于自有设备。

## Windows 节点

节点必须在当前已登录用户的交互桌面会话运行：用任务计划程序（安装脚本会创建“用户登录时”任务），不要安装为系统服务或运行在容器/Session 0。当前只验证过 x64 节点；Release 虽包含 `aru_<version>_windows_arm64.exe`，ARM64 节点未验证。安装脚本把 `-AgentDesktopExe` 固定复制为 `agent-desktop-win32-x64.exe`；x64 流程使用该架构的上游可执行文件，上游是否提供/支持 ARM64 版 `agent-desktop` 未确认。将设备注册输出中的节点令牌写入仅当前用户可读的文件，并准备上游 x64 可执行文件：

```powershell
.\install-node.ps1 -Gateway 'http://<gateway-ip>:8080' -Device win1 -TokenFile 'C:\secure\node-token.txt' -AgentDesktopExe 'C:\tools\agent-desktop-win32-x64.exe' -AruExe aru_<version>_windows_<arch>.exe
```

需要 `exec` 时才加 `-AllowExec`，并同时给 Agent 令牌声明 `exec`。安装脚本首次启动会读取并删除明文令牌文件，随后用当前用户 DPAPI 保护令牌；安装和节点运行应使用同一 Windows 用户。未签名二进制可能被 SmartScreen 拦截；按组织策略核实来源与校验和后再放行。生成的 `run-node.ps1` 以守护循环运行 `aru node run`：节点退出后固定等 5 秒自动重启（与 Mac LaunchAgent 的 KeepAlive 对齐），不设次数上限，每次重启在 `node.log` 追加一行 `aru-node-supervisor:` 开头、含退出码的记录。计划任务的失败重启（`RestartCount`）不覆盖动作进程自行退出，自愈只靠这个循环。节点运行时桌面上没有可见窗口（计划任务以 `-WindowStyle Hidden` 启动）；停止节点用 `Stop-ScheduledTask -TaskName aru-node`，关掉窗口不会让守护自愈。停止计划任务即结束守护循环、不再拉起；停止后确认并结束可能残留的 `aru.exe` 进程再做升级或卸载。

### 免人工提权

无人值守安装 `.msi` 时，节点账户应属于本机 Administrators 组，但节点进程仍以中完整性运行，不要提权启动节点。管理员 PowerShell 中一次性执行：

```powershell
Set-ItemProperty -Path HKLM:\SOFTWARE\Microsoft\Windows\CurrentVersion\Policies\System -Name ConsentPromptBehaviorAdmin -Value 0 -Type DWord
```

之后 Agent 可在 `exec` 调用中用 `Start-Process -Verb RunAs -Wait` 启动安装程序，例如：

```powershell
Start-Process msiexec.exe -ArgumentList '/i "<msi>" /qn /norestart' -Verb RunAs -Wait
```

设置此策略后，`RunAs` 会静默以高完整性启动进程。关闭管理员同意提示是以便利换安全，只用于自有设备；节点本身仍不得以管理员/提权方式运行。

## cua-driver 桌面后端（可选）

设备的 `desktop:agent-desktop` 资源由上游 agent-desktop 提供；在节点数据目录写 `cua.json` 会**额外**挂上 `desktop:cua`（cua-driver），两套工具并存、租约互斥。没有 cua 失败退回 agent-desktop 的路径：删掉 `cua.json` 即去掉 `desktop:cua`，`desktop:agent-desktop` 不受影响。启用前网关必须先升级到含 cua 声明的版本（否则节点注册被拒 `VERSION_MISMATCH: unknown adapter "cua"`）；令牌需加 `<设备>:desktop:cua`。上游版本固定为 `cua-driver-rs-v0.41.2`（GitHub tag）；不要用上游 README 的 latest 安装脚本，固定版本便于核对校验和与回滚。已实测平台为 macOS 与 Windows（Mac 授权由 `CuaDriver.app` 持有）；守护进程只监听本机端点，节点每次动作执行 `cua-driver call` 短进程连接预启动的守护进程，不开放设备端口。

### Mac

先按上文「Mac 节点」装好 aru 节点（cua 后端不改变 aru-node 的授权要求），再装守护进程。`CuaDriver.app` 持有辅助功能与屏幕录制授权，节点不需要单独申请这两项：

```sh
CUA_VERSION=0.41.2
cd "$(mktemp -d)"
gh release download "cua-driver-rs-v${CUA_VERSION}" --repo trycua/cua \
  --pattern "cua-driver-rs-${CUA_VERSION}-darwin-arm64.tar.gz" --pattern 'checksums.txt'
grep -F "cua-driver-rs-${CUA_VERSION}-darwin-arm64.tar.gz" checksums.txt | shasum -a 256 --check -
tar -tZf "cua-driver-rs-${CUA_VERSION}-darwin-arm64.tar.gz"   # 先看包内布局，确认 CuaDriver.app 及其中 cua-driver 可执行文件的路径
tar -xzf "cua-driver-rs-${CUA_VERSION}-darwin-arm64.tar.gz"
ditto "CuaDriver.app" "/Applications/CuaDriver.app"
codesign --verify "/Applications/CuaDriver.app"
/System/Library/Frameworks/CoreServices.framework/Frameworks/LaunchServices.framework/Support/lsregister -f "/Applications/CuaDriver.app"
mkdir -p ~/.local/bin
ln -sf "/Applications/CuaDriver.app/Contents/MacOS/cua-driver" ~/.local/bin/cua-driver   # 软链目标以 tar -tZf 看到的包内布局为准
~/.local/bin/cua-driver telemetry disable
~/.local/bin/cua-driver permissions grant   # 随后在系统设置里为 CuaDriver 打开辅助功能与屏幕录制
~/.local/bin/cua-driver permissions status  # 两项都显示已授权再接入节点
```

升级时下载同一 tag 的新补丁版本要同步更新 `cua.json` 里的 `version`；`cua-driver --version` 输出与 `cua.json` 的 `version` 不一致时只让 `desktop:cua` 按 `tool_unavailable` 拒绝调用，`desktop:agent-desktop` 不受影响。

### Windows

先按上文「Windows 节点」装好 aru 节点，再在**同一交互桌面会话**装守护进程（不进 Session 0）。在管理员 PowerShell 里：

```powershell
$CUA_VERSION = "0.41.2"
cd "$env:TEMP"
gh release download "cua-driver-rs-v${CUA_VERSION}" --repo trycua/cua `
  --pattern "cua-driver-rs-${CUA_VERSION}-windows-x86_64.zip" --pattern 'checksums.txt'
# zip 的 SHA-256 必须与 checksums.txt 里对应行一致，不一致停下不要解压
(Get-FileHash "cua-driver-rs-${CUA_VERSION}-windows-x86_64.zip" -Algorithm SHA256).Hash
Select-String -Path checksums.txt -Pattern "windows-x86_64"
Expand-Archive "cua-driver-rs-${CUA_VERSION}-windows-x86_64.zip" -DestinationPath "$env:USERPROFILE\cua-driver"
# 确认 cua-driver.exe 实际位置（包内布局以解压结果为准）
Get-ChildItem -Recurse "$env:USERPROFILE\cua-driver"
$cua = "<解压后的 cua-driver.exe 绝对路径>"
& $cua telemetry disable
& $cua autostart enable   # 注册「用户登录时启动」的计划任务 cua-driver-serve（RunLevel Highest）；需管理员账户
& $cua autostart kick     # 不等重新登录，立即启动守护进程
& $cua autostart status   # 显示 running 再接入节点
```

守护进程由计划任务拉起，与 aru 节点同在用户登录的交互会话；节点跑在 Session 0 时窗口列表为空是假成功（见故障排查）。

### 节点接入与回退

节点数据目录写 `cua.json`（`bin` 必须绝对路径；`socket` 可选，为本机 Unix 套接字或命名管道路径，缺省用守护进程默认端点；`version` 必填，用于健康检查）。Windows 上 `bin` 写解压后 `cua-driver.exe` 的绝对路径：

```json
{"bin":"/绝对路径/到/cua-driver","version":"0.41.2"}
```

Windows 示例：`{"bin":"C:\\\\Users\\\\<你>\\\\cua-driver\\\\cua-driver.exe","version":"0.41.2"}`（JSON 里反斜杠要转义）。

重启节点（Mac 重新 `launchctl bootstrap`，Windows 重跑安装脚本创建的任务），`aru device tools --device <设备名> --resource desktop:cua` 返回的 `adapter` 应显示 `cua`，`--resource desktop:agent-desktop` 仍是 agent-desktop。回退：删除 `cua.json` 并重启节点，`desktop:cua` 消失，`desktop:agent-desktop` 仍是 agent-desktop（需按上文对应平台小节装好 agent-desktop）。

## agentdevice（iOS 模拟器 / 安卓模拟器 / 安卓真手机，可选）

设备的 `ios-sim`、`android-emu`、`android-phone` 资源由上游 agent-device 适配器提供：节点驱动本机专用移动设备（一台 iOS 模拟器、一台安卓模拟器、一台 USB 安卓真手机），对它打开 app、读界面、点按、填写、截图，经租约互斥使用。仅支持 macOS 节点；前置条件是 Xcode 与恰好一个可用的 iOS 模拟器 runtime、Node.js ≥ 22.12（agent-device 入口是 `#!/usr/bin/env node` 脚本）。上游版本钉死 `agent-device@0.21.37`；节点在启用时执行 `--version` 并要求输出逐字相等（版本闸），不符时整个节点启动失败（见下文「启用顺序与版本闸」）。节点逐调用 exec 固定绝对路径的 CLI，daemon 只在本机，不开放设备端口。适配器名仍是 `agentdevice`；资源名无冒号（原 `agentdevice` 资源名已删除，不留别名）。

### 安装 agent-device（固定版本、固定路径）

用户级前缀安装，不用全局 `-g`、不用 latest：

```sh
mkdir -p -m 0700 "$HOME/.aru-agentdevice"
npm --prefix "$HOME/.aru-agentdevice" install agent-device@0.21.37
"$HOME/.aru-agentdevice/node_modules/.bin/agent-device" --version   # 交互终端下应逐字输出 0.21.37
```

join 会把图形会话终端的 PATH 写入 `node.json`，节点会在适配器版本探针及子进程启动前应用它。通过 SSH 的一次性 LaunchAgent 执行 join 时，launchd 的 PATH 很精简，默认不含 Homebrew Node；需传已验证的值，例如 `join --env-path "/opt/homebrew/bin:/usr/bin:/bin:/usr/sbin:/sbin"`。启用前应在节点进程树里实测（节点在线时经 `aru exec` 执行，即节点同款进程环境）：

```sh
aru exec --lease <租约> -- "$HOME/.aru-agentdevice/node_modules/.bin/agent-device" --version
# 必须逐字输出 0.21.37
```

以下包装脚本仍可作为有意固定解释器路径时的可选方案；`node.json` 已记录可用 PATH 时并非必需。若选择包装，则将它作为 `bin`（node 与 cli.js 都用绝对路径）：

```sh
cat > "$HOME/.aru-agentdevice/agent-device" <<'EOF'
#!/bin/zsh
exec /绝对路径/到/node "$HOME/.aru-agentdevice/node_modules/agent-device/bin/agent-device.mjs" "$@"
EOF
chmod 0755 "$HOME/.aru-agentdevice/agent-device"   # 下文 agentdevice.json 的 bin 改指此脚本
```

### 专用 iOS 模拟器

为 aru 建一台专用模拟器，不与其他用途共用：

```sh
xcrun simctl list runtimes   # 需要恰好有可用的 iOS runtime（如 iOS 17.0）
UDID=$(xcrun simctl create aru-agentdevice "iPhone 15" "iOS17.0")   # 设备类型与 runtime 标识按 list 输出写
xcrun simctl boot "$UDID"
xcrun simctl list devices | grep aru-agentdevice
```

记录 UDID（写配置用，不要写进仓库或文档）。模拟器应保持 Booted；宿主重启后需重新 `xcrun simctl boot "$UDID"`（shutdown 态下 open 是否自动 boot 未验证）。

### 安卓模拟器（常驻 LaunchAgent）

建一台专用 AVD（名称建议 `aru-android-emu`），不要和其他用途共用。模拟器二进制必须写绝对路径：用户级 LaunchAgent 的 PATH 极简，`command -v emulator` 会找不到。

用户级 LaunchAgent 示例（label `com.zlxlabs.aru-android-emu`，plist 放 `$HOME/Library/LaunchAgents/`，0600）。plist 是 XML，**不会**展开 `$HOME`：写入前把 `__EMULATOR_BIN__`、`__ANDROID_SDK__`、`__HOME__` 换成绝对路径。

```xml
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>Label</key>
  <string>com.zlxlabs.aru-android-emu</string>
  <key>ProgramArguments</key>
  <array>
    <string>__EMULATOR_BIN__</string>
    <string>-avd</string>
    <string>aru-android-emu</string>
    <string>-no-window</string>
    <string>-no-audio</string>
    <string>-no-boot-anim</string>
    <string>-no-snapshot-save</string>
  </array>
  <key>RunAtLoad</key>
  <true/>
  <key>KeepAlive</key>
  <true/>
  <key>StandardOutPath</key>
  <string>__HOME__/.aru-agentdevice/logs/aru-android-emu.stdout.log</string>
  <key>StandardErrorPath</key>
  <string>__HOME__/.aru-agentdevice/logs/aru-android-emu.stderr.log</string>
  <key>EnvironmentVariables</key>
  <dict>
    <key>ANDROID_SDK_ROOT</key>
    <string>__ANDROID_SDK__</string>
    <key>ANDROID_HOME</key>
    <string>__ANDROID_SDK__</string>
    <key>ANDROID_AVD_HOME</key>
    <string>__HOME__/.android/avd</string>
    <key>PATH</key>
    <string>__ANDROID_SDK__/emulator:__ANDROID_SDK__/platform-tools:/usr/bin:/bin</string>
  </dict>
</dict>
</plist>
```

先 `mkdir -p -m 0700 "$HOME/.aru-agentdevice/logs"`，再：

```sh
launchctl bootstrap "gui/$(id -u)" "$HOME/Library/LaunchAgents/com.zlxlabs.aru-android-emu.plist"
```

等到 `adb shell getprop sys.boot_completed` 为 `1`，把 `adb devices` 里 `emulator-*` 那条 serial 记成 `<EMU_SERIAL>`（写配置用，不进仓库）。已加载后重启用 `launchctl kickstart -k "gui/$(id -u)/com.zlxlabs.aru-android-emu"`。

### 安卓真手机

只接一台 USB 真机，并保持 `adb devices` 为 `device`（不是 `unauthorized`）。需要：

1. 开发者选项与 USB 调试。
2. **MIUI「USB 调试（安全设置）」**：`press` 走 instrumentation 注入，该开关对应属性 `persist.security.adbinput`。有 root 时 `adb shell su -c "setprop persist.security.adbinput 1"`（persist，重启保留）；无 root 必须在开发者选项手工打开，否则 press 被拒。已是 `1` 时不要改。
3. **helper 安装**：上游识别已装 helper（`installedSha256` 与包内 APK 一致）后不重装。APK 在 `agent-device` 包内 `android/snapshot-helper/dist/agent-device-android-snapshot-helper-0.21.37.apk` 与 `android/ime-helper/dist/agent-device-android-ime-helper-0.21.37.apk`，装完 `versionName` 须为 `0.21.37`。MIUI 默认禁 USB 安装：无 root 时 `adb install` 返回 `INSTALL_FAILED_USER_RESTRICTED`，须在开发者选项打开「USB 安装」；有 root 时 `adb push` 到 `/data/local/tmp/` 后 `su -c "pm install -r -g <apk>"`，不要改其它系统设置。
4. 前台不是桌面（launcher）时，视为可能有人在用：不要向该真机发按键，也不要 `open` 抢前台。

记录 serial 为 `<SERIAL>`。`android-phone` 必须配置非空 `allowed_apps`。

### 写配置并启用

节点数据目录写 `agentdevice.json`（0600）。`bin`/`state_dir`/`claims_dir` 必填绝对路径，`targets` 非空；未知字段拒绝。每项 target 的 `resource` 必须是已声明资源名（`ios-sim`、`android-emu`、`android-phone`）。`ios` target 必须有 `udid`、不得有 `serial`/`allowed_apps`；`android` target 必须有 `serial`、不得有 `udid`；`android-phone` 还必须有非空 `allowed_apps`（反向域名包名）。`state_dir` 同时作为上游的 `--state-dir` 与 `AGENT_DEVICE_HOME`，`claims_dir` 是 claim 记录目录（两个目录建议 0700）。一份 daemon 服务全部 target：

```sh
DATA="$HOME/Library/Application Support/aru/data"
cat > "$DATA/agentdevice.json" <<EOF
{"bin":"$HOME/.aru-agentdevice/node_modules/.bin/agent-device","state_dir":"$HOME/.aru-agentdevice/state","claims_dir":"$HOME/.aru-agentdevice/claims","targets":[{"resource":"ios-sim","platform":"ios","udid":"<UDID>"},{"resource":"android-emu","platform":"android","serial":"<SERIAL>"},{"resource":"android-phone","platform":"android","serial":"<SERIAL>","allowed_apps":["com.android.settings"]}]}
EOF
chmod 0600 "$DATA/agentdevice.json"
```

`android-phone` 的 `allowed_apps` 写成 `["*"]` 表示该真机上任意 App 都允许 Agent 打开，包括已登录账号的 App；这必须是配置里写明的选择，`"*"` 只能单独出现，不能与其它包名混用。

只有 iOS 模拟器的节点可以省略安卓 target。

**先网关后节点**：网关必须先升级到含 agentdevice 声明的版本，否则节点注册被拒 `VERSION_MISMATCH: unknown adapter "agentdevice"`（与 cua 同理）。然后重启节点（Mac 重新 `launchctl bootstrap`，或对已加载的 LaunchAgent 用 `launchctl kickstart -k "gui/$(id -u)/com.zlxlabs.aru-node"`）；节点重启会让该设备所有资源短暂离线，选无租约的窗口操作。启用后 `aru device tools --device <设备名> --resource ios-sim`（以及已配置的 `android-emu` / `android-phone`）的 `adapter` 应显示 `agentdevice`。Agent 令牌需含各资源（`<设备>:ios-sim`；这些资源名不带 `desktop:`/`browser:` 前缀）。

**配置迁移（rc.13 起）**：旧单设备形状（顶层 `udid`、没有 `targets`）会被拒绝，节点启动失败，该设备全部资源离线。升级到 rc.13 之前必须改成 `targets` 结构，不做兼容读取。令牌白名单里的 `<设备>:agentdevice` 换成 `<设备>:ios-sim`（以及实际启用的 `android-emu` / `android-phone`）。

升级前（会被拒）：

```json
{"bin":"$HOME/.aru-agentdevice/node_modules/.bin/agent-device","state_dir":"$HOME/.aru-agentdevice/state","claims_dir":"$HOME/.aru-agentdevice/claims","udid":"<UDID>"}
```

升级后：

```json
{"bin":"$HOME/.aru-agentdevice/node_modules/.bin/agent-device","state_dir":"$HOME/.aru-agentdevice/state","claims_dir":"$HOME/.aru-agentdevice/claims","targets":[{"resource":"ios-sim","platform":"ios","udid":"<UDID>"}]}
```

**版本闸与回退**：节点启动时执行 `<bin> --version`，输出不逐字等于 `0.21.37`（含找不到 node、二进制缺失、版本不符）时**整个节点启动失败、设备离线**——影响该设备全部资源，不只 agentdevice。回退：删除或改名 `agentdevice.json` 再重启节点，设备恢复（其余资源不受影响）；修好版本问题后再重新启用。升级上游须按钉死版本流程：重录 `adapter/agentdevice/testdata` 后人工改钉，不是改配置字段。

### 上游固定路径与体积

即使 `state_dir`/claims 全部重定向，agent-device 0.21.37 仍把 XCTest runner 构建、日志与快照桥写到固定前缀 `~/.agent-device/{apple-runner,logs,snapshot-source}`。一轮完整验收实测合计约 8.7 MB（apple-runner ≈8.5 MB，是 runner 构建缓存）；日常使用主要增长也在这里。建议在无 agentdevice 租约时整目录删除 `~/.agent-device`（下次 open 重建 runner，首次调用会变慢）；`state_dir`/`claims_dir` 只存会话元数据与 claim 记录，体积可忽略，清空即释放。

## WebBridge 配置

WebBridge 闭源，项目页 https://www.kimi.com/en/features/webbridge 。

**已验证版本：** WebBridge 守护进程 2.0.32 + 扩展 2.0.22。验证日期 2026-11-19，aru 版本 0.1.0-rc.27；证据见 [`docs/ref/upstream-evidence-261119/`](ref/upstream-evidence-261119/)。

从官方页面获取守护进程和 Chrome 扩展，按上游说明安装。本仓不发布安装包。

首次连接：在本机启动守护进程（只听 `127.0.0.1`），把扩展的 `local_url` 设为 `ws://127.0.0.1:<port>/ws`，打开对应 Chrome profile。写成 `http://127.0.0.1:<port>` 时握手返回 404，扩展连不上。健康检查路径是 `/status`，扩展连上后应显示 `extension_connected`。Chrome 需打开扩展的「允许访问文件网址」。每个 profile 单独守护进程和端口；一个守护进程只有一个扩展名额。端口不要和设备上已有的 WebBridge 冲突：改 `local_url` 后，原来连着的守护进程会失去扩展。不要复用其他用户正在使用的浏览器 profile。

在节点的 `<data-dir>/webbridge.json` 创建配置；格式由 `adapter/webbridge` 与 `node/` 代码定义：顶层 `profiles` 数组，每项含必需 `name`、`command`，可选 `port`、`args`、`health_path`、`slots`。每个 profile 使用独立端口和对应的本机 WebBridge/扩展；`health_path` 默认 `/status`。`slots` 缺省为 1（资源名是 `browser:webbridge:<profile>`）；大于 1 时同一守护进程拆成 `browser:webbridge:<profile>#1` 到 `browser:webbridge:<profile>#N`（N 最大 16，非法值启动失败），不再登记无槽号的 `browser:webbridge:<profile>`。profile 名不能包含 `#`、`/`、`\`、`:`。令牌要逐个授权槽资源，例如 `mac1:browser:webbridge:work#1,mac1:browser:webbridge:work#2`；申请时用 `--browser webbridge:work#1`。槽共用同一份 Chrome 登录态，一个 Agent 登出或改账号会影响所有槽，风险由使用者承担。`find_tab` 带 `active:true` 会借用用户当前标签页。例如：`{"profiles":[{"name":"work","port":10086,"command":"/absolute/path/to/kimi-webbridge","args":["run","--addr","127.0.0.1:{port}"],"health_path":"/status","slots":4}]}`，`args` 里的 `{port}` 由节点替换成该项的 `port`

每个 profile 的 `args` 必须包含回环 `--addr`（如上例所示）：`args` 缺失 `--addr` 或把
地址绑到非回环地址（任意回环 IP 均可，含 `::1`）时，节点拒绝启动该 WebBridge 进程，
健康检查也不通过，该 profile 的资源持续不可用（`TOOL_UNAVAILABLE`）。旧
`webbridge.json` 若无显式回环 `--addr`，升级后在 `args` 里补 `--addr 127.0.0.1:{port}`
并重启节点；补之前该资源不可用。

`command` 必须是本机 WebBridge 守护进程的绝对可执行路径，`args` 按该上游版本的说明填写；不要照抄示例路径。

## ego 浏览器配置

ego 本体闭源。官方获取途径是 https://github.com/citrolabs/ego-lite （该仓库是 skill 和文档，按其中说明取得 ego 与 `ego-browser`）。

**已验证版本：** ego 0.6.3（build 14 与 17 均在生产运行）。验证日期 2026-11-19，aru 版本 0.1.0-rc.27；证据见 [`docs/ref/upstream-evidence-261119/`](ref/upstream-evidence-261119/)。

节点必须以 `aru node run --allow-exec` 启动，且 Agent 令牌必须声明 `exec` 能力；Mac LaunchAgent 设 `ARU_ALLOW_EXEC=1`，Windows 安装节点时加 `-AllowExec`。`exec` 需要节点和令牌两端同时开启；ego 的脚本具有本机执行权限，只有在信任 Agent 的情况下才开放。

在节点 `<data-dir>/ego-profiles.json` 配置 profile 数组。macOS 和 Linux 上，`app`、`cli` 都必须是本机可执行文件的绝对路径。Windows 上只配置绝对路径 `app`，省略 `cli`；节点每次使用时读取 app 文件版本，并推导
`<app 所在目录>\<FileVersion>\ego-browser.exe`（例如 `0.6.3.14`）。资源名带后端后，WebBridge 与 ego 可以配置同名 profile（例如两边都叫 `work`），会登记成 `browser:webbridge:work` 与 `browser:ego:work` 两个资源：

macOS 或 Linux：

```json
[
  {
    "name": "work",
    "app": "/absolute/path/to/ego",
    "cli": "/absolute/path/to/ego-browser",
    "slots": 2
  }
]
```

Windows：

```json
[
  {
    "name": "work",
    "app": "C:\\Program Files\\Citro Labs\\ego lite\\Application\\ego.exe"
  }
]
```

`slots` 是可选整数，缺省 `1`（资源为 `browser:ego:<profile>`，行为与单槽一致）；取值 `1` 到 `16`，其他值拒绝启动。`slots` 大于 `1` 时节点登记 `browser:ego:<profile>#1` 到 `#N` 共 N 个单持有者资源，共用一个 ego 实例，资源名中不登记无槽号的 `browser:ego:<profile>`。Agent 令牌要逐个授权槽资源（如 `mac1:browser:ego:work#1`、`mac1:browser:ego:work#2`），网关不自动挑槽。profile 名只允许字母、数字、`-`、`_`、`.`，不能包含 `#` 或 `:`。

在 `<data-dir>/ego/template/` 放置完成引导的 ego 数据目录：在一台机器上完成 ego 引导后退出 ego，再复制完整数据目录作为模板。不可用过小的种子目录代替；完整模板可在 Mac 与 Windows 之间共用，复制时符号链接不会被复制。节点按需从模板为 profile 建立独立数据目录。

账号隔离单位是 profile；同一 profile（或同一槽）同一时刻只能由一个 Agent 使用。需要并行访问不同账号时，分别配置独立 profile，不要让多个 Agent 共用一个 profile。多个可信 Agent 需要共用一个 ego 实例时，把 profile 配成多个 `slots`：每个租约的脚本在 `aru.space`（形如 `aru-<租约ID>`）自己的任务空间里运行，归还只结束本租约的空间，最后一个持有者归还后实例关闭。空间边界靠约定：脚本可以列出并接管其他 Agent 的空间，超时只终止自己的客户端而不影响其他槽，所以只适合互相信任的 Agent；同一 profile 还共享同一登录态，风险由使用者承担。

Windows 安装 ego 需要管理员权限。断开的会话中 UAC 提示框不可见；可从持有管理员令牌的 SSH 会话启动安装。但节点和 `ego-browser` 必须以非管理员身份运行，否则 ego 会以退出码 `9` 拒绝连接。

桌面探活失败时，`browser:*` 仍可用，但 `desktop:agent-desktop`、`desktop:cua` 与 `exec` 不可用；节点桌面会话不可用时，所有资源都不可用。

## 本机 Agent 接入

本机 Agent 默认走 CLI 加技能，不注册 MCP：MCP 的工具定义每次会话都进上下文，也会诱导 Agent 优先走远程；CLI 只在技能触发时才用。MCP 留给不能跑命令行的客户端。

为 Agent 单独建令牌（见「建设备和令牌」），把连接参数写进仅 Agent 可读的 `~/.config/aru/agent.env`（0600，目录 0700），只含两行：

```sh
ARU_GATEWAY=http://<gateway-ip>:8080
ARU_TOKEN=<agent-token>
```

再装 `~/.local/bin/aru` 包装脚本，`set -a` 后 source 环境再 `exec` 真实二进制，令牌不进命令行参数：

```sh
#!/bin/sh
set -a
. "$HOME/.config/aru/agent.env"
set +a
exec /usr/local/bin/aru "$@"
```

包装脚本固定用 Agent 令牌；`aru admin` 命令要直接调真实二进制并带管理员环境，否则返回 `UNAUTHORIZED`。`aru status` 不列 profile 名，建议在 `~/.config/aru/devices.md` 写本机设备和资源清单，这个文件不进仓库。

技能安装：把仓库中的 `skills/aru` 链接或复制到 Agent 的技能目录，例如 `ln -s <aru仓库>/skills/aru <agent技能目录>/aru`；技能未触发时 aru 不占上下文。

### MCP stdio

不能跑命令行的客户端把 `aru mcp` 配成 stdio 服务器。凭据用环境变量，不要写进 args：

```json
{"command":"aru","args":["mcp"],"env":{"ARU_GATEWAY":"http://<gateway-ip>:8080","ARU_TOKEN":"<agent-token>"}}
```

验证：向 stdin 各写一行 JSON-RPC（`initialize`，再 `notifications/initialized`，再 `tools/list`）。`initialize` 的 `protocolVersion` 为 `2024-11-05`；`tools/list` 应列出 `lease_acquire` 等 Agent 工具，且不含 `admin` 工具。

```sh
printf '%s\n' \
  '{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05","capabilities":{},"clientInfo":{"name":"check","version":"0"}}}' \
  '{"jsonrpc":"2.0","method":"notifications/initialized"}' \
  '{"jsonrpc":"2.0","id":2,"method":"tools/list"}' \
| ARU_GATEWAY='http://<gateway-ip>:8080' ARU_TOKEN='<agent-token>' aru mcp
```

## 验证：第一次申请、调用和归还

节点运行并连上网关后，在 Agent 终端设置 `ARU_GATEWAY` 和专用 `ARU_TOKEN`，执行 `aru lease acquire --device mac1 --desktop` 申请桌面租约。

从 JSON 响应取 `lease_id`，再调用窗口列表并归还：`aru call --lease <lease-id> --resource desktop:agent-desktop --tool list-windows --params '{}'`；`aru lease release --lease <lease-id>`。

`aru status` 可查看设备状态。租约可含多个资源；多资源租约的 `aru file put <path> --lease <id>` 必须显式加 `--resource desktop:agent-desktop` 或 `--resource browser:webbridge:<profile>` / `--resource browser:ego:<profile>`。需要文件闭环时，先 `aru file put --help`、上传后按调用结果使用，再在释放前完成下载；不要以 WebBridge 返回的 `fileCount` 代替对字节或 SHA-256 的核对。

## 升级

网关、节点、客户端使用同一 Release，成组升级；版本错配不受支持。协议版本不一致会使设备进入 `version_mismatch`。协议 4 起回收回执带操作身份；回收 clear 帧的 `lease_ended` 标记同属协议 4，不单独升版本。升级窗口内设备显示 `version_mismatch` 属预期。不要自动重发已执行的调用。

顺序：

1. **先停服务。** 网关：`sudo systemctl stop aru-gateway.service`。Mac 节点（join 与手工安装共用 `com.zlxlabs.aru-node` 标签）：`launchctl bootout "gui/$(id -u)" "$HOME/Library/LaunchAgents/com.zlxlabs.aru-node.plist"`。Windows 节点：`Stop-ScheduledTask -TaskName aru-node`，再按路径结束残留进程（不要按进程名全杀，避免误杀 Agent 侧 CLI）：`Get-Process aru -ErrorAction SilentlyContinue | Where-Object { $_.Path -eq (Join-Path $env:USERPROFILE 'aru\aru.exe') } | Stop-Process -Force`。
2. **再完整备份数据目录。** SQLite 处于 WAL 模式，不能在运行中复制。网关备份 `/var/lib/aru`；Mac 备份 `$HOME/Library/Application Support/aru/data`；Windows 备份 `%USERPROFILE%\aru\data`。确认文件存储有足够空间。
3. **替换二进制。** 下载新 Release，校验所用资产的 SHA-256，原位替换单文件。Mac 再跑 `zsh aru-signing.zsh install <新aru> <新agent-desktop>`，用同一张本地证书覆盖 `$HOME/.aru-signing/bin/`，无需重新授权。
4. **明确重启仍要跑的进程。** 网关：`sudo systemctl start aru-gateway.service`。Mac：join 与手工节点都 bootstrap 同一个 plist：`launchctl bootstrap "gui/$(id -u)" "$HOME/Library/LaunchAgents/com.zlxlabs.aru-node.plist"`；重签后用 `launchctl kickstart -k "gui/$(id -u)/com.zlxlabs.aru-node"` 强制重启。Windows：`Start-ScheduledTask -TaskName aru-node`。
5. **核验。** `aru version` 确认三端是同一版本；`aru status` 确认设备在线。Mac 在 LaunchAgent 会话下运行顶层 `aru doctor`；`aru node doctor` 仍可直接检查节点。Windows 检查 SmartScreen 提示及节点状态。

### 回滚

停服务（同上），把备份的数据目录还原到原路径，把旧二进制还原到原路径（Mac 用当时那份 `aru-signing.zsh install` 的二进制覆盖签名目录），再按上面第 4 步重启，用 `aru version` 和 `aru status` 核验。WAL 备份必须来自停服务之后的完整目录拷贝；缺 `-wal`/`-shm` 的拷贝不能当备份。

## 卸载

使用 `aru join` 接入的节点应在目标机运行 `aru leave`。它会先向网关原子吊销节点令牌并清除所有 Agent 对该设备的授权；存在有效或待回收租约时会拒绝且不改本地文件。成功后停止并删除 LaunchAgent、计划任务或 systemd user unit，删除 `node.json` 与节点令牌文件，但保留数据目录里的其他文件。网关连接失败时也会完成本地卸载，输出「本地已移除，控制端仍待吊销」及 `aru admin device remove --name <设备名>` 补偿命令；网关恢复后由管理员执行该命令。

手工部署的旧节点仍需按对应平台步骤手动卸载。停止并禁用网关服务（`sudo systemctl disable --now aru-gateway.service`），再删除 `/etc/systemd/system/aru-gateway.service`、`/etc/aru/gateway.env` 和 `/usr/local/bin/aru`；只有确认不再需要数据库、审计与文件时，才单独备份后删除 `/var/lib/aru`。Mac 用 `launchctl bootout "gui/$(id -u)" "$HOME/Library/LaunchAgents/com.zlxlabs.aru-node.plist"` 停止 LaunchAgent，再移除 plist、脚本和 aru；Windows 在任务计划程序停止并删除 `aru-node` 任务，按升级一节的按路径过滤命令结束残留的节点进程，再移除 `%USERPROFILE%\aru`。

## 排障

控制端和目标机都可运行 `aru doctor`；加 `--json` 输出结构化结果。节点角色定位实际的 node.json：显式 `--config <路径>` 优先，其次读已安装节点服务定义（`aru join --data-dir` 写出的那份），最后才是默认数据目录。查询调用记录请使用命令行 `aru admin audit list`，需要管理员令牌（不提供 MCP 操作）。返回调用、租约、设备、资源、工具标识，状态、创建时间、持有者用户名和参数哈希，不返回参数值或结果原文。

- 设备为 `offline`：确认用户桌面已登录、节点进程仍运行、网关地址可达；节点不要放进 Session 0。macOS 必须从 LaunchAgent 链路检查权限。
- `version_mismatch`：网关、节点、客户端必须是同一 Release；不要只替换一端。
- `permission_missing`（Mac）：授权要给当前的 `aru-node` 本体（`agent-desktop` 作为其子进程沿用该授权）。开关显示开着也可能无效——授权绑的是签名身份，ad-hoc 换二进制即失效。`ax_error=-25211` 表示授权对不上当前程序，先签名后授权，或在隐私列表里删除旧项再授权。软链可以（TCC 看真实路径）；SSH 下的检查不能证明 LaunchAgent 有权限。Windows 未签名程序可能被 SmartScreen 阻止。
- Mac 上 `exec` 卡住或超时：可能是 macOS 隐私授权弹窗。用 `desktop:cua`（不是 `desktop:agent-desktop`）取得 `UserNotificationCenter` 的 PID，向 `list_windows` 传 `pid`，再调用 `get_window_state` 并传 `tree_format: "elements"`。仅当弹窗由本任务触发时，点击 label 为「允许」或 `Allow` 的 `AXButton`；点击结果可能是 `effect: unverifiable`，需重新读取并确认窗口消失、原命令已返回。`desktop:agent-desktop` 的 `list-windows` 列不出这类弹窗。
- Windows 设备会话仍正常但突然报 `locked`：可能是 UAC 提示挂在安全桌面上。Agent 看不到也点不到，屏幕抓取也可能失败；需要人到设备上应答。按上文配置免人工提权可避免后续提示。
- 设备资源被隔离：`aru admin device clear --help` 后执行 `aru admin device clear --name <device>`；设备隔离恢复需此命令。返回 `pending` 表示异步清理尚未完成，之后再查 `aru status`。浏览器资源隔离时桌面也可能暂不可申请（反例 26），不能据此判断桌面本身损坏。
- 桌面输入调用超时导致隔离时，上游守护进程可能仍在输入，先在设备上确认输入已停止，再执行 `aru admin device clear`（issue [#70](https://github.com/zlxlabs/agent-remote-use/issues/70)）。
- 设备不可用或 `TOOL_UNAVAILABLE`：核对本地上游服务是否运行且只监听回环地址、profile 端口和健康检查路径是否正确。保留错误码与相关状态，不要整段公开日志或响应体。
- `exec` 被拒：默认关闭；Mac 需 LaunchAgent 环境变量 `ARU_ALLOW_EXEC=1`，Windows 安装需 `-AllowExec`，并且 Agent 令牌也要声明 `exec`。
