# Mac TCC 探针手工清单（#144 M0-P1）

真人在 **Aqua 登录桌面** 执行。终端 / SSH / 屏幕共享无控制台会话的结果不算。探针只把状态和计数写入结果文件，不要把窗口标题、AX 树或截图贴进 issue / PR。

所有路径用环境变量，不要把主机名、用户名、设备名写进提交。

## 0. 准备

在桌面终端里导出（按本机实际路径改，不要照抄示例里的 `~` 展开结果）：

```sh
export ARU_BIN="$HOME/.aru-signing/bin/aru-node"
export DESKTOP_BIN="$HOME/.aru-signing/bin/agent-desktop"
export ARU_PROBE_DIR="${TMPDIR:-/tmp}/aru-tcc-probe"
export ARU_BUNDLE_ID="com.zlxlabs.aru"
export DESKTOP_BUNDLE_ID="com.zlxlabs.aru.agent-desktop"
```

确认两个二进制已用同一自签名身份签过名（`aru-signing.zsh install`）。清单里的「check」一律是：

```sh
zsh docs/sessions/261116-onboarding-144/probe/tcc-probe.zsh check
```

它会经一次性 LaunchAgent **直接 exec** `aru-node`（跑 `node doctor`）和 `agent-desktop`（跑 `list-windows` / `snapshot` / `screenshot`），与生产节点的 TCC 主体一致。不要用终端里的 `aru node doctor` 当结论。

`result.json` 字段（只认这些）：`doctor_ok`、`doctor_permission`、`interactive_session`、`window_count`、`accessible_window_count`、`ax_element_count`、`ax_nonempty`、`png_decodable`、`png_unique_colors`、`png_not_monochrome`、`aru_cs_identifier`、`desktop_cs_identifier`。

doctor 的 JSON 字段来自 `node/doctor.go` 的 `DoctorReport`：`ok`、`permission`、`interactive_session`、`device_status`。doctor **不会**给出 AX 元素数或 PNG 是否单色；这两项由探针在 LaunchAgent 里直接调 `agent-desktop snapshot` / `screenshot` 后只保留计数。

## 1. 先看能不能区分两个 TCC 主体

打开「系统设置 → 隐私与安全性 → 辅助功能」和「屏幕录制」。

| 列表里看得到 | 记什么 | 下一步 |
|---|---|---|
| `aru-node` 与 `agent-desktop` 两项都在 | `subjects=both` | 做第 2 节四组合 |
| 只有其中一项 | `subjects=one`，写下是哪一项 | **不要硬做四组合**。改走附录 A |
| 一项都没有 | 先跑一次 `zsh packaging/macos/aru-signing.zsh request` 让系统弹出授权，再看列表 | 仍没有则走附录 A |

`request_permissions.go` 是 `aru` 进程把 `agent-desktop permissions --request` 当子进程拉起，提示框的 responsible 是 `aru-node`。两个二进制的 codesign identifier 不同（`com.zlxlabs.aru` / `com.zlxlabs.aru.agent-desktop`），所以列表里**有可能**分成两项；以本机系统设置实际显示为准，不要用文档里的「都要授权」当已经验证。

## 2. 四组合 × 两项权限

每一格：先 `reset`，再在系统设置里只打开该格要求的开关，再 `check`，把 `result.json` 抄进表（只抄状态/计数）。

```sh
export PROBE_COMBO=<格子编号>
zsh docs/sessions/261116-onboarding-144/probe/tcc-probe.zsh reset
# 在系统设置里按该格打开/关闭 aru-node、agent-desktop 的辅助功能与屏幕录制
zsh docs/sessions/261116-onboarding-144/probe/tcc-probe.zsh check
```

reset 之后两项都应是关。打开某一项时，点的是系统设置里的勾选，不要只点过弹窗。

| 编号 | aru-node 辅助功能 | aru-node 屏幕录制 | agent-desktop 辅助功能 | agent-desktop 屏幕录制 |
|---|---|---|---|---|
| A | 关 | 关 | 关 | 关 |
| B | 开 | 开 | 关 | 关 |
| C | 关 | 关 | 开 | 开 |
| D | 开 | 开 | 开 | 开 |

B 是「只授权 aru-node」；C 是「只授权 agent-desktop」；A 都不授权；D 都授权。每一格的辅助功能与屏幕录制绑在同一主体上一起开/关，避免 16 格爆炸；若某一格 doctor 失败且想拆开「缺的是辅助功能还是屏幕录制」，在该格内再加一次只开其中一项的补充 check，仍经 LaunchAgent。

### 结果表

| 编号 | interactive_session | doctor_ok | doctor_permission | window_count | ax_nonempty | png_not_monochrome | 结论（谁必须授权） |
|---|---|---|---|---|---|---|---|
| A |  |  |  |  |  |  |  |
| B |  |  |  |  |  |  |  |
| C |  |  |  |  |  |  |  |
| D |  |  |  |  |  |  |  |

判读：`doctor_ok=true` 且 `ax_nonempty=true` 且 `png_not_monochrome=true` 才算这一格「桌面可用」。窗口数为 0 且 `interactive_session=false` 是 SSH/非 Aqua，整次作废重做。

预期（验证前不要当事实）：A 不可用。D 可用。B/C 用来回答「是不是两个主体都必须授权」。

## 3. 授权保持

前提：第 2 节已经得到「桌面可用」的那一格（通常是 D），**不要**再 reset。

### 3.1 替换二进制（模拟升级）

同一自签名身份下换掉文件内容并重新签名，不删钥匙串、不重新 setup：

```sh
# <new-aru> 与 <new-desktop> 换成新构建的两个文件，内容必须与当前安装不同
zsh packaging/macos/aru-signing.zsh install "<new-aru>" "<new-desktop>"
export PROBE_COMBO=upgrade
zsh docs/sessions/261116-onboarding-144/probe/tcc-probe.zsh check
```

系统设置里原先勾上的项应仍在。记录：是否弹出新的授权框、check 是否仍可用。

| 项 | 结果 |
|---|---|
| 是否重新弹出辅助功能 / 屏幕录制 |  |
| doctor_ok / ax_nonempty / png_not_monochrome |  |
| 授权是否保持 |  |

### 3.2 重启节点

```sh
launchctl kickstart -k "gui/$(id -u)/com.zlxlabs.aru-node"
export PROBE_COMBO=restart
zsh docs/sessions/261116-onboarding-144/probe/tcc-probe.zsh check
```

| 项 | 结果 |
|---|---|
| doctor_ok / ax_nonempty / png_not_monochrome |  |
| 授权是否保持 |  |

### 3.3 注销再登录

注销当前用户（不是重启也可以），重新登录桌面后不要改系统设置，再 check。

| 项 | 结果 |
|---|---|
| doctor_ok / ax_nonempty / png_not_monochrome |  |
| 授权是否保持 |  |

## 4. curl 下载是否带隔离属性

`RELEASE_URL` 指向 GitHub Release 的 darwin 单文件，不要用浏览器下载。

```sh
export RELEASE_URL="<release-asset-url>"
export PROBE_COMBO=quarantine
zsh docs/sessions/261116-onboarding-144/probe/tcc-probe.zsh quarantine
```

读 `$ARU_PROBE_DIR/quarantine.json`：`quarantine_xattr`（是否带 `com.apple.quarantine`）、`version_ran`（`version` 子命令是否 exit 0）、`version_exit`。

| 项 | 结果 |
|---|---|
| quarantine_xattr |  |
| version_ran |  |
| 是否出现 Gatekeeper 拦截（不能执行 / 被杀 / 弹窗） |  |

## 附录 A：两个主体无法在系统设置里分开时

若辅助功能 / 屏幕录制列表里看不到两项独立条目，四组合测不到「只授权其中一个」。不要为了填表去勾一个不存在的名字。

改测：

1. 记录 `result.json` 里的 `aru_cs_identifier` 与 `desktop_cs_identifier`（应分别是 `com.zlxlabs.aru` 与 `com.zlxlabs.aru.agent-desktop`）。
2. 只对**列表里实际出现的那一项**做「关 / 开辅助功能」「关 / 开屏幕录制」两权限组合（最多 4 格，不是两个二进制的 4 格）。
3. 对照两条 LaunchAgent 路径：`aru node doctor`（父进程 `aru-node` 再拉起 `agent-desktop`）对比直接 exec `agent-desktop list-windows`。若两条路径在同一权限格里一个成功一个失败，说明子进程仍是独立 TCC 检查，部署文档应写清要授权的是哪一个可执行文件；若永远同成同败，授权对象按列表里那一项写即可。

把对照结果记在下面，作为第 1 条「待验证前提」的答案。

| 路径 | 权限格 | doctor 或 list-windows 是否可用 | ax_nonempty | png_not_monochrome |
|---|---|---|---|---|
| LaunchAgent exec aru-node doctor |  |  |  |  |
| LaunchAgent exec agent-desktop |  |  |  |  |
