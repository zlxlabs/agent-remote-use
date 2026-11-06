# agent-remote-use

aru 是 tailnet 内共享真实 Windows、Mac 设备的薄网关：提供认证、租约、转发、文件与审计，桌面和浏览器操作由上游适配器执行。已实现网关、节点、CLI/MCP 客户端、租约回收、文件通道、桌面、`exec` 与 WebBridge 适配器；Mac 与 Windows 主链路已完成真机验证，`exec` 默认关闭。

最短部署路径：按[部署指南](docs/deploy.md)安装 Linux 网关、注册设备与令牌、启动桌面会话节点，再申请租约、调用并归还。网关 `--listen`、`--data-dir` 必须显式配置。

Windows 脚本入口：`.\install-node.ps1 -Gateway http://<gateway-ip>:8080 -Device win1 -TokenFile <token-file> -AgentDesktopExe <agent-desktop.exe>`；需要时加 `-AllowExec`。

- [部署与第一次归还](docs/deploy.md) · [权威设计与验收反例](docs/designs/agent-remote-use.md)
- [调研材料](docs/ref/) · [协作约定](AGENTS.md) · 开发验证：`make lint`、`make test`（Docker 工具链）
