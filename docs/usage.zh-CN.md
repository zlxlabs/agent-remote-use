# 日常使用速查

本文适用于已完成配对的设备。安装、信任提示和各平台上游组件配置见[部署指南](deploy.zh-CN.md)。

## 给 Agent 最小权限

只为明确的设备和所需资源签发令牌。只有确实需要远程进程时才加 `exec`，且节点侧也必须开启。默认不要授予 `raw`。在控制机上用管理员令牌执行管理命令，再通过密钥管理器或权限为 `0600` 的令牌文件交付 Agent 令牌；不要经聊天、源码仓库或日志传递。

```sh
export ARU_GATEWAY="https://<gateway-host>:<port>"
export ARU_TOKEN=<管理员令牌>
aru admin token create --kind agent --user <agent-name> \
  --resources <device-name>:desktop:agent-desktop,<device-name>:browser:webbridge:<profile>
```

客户端应固定网关的 Subject Public Key Info（SPKI，主体公钥信息）SHA-256，并将令牌单独保存。`~/.config/aru/config.json` 和令牌文件权限设为 `0600`；相对 `token_file` 路径相对于配置目录解析：

```json
{
  "gateway": "https://<gateway-host>:<port>",
  "gateway_pin": "sha256:<64-hex-SPKI-sha256>",
  "token_file": "agent.token"
}
```

也可以通过客户端密钥注入机制提供 `ARU_GATEWAY` 和 `ARU_TOKEN`。若两个连接值都通过命令行参数或环境变量显式提供，磁盘配置（包括 pin）会被跳过；此时不要依赖 `config.json` 的 pin。未经带外核验网关身份，绝不可关闭 pin 校验或接受 pin 变化。

## 使用资源

先运行 `aru status`，只申请任务所需资源。holder 使用唯一会话/派发 ID，完成后归还。CLI 与 MCP 操作流程见 [Agent 指南](../skills/aru/SKILL.zh-CN.md)。

- **桌面：** `desktop:agent-desktop` 要求节点运行在已登录、未锁定的桌面会话中，并已授予所需系统权限。`desktop:cua` 是可选替代后端，与其他桌面后端互斥。
- **移动设备：** `ios-sim`、`ios-device`（USB iPad/iPhone 真机）、`android-emu`、`android-phone` 驱动 macOS 节点上的专用设备；各资源的工具集不同（`ios-device` 没有 `type`——文本输入用 `fill`），真机签名类失败会在错误文案里给出修复路径。安装与前置条件见[部署文档](deploy.zh-CN.md)。
- **文件（`fs`）：** 只能在节点配置的文件系统根目录内使用，并且需要相应授权资源和租约。检查节点的 `fs` 配置与声明工具，不要假定任意路径已开放。
- **浏览器：** WebBridge 需要已配置的 Chrome/profile 和扩展；profile 参数必须将 `--addr` 绑定到回环地址。Ego 要求节点启用 `--allow-exec`，Agent 令牌带 `exec` 能力。按 `aru status` 显示的后端/profile 精确选择。
- **`exec`：** 节点侧（`aru join --allow-exec` 或等效节点配置）与 Agent 令牌（`--capabilities exec`）必须同时启用。它会在远端运行进程，只对可信 Agent 按需授权。

```sh
aru lease acquire --device <device-name> --resource desktop:agent-desktop --holder <session-id>
aru call --lease <lease-handle> --resource desktop:agent-desktop --tool list-windows --params '{}'
aru lease release --lease <lease-handle>
```

## 日常值守与恢复

```sh
aru status
aru doctor
```

资源处于 `quarantined` 时，检查原因和 `caused by` 中的 holder/租约。历史 holder 不等于当前仍被占用。在途调用可能自行恢复；不要反复申请或重发调用。若是重启/过期导致隔离，先确认设备状态干净，再由管理员清除设备隔离：

```sh
aru admin device clear --name <device-name>
```

只有检查过设备和活动任务后才做此管理恢复；它不能替代对 revoked 或未知租约的调查。节点或网关重启后，用 `aru doctor` 检查服务状态、用 `aru status` 检查连接。用户级服务需要重新登录后才会恢复；macOS 睡眠会暂停机器。先恢复服务/桌面会话，再检查资源状态。调用结果不确定时绝不自动重发：先查原调用结果和设备状态，再判断新调用是否安全。
