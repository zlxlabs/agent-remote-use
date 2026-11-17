# 2. `aru up --install` 安装用户级网关服务

- Status: Accepted
- Date: 2026-11-17
- Supersedes: ADR 0001 中「不添加 `aru gateway install`、不自动 `launchctl`、不新增网关 LaunchAgent 模板」的决定

## Context

`aru up` 已准备网关数据目录、TLS 身份、监听地址与控制端配置，但仅以前台运行时，关闭终端或注销控制端用户会使网关停止。旧 macOS LaunchAgent 模板缺少 `--tls`，与 `aru up` 写入的 HTTPS 地址及证书 pin 不兼容。

## Decision

- `aru up --install` 在本地状态 reconcile 与 `config.json` 写入成功后，安装并启动当前用户的常驻服务：macOS 使用 `gui/<uid>` 域 LaunchAgent，Linux 使用 `systemctl --user`。Windows 控制端继续拒绝 `aru up`。
- 服务启动命令固定为当前 `aru` 可执行文件的绝对路径、`gateway run --tls`、`listen.json` 中的每个监听地址及本次 `aru up` 的数据目录。服务定义只包含运行参数和日志位置，不含令牌或 pin；就绪探测使用同一份控制端配置中的网关 URL、pin 与 Agent 令牌。
- 再次安装以新定义替换服务并启动；不提供卸载、LaunchDaemon 或免登录启动。
- 用户级服务依赖用户登录会话。macOS 需要用户登录后 LaunchAgent 才运行；Linux 的 `systemd --user` 不承诺用户未登录时启动，本决策不启用 linger。
- macOS 合盖会挂起进程，网关无法在冻结期间处理租约；墙钟跨过租约到期时间后仍会回收，合盖可能造成租约丢失。

## Consequences

- macOS 的常驻服务需要已登录的图形用户会话；Linux 的用户服务需要该用户会话，不是免登录守护进程。
- `aru up --run` 仍可用于前台运行；`--install` 与 `--run` 互斥。
- 安装后以带 pin 的 `/v1/status` 请求确认网关就绪，超时明确失败并给出服务日志路径，不重复安装。
