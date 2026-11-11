# DESIGN-note：Mac 短路径 onboarding

## 目标

开源读者一眼能看出：一台电脑不必装 aru；典型路径是 Mac 上的 Agent 去远控 Windows 或另一台 Mac。设计允许把 Mac 用户级网关写成部署手册（前台 `gateway run` 即可跑通），并写明合盖挂起不会走启动时停机顺延、跨过到期的租约会丢。24 小时常开仍指向现有 Linux systemd。

## 非目标

- 不添加 `aru gateway install`、不自动 `launchctl`、不改 plist 的安装脚本。
- 不新增 LaunchAgent 模板文件（另卡）。
- 不改网关租约睡眠/TTL 代码。
- 不做 Web 控制台、brew、一键回显演示、令牌 `--out`。
- 不修 issue #97。
- 不把「在同一台 Mac 上借本机桌面」写成推荐默认。

## 为什么不是分区 / 删除 / 约定

- **分区**：采用。网关在 Agent 所在的 Mac，节点在 Windows 或另一台 Mac。
- **删除**：不删 Linux systemd 24 小时路径；短路径是补充，不是替换。
- **约定**：合盖丢租约必须写进手册，不能只靠「别合盖」的口头约定。

## 方案要点与已否决方案

- **要点**：
  - 画像：一台电脑不必装；Agent 在 Mac，节点在 Windows 或其他 Mac。
  - 设计表 macOS 行改为允许写用户级常驻/前台短路径手册，并写合盖丢租约。
  - 短路径两机：Mac 上网关听 overlay（禁止示例用 `127.0.0.1` 当远程节点地址），Windows 用现有 `install-node.ps1`；Agent 令牌留在 Mac。
  - 同机借本机桌面允许但不推荐，必须写代价。
  - 不做安装命令。合盖语义按现状代码写「丢租约」，不写「停机不计入 TTL」。
- **已否决**：
  - Web 控制台。
  - `aru gateway install`。
  - 一键回显当 onboarding。
  - 令牌 `--out`。
  - 把同机借本机桌面写成推荐默认。

## 关键不变式

1. Linux systemd 仍是 24 小时常开的推荐方式。
2. 远程节点的网关地址必须是 overlay，不能是 `127.0.0.1`。
3. 合盖挂起不走启动时停机顺延；跨过到期的租约会丢。
4. Agent 令牌留在 Mac，不随节点安装拷到 Windows。
