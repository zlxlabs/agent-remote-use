# 部署文档出入（Darwin 节点新装，macOS 27.2.1 arm64）

对照 `docs/deploy.zh-CN.md` 的「Mac 节点」「cua-driver 桌面后端 / Mac」「ego 浏览器配置」「WebBridge 配置」。卡 E2 正在改部署文档，本文件只记实测出入与建议，不改 `docs/deploy*.md`。

## 1. Mac 节点：`aru-signing.zsh setup` 的证书扩展不够，macOS 27 上 codesign 找不到身份

- **原文所在**：`docs/deploy.zh-CN.md`「Mac 节点」；Release 附件 `aru-signing.zsh` 的 `openssl.cnf` 只写 `extendedKeyUsage=critical,codeSigning`。
- **实测**：按脚本生成的自签证书没有 `basicConstraints CA:FALSE`、也没有 `keyUsage digitalSignature`。`security find-identity -p codesigning -v` 仍打印 `1 valid identities found`，但附带 `Invalid Key Usage for policy`；随后 `codesign --sign <hash>` 报 `no identity found`。现役已跑通的 Darwin 节点证书含上述两项扩展，同一 `find-identity` 无 Key Usage 警告。
- **建议**：把 `aru-signing.zsh` 的 `[ext]` 改成与现役证书一致：

  ```
  basicConstraints=critical,CA:FALSE
  keyUsage=critical,digitalSignature
  extendedKeyUsage=critical,codeSigning
  ```

  并收紧 `identity_valid`：不能只 grep `N valid identities found`，命中 `Invalid Key Usage` 应视为未就绪，继续走 `add-trusted-cert`。

## 2. Mac 节点：SSH 会话无法完成 `add-trusted-cert`

- **原文所在**：「Mac 节点」写 `zsh aru-signing.zsh setup`，注释「弹系统确认框，把证书信任为 codeSign」，未写必须在 Aqua 桌面会话执行。
- **实测**：SSH 下 `security add-trusted-cert -r trustRoot -p codeSign` 立即失败：`The authorization was denied since no user interaction was possible`。`osascript ... with administrator privileges` 同样立刻 `-60007`（管理员用户名或密码不正确）。在登录桌面用 `open *.command` 让 Terminal.app 跑同一条命令后，信任/codesign 才走得通。
- **建议**：写明 setup / `add-trusted-cert` 必须在用户登录的图形会话执行（开 `.command` 或本机 Terminal）；SSH 只能传文件、不能替用户点授权框。

## 3. Mac 节点：`request` 两轮在 LaunchAgent 链路下可用；SSH `node doctor` 仍报缺权限

- **原文所在**：「Mac 节点」已写不要从终端调 `request-permissions`、SSH 下检查不算、授权对象是 `aru-node` 与 `agent-desktop`。
- **实测**：与原文一致。`aru-signing.zsh request` 经一次性 LaunchAgent 跑，第一轮辅助功能 granted、第二轮屏幕录制 granted。SSH 下 `aru node doctor` 仍是 `interactive_session=false` / `permission_missing`。以租约截图成功为准（见本卡验收）。
- **建议**：无需改条文。可补一句 macOS 27 的系统设置路径仍是「隐私与安全性 → 辅助功能 / 屏幕录制」，未见新入口。

## 4. cua-driver 桌面后端 / Mac：SSH 里 `permissions status` 在 grant 完成前报 unknown

- **原文所在**：「cua-driver 桌面后端（可选）> Mac」：`cua-driver permissions grant` 后在系统设置里打开辅助功能与屏幕录制，再用 `permissions status` 确认。
- **实测**：包内布局与原文一致（`CuaDriver.app/Contents/MacOS/cua-driver`）。`ditto` 到 `/Applications` 无需 sudo。SSH 下 `permissions status` 在 grant 完成前一直是 Accessibility/Screen Recording `unknown`（守护进程在听，但不报 TCC）。在桌面会话跑 `permissions grant` 后两项 granted，并多出 Direct Capture 同意（系统可能再弹一次「直接访问屏幕」）。`hdiutil`/`tar` 步骤可用；`codesign --verify` 通过。
- **建议**：写明 `permissions grant` / `permissions status` 要在登录桌面会话执行；补 Direct Capture 这一下。SSH 的 unknown 不能当「未授权」也不能当「已授权」。

## 5. cua 在 TCC 未就绪时调用会把整台设备桌面隔离开

- **原文所在**：「排障」写资源隔离后用 `aru admin device clear`；反例 26 说浏览器隔离时桌面也可能暂不可申请。
- **实测**：对 `desktop:cua` 在 CuaDriver TCC 未就绪时 `list_windows` 返回 `TOOL_UNAVAILABLE`（上游 exit 75）。归还后 `desktop:cua` 进入 `reclaim_failed` 隔离，之后 `--desktop`（`desktop:agent-desktop`）也报 `DEVICE_UNAVAILABLE`。Agent 令牌 `admin device clear` 得 `UNAUTHORIZED: token kind not allowed`，需管理员令牌；隔离清理在拿掉 `cua.json` 并重启节点后才结束。
- **建议**：Mac 小节写「CuaDriver 两项权限都 granted 之前不要对 `desktop:cua` 发动作」；排障补「单资源 `reclaim_failed` 会挡住同设备其它桌面资源，clear 要管理员令牌」。

## 6. ego 浏览器配置：官方 DMG 可静默装到 /Applications；引导不是硬前置

- **原文所在**：「ego 浏览器配置」要完整 `ego/template/`（复制时注意符号链接）、`ego-profiles.json` 的 `app`/`cli` 绝对路径与 slots；获取途径 ego-lite 仓库。
- **实测**：skill 的 `scripts/install.sh` 里 Apple Silicon DMG URL 与仓库 README 徽章 URL 不是同一文件名；本次按 install.sh 下载，安装后 CFBundleShortVersionString `0.6.3.14`，与现役 Darwin 节点一致。`hdiutil attach -nobrowse -readonly` 在 macOS 27 打印 deprecated、建议 `diskutil image attach`。卷名带空格（`ego lite`），用 `awk '{print $NF}'` 解析 mount point 会截断。从包内 `Helpers/ego-browser` 建 `~/.local/bin/ego-browser` 软链、拷入完整 template、写好 profiles 后，节点能登记 slots，无需再做 GUI 引导即可 `run_script` 打开 `about:blank`。macOS 自带 rsync 不支持 `--info=stats2`，用 `rsync -a` 即可保留符号链接。
- **建议**：写死以 skill `install.sh` 的 URL/版本为准；mount 用 `hdiutil info`/`/Volumes` 找 `.app`，不要 awk 最后一列；说明 template + helper 软链齐了就可以接节点，GUI 引导不是登记资源的前提。

## 7. WebBridge 配置：本机有 Chrome、无 kimi-webbridge 守护进程则跳过

- **原文所在**：「WebBridge 配置」要求本机守护进程绝对路径，且不要复用用户正在用的 Chrome profile。
- **实测**：Chrome 已装（157），没有 `kimi-webbridge` 可执行文件，未写 `webbridge.json`、未新建 Chrome profile。
- **建议**：无需改条文。安装清单可加一句「缺守护进程就不要配 webbridge.json」。

## 8. LaunchAgent `ARU_ALLOW_EXEC`

- **原文所在**：「Mac 节点」末尾：若要执行命令，在 plist `EnvironmentVariables` 增加 `ARU_ALLOW_EXEC=1`。
- **实测**：Release 附件 plist 模板没有这一项，需手工加。加上后 `aru exec` 须在同一租约同时持有桌面资源与 `exec`（只 `--desktop` 会 `BAD_REQUEST: resource does not match lease`）。
- **建议**：模板直接带可选 `ARU_ALLOW_EXEC`；exec 示例写成 `--desktop --resource exec`。
