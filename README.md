# agent-remote-use

让 tailnet 内的多个 Agent 安全共用多台真实设备的薄网关。Agent 自己借一台 Windows 或 Mac，装包、操作桌面和浏览器，带回证据，再把设备还掉。

状态：骨架可跑。工具链走 Docker（`make lint` / `make test`），本机不需要 `go`。

```
aru gateway init --data-dir ./data
aru gateway run --listen 127.0.0.1:8080 --data-dir ./data
aru admin token create --kind agent --resources mac1:echo --gateway http://127.0.0.1:8080 --token <admin>
aru admin device add --name mac1 --gateway http://127.0.0.1:8080 --token <admin>
aru node run --gateway http://127.0.0.1:8080 --token <node> --device mac1 --enable-echo
aru lease acquire --device mac1 --resource echo --gateway http://127.0.0.1:8080 --token <agent>
aru call --lease <id> --resource echo --tool echo --params '{"message":"hi"}' --gateway http://127.0.0.1:8080 --token <agent>
aru lease release --lease <id> --gateway http://127.0.0.1:8080 --token <agent>
```

Windows 节点（`aru.exe` 与脚本放在同一目录）：`.\install-node.ps1 -Gateway http://127.0.0.1:8080 -Device win1 -TokenFile C:\path\node-token.txt -AgentDesktopExe C:\path\agent-desktop-win32-x64.exe`。
任务在当前用户交互登录时启动；令牌文件首次读取后删除，日志追加到 `%USERPROFILE%\aru\node.log`。
需要启用进程执行能力时再加 `-AllowExec`。

网关的 `--listen` 和 `--data-dir` 必须显式给出，没有默认值。

- 设计：[docs/designs/agent-remote-use.md](docs/designs/agent-remote-use.md)
- 调研材料：[docs/ref/](docs/ref/)
- 协作约定：[AGENTS.md](AGENTS.md)
