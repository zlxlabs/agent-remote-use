# agent-desktop 1.0.2 权限命令录制

## 环境与录制规则

- 环境：macOS 27.2.1，arm64。
- LaunchAgent 录制使用节点 LaunchAgent 所用的数据目录中 `bin/agent-desktop`，解析符号链接后与节点安装的 `agent-desktop` 可执行文件相同；执行 `--version` 确认为 `agent-desktop 1.0.2`。
- LaunchAgent 录制由一次性 `gui/<uid>` LaunchAgent 直接 exec 可执行文件，不经 SSH shell 代执行；每条命令分别保存 stdout、stderr 和退出码。
- stdout/stderr 保留录制原始字节，唯一脱敏是将本机 home 前缀替换为 `<home>`。`.rc` 是十进制退出码加换行。
- 未执行任何带 `--request` 的命令，没有发起授权，也没有更改 TCC 设置。

## 当前权限状态

LaunchAgent 下 `permissions` 报告：`accessibility=denied`、`screen_recording=denied`、`automation=unknown`。因此状态录制命名为 `permissions_denied`；其中辅助功能和屏幕录制未授权。命令报告的顶层 `ok` 为 `true`，不改变上述各项状态。

注意：一次性 LaunchAgent 直接 exec 时，TCC 的责任进程是 agent-desktop 自身，与节点进程拉起它时（责任进程沿节点链路判定）不一定相同。本录制只证明「未授权」形状，不代表节点上下文的授权状态；「已授权」形状尚未录制（推断，待证：需在节点子进程上下文录）。

SSH 对照的状态字段相同：`accessibility=denied`、`screen_recording=denied`、`automation=unknown`。SSH 录制只用于区分执行上下文，不作为 LaunchAgent 桌面会话状态的替代。

## 文件与命令对应

每个命令均有 `.out`、`.err`、`.rc` 三个文件，分别对应标准输出、标准错误和进程退出码；例外：`permissions_granted_derived` 是派生形状，只有 `.out`。

| 文件前缀 | 命令 | 上下文 |
| --- | --- | --- |
| `permissions_denied` | `agent-desktop permissions` | 一次性 LaunchAgent，直接 exec |
| `permissions_help` | `agent-desktop permissions --help` | 一次性 LaunchAgent，直接 exec；子命令帮助可用，退出码为 0 |
| `version` | `agent-desktop --version` | 一次性 LaunchAgent，直接 exec |
| `permissions_ssh` | `agent-desktop permissions` | SSH 会话直接执行，仅作对照 |
| `permissions_granted_derived` | 派生，非真实录制：来源 `permissions_denied.out`，两项 `denied`→`granted` 并删除 `suggestion` | 待新 Mac 节点子进程上下文真实录制替换，跟踪 #173 |
