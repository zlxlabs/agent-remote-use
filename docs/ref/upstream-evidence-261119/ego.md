# ego 取证

## 版本

| 代号 | 配置的 ego 资源 | 应用与 CLI 版本 | 说明 |
|---|---|---|---|
| macOS arm64 节点 1 | ego-a（4 槽）、ego-b | 应用 `0.6.3 build 17`；CLI `ego-browser 0.6.3 build 17`（chromium 156.0.8078 patch 96、node v24.22.1） | 取证时实测 |
| macOS arm64 节点 2 | ego-a（4 槽）、ego-b | 应用 `0.6.3 build 14`；CLI `ego-browser 0.6.3 build 14`（chromium 156.0.8078 patch 96、node v24.22.1） | 取证时实测 |
| macOS arm64 节点 3 | 无 ego 配置 | CLI 不存在 | — |
| Windows amd64 节点 1 | ego-a（4 槽）、ego-b | 应用 `0.6.3 build 14`；CLI `ego-browser 0.6.3 build 14`（chromium 156.0.8078 patch 96、node v24.22.1） | 取证时实测 |
| Windows amd64 节点 2 | 无 ego 配置 | — | 未探测（该节点 doctor 失败后只做了文件清理；资源列表里也没有 ego） |

## 实际监听（TCP LISTEN，只分类）

| 代号 | 结果 |
|---|---|
| macOS arm64 节点 1 | ego-a#1 租约内由 `run_script` 在设备上观察：ego 应用及其 10 个子进程**没有任何 LISTEN 的 TCP socket**（`lsof -iTCP -sTCP:LISTEN` 对这些 pid 无输出）；只有对外的已建立连接。 |
| macOS arm64 节点 2 | 未取证：该机是用户日常使用的笔记本，观察 ego 监听必须拉起 ego 应用窗口，卡面禁止打扰用户会话。 |
| Windows amd64 节点 1 | 未取证：公司机器，同上；取证时没有 ego 进程在运行（0 个），无可观察对象。 |

