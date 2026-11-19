# agentdevice 手工验收清单（iOS 模拟器 / 安卓模拟器 / 安卓真手机）

部署完成后（见 [deploy](deploy.zh-CN.md) 的「agentdevice（iOS 模拟器 / 安卓模拟器 / 安卓真手机，可选）」），按本清单在真实链路上验收：真实 `aru` CLI → 网关 → Mac 节点（LaunchAgent）→ agent-device 0.21.37 → iOS 模拟器 / 安卓模拟器 / 安卓真机。验收只走 aru CLI 与 `aru exec`，不走 SSH（例外：写配置、节点重启与节点离线时的配置回退）。每条记录：命令、返回码/错误码、计数、SHA256、体积；不要把屏幕或页面内容写进任何报告或文档。

约定：`<mac-node>` 是 Mac 节点设备名；`<UDID>` 是专用 iOS 模拟器的 UDID；`<EMU_SERIAL>` / `<SERIAL>` 是安卓模拟器 / 真机 serial；`$LEASE` 是当前租约 ID。准备：`export ARU_GATEWAY=... ARU_TOKEN=...`（令牌须含 `<mac-node>:ios-sim`、`<mac-node>:android-emu`、`<mac-node>:android-phone`、桌面类资源与 `exec`）。从 rc.12 迁过来时把白名单里的 `<mac-node>:agentdevice` 换成具体资源名。`press` 换屏后必须重新 `snapshot` 再取 ref，不要写 `~s` 代数。

## 5. 验收路径：申请 → open → snapshot → press → fill → screenshot → release

```sh
aru lease acquire --device <mac-node> --resource ios-sim --ttl 15m   # 取 lease_id 存入 $LEASE
aru call --lease "$LEASE" --resource ios-sim --tool open \
  --params '{"bundle_id":"com.apple.MobileAddressBook"}'
# 判据：status ok；data.session 是节点注入的 aru-<租约ID>；data.device 是专用模拟器名

aru call --lease "$LEASE" --resource ios-sim --tool snapshot --params '{}'
# 判据：status ok；记下元素计数（data.nodes 长度）与 refsGeneration；ref 只在本租约最新 snapshot 内有效

aru call --lease "$LEASE" --resource ios-sim --tool press --params '{"ref":"@e<N>"}'
# @e<N> 取自本租约最新 snapshot 的一个按钮；判据：status ok，settle.settled true

aru call --lease "$LEASE" --resource ios-sim --tool snapshot --params '{}'
# 判据：mutation 后新 frame；取一个文本输入字段 ref

aru call --lease "$LEASE" --resource ios-sim --tool fill \
  --params '{"ref":"@e<M>","text":"aru-acceptance"}'
# 判据：status ok，message 形如 Filled N chars

aru call --lease "$LEASE" --resource ios-sim --tool screenshot --params '{}'
# 判据：status ok；data.path 是 aru-file:<id>；尺寸与模拟器逻辑分辨率一致

aru file get <文件ID> --out /tmp/aru-shot.png
shasum -a 256 /tmp/aru-shot.png   # 与 file get 返回的 sha256 一致；文件非空；PNG 不提交仓库

aru lease release --lease "$LEASE"
# 判据：返回 reclaim_pending；随后 aru status 无该资源的 quarantined 行（回收成功、资源回 available）
```

回收后核验 claim 两视图（借一个含 `desktop:agent-desktop,exec` 的租约跑；exec 需同租约持有桌面资源）：

```sh
aru lease acquire --device <mac-node> --resource desktop:agent-desktop,exec --ttl 10m
aru exec --lease <上面的租约> -- /bin/zsh -c '
  cd "$HOME/.aru-agentdevice/node_modules/agent-device"
  export AGENT_DEVICE_NO_UPDATE_NOTIFIER=1 CI=1 \
    AGENT_DEVICE_HOME="$HOME/.aru-agentdevice/state" AGENT_DEVICE_CLAIMS_DIR="$HOME/.aru-agentdevice/claims"
  ./bin/agent-device.mjs device status --udid <UDID> --json
  ./bin/agent-device.mjs device status --stale --udid <UDID> --json'
# 判据：两视图均无 owner.session 为 aru-<已释放租约ID> 的 claim；默认视图 claims:[] 且 hiddenStaleClaims:0
aru lease release --lease <上面的租约>
```

## 6. 隔离路径：本 session claim 残留 → quarantined → clear 恢复

本节复现使用 `ios-sim`：它没有无 App 接管录制，claim 残留仍应隔离。`android-phone` 在首次 plain close 后两个视图仍见本 session claim 时会按 0.21.37 真机录制尝试一次同 session 无 App `open`、plain close 和复核；接管成功则不隔离，接管失败或复核仍残留才隔离。`android-emu` 同样没有接管录制，保持残留即隔离。

杀 daemon 制造 stale claim 在 agent-device 0.21.37 上**不可复现隔离**：release 时节点的 close 是死 daemon 后第一条 CLI，上游 acquire-reconcile 会把 owner-process-dead 的 claim 直接删除，回收成功、资源不隔离（与录制 50→52 的形状不一致，推测录制时 runner 进程仍存活导致 reconcile 被保留）。可复现的方法是制造 owner-process-reused 形状的 claim（真实 claim 打底只改 ownerPid）：

```sh
aru lease acquire --device <mac-node> --resource ios-sim,exec,desktop:agent-desktop --ttl 20m
aru call --lease "$LEASE" --resource ios-sim --tool open --params '{"bundle_id":"com.apple.MobileAddressBook"}'

aru exec --lease "$LEASE" -- /bin/zsh -c '
  pgrep -f "internal/daemon.js" | head -1 | xargs kill -9; sleep 1
  # 真实 claim 打底，把 ownerPid 改成一个活进程（如 1），ownerStartTime 保持死 daemon 的值：
  python3 - <<PYEOF
import json, os, glob
f = glob.glob(os.path.expanduser("~/.aru-agentdevice/claims/*.json"))
assert len(f) == 1
c = json.load(open(f[0]))
c["ownerPid"] = 1
open(f[0], "w").write(json.dumps(c) + "\n")
PYEOF
  cd "$HOME/.aru-agentdevice/node_modules/agent-device"
  export AGENT_DEVICE_NO_UPDATE_NOTIFIER=1 CI=1 \
    AGENT_DEVICE_HOME="$HOME/.aru-agentdevice/state" AGENT_DEVICE_CLAIMS_DIR="$HOME/.aru-agentdevice/claims"
  ./bin/agent-device.mjs device status --stale --udid <UDID> --json'
# 判据：stale 视图恰一条 claim，classification owner-process-reused，owner.session 是 aru-<本租约ID>

aru lease release --lease "$LEASE"
# 判据：aru status 中该资源 state=quarantined，reason=reclaim_failed，
# detail 含字面量 agentdevice-cleanup-claim-remains（节点 adapter/agentdevice 的回收守卫）
```

恢复（管理员权限）：先删残留 claim 文件再 clear——不删的话 clear 会重跑清理、再次遇到同一残留而失败：

```sh
# 在设备上（SSH 或本机）：
rm "$HOME/.aru-agentdevice/claims/"*.json
# 管理终端（admin 令牌）：
aru admin device clear --name <mac-node>   # 返回 pending 属异步，稍后再查
aru status    # 判据：无 quarantined 行；ios-sim 可再次申请
```

## 7. 待验证前提：mutation（press）在途被杀

用设备侧后台轮询在 press 的 CLI 子进程出现的瞬间杀掉它（不杀 daemon）。先 open 并 snapshot 拿一个可点的 ref 与基线元素计数：

```sh
aru call --lease "$LEASE" --resource ios-sim --tool snapshot --params '{}'   # 基线计数
aru exec --lease "$LEASE" -- /bin/zsh -c 'nohup zsh -c "
  for i in {1..400}; do p=\$(pgrep -f \"\\.aru-agentdevice/node_modules/.bin/agent-device press\" | head -1);
  if [ -n \"\$p\" ]; then kill -9 \$p && echo \"killed \$p\" > /tmp/presskill.log && exit 0; fi; sleep 0.05; done
  echo no-cli-found > /tmp/presskill.log" >/dev/null 2>&1 & echo watcher-started'

aru call --lease "$LEASE" --resource ios-sim --tool press --params '{"ref":"@e<N>"}'
# 判据 1：error RESULT_UNKNOWN（节点对被杀子进程的固定映射，至多一次语义，不重试）
# 注意 pgrep 模式按实际 bin 路径写：配置里的 bin 是 .bin/agent-device（symlink），argv[0] 就是它

aru call --lease "$LEASE" --resource ios-sim --tool snapshot --params '{}'
# 判据 2：元素计数与基线一致；隔 10 秒再 snapshot 一次仍一致（无晚到界面变化）
# 「客户端失败 ≠ 原生输入未发生」仍成立，本判据只记观察结果

aru lease release --lease "$LEASE"
# 判据 3：release 后回收成功（无 quarantined 行）；随后按第 5 节方法核验两视图无残留
```

## 8. 上游固定路径体积

在无 agentdevice 租约时（exec 租约即可）记录一次：

```sh
aru exec --lease <租约> -- /bin/zsh -c 'du -sk "$HOME/.agent-device/apple-runner" \
  "$HOME/.agent-device/logs" "$HOME/.agent-device/snapshot-source" \
  "$HOME/.aru-agentdevice/state" "$HOME/.aru-agentdevice/claims"'
```

## 本次验收结果（2026-11-16，agent-device 0.21.37，节点 rc.12）

| 项 | 结果 |
|---|---|
| 5. open/snapshot/press/fill/screenshot | 全部通过；snapshot 基线 32 元素、表单 74 元素；fill 12 字符；截图 393×852 PNG、44496 字节、SHA256 双侧一致 |
| 5. release 后回收 | 通过：无 quarantined 行；两视图 claims 0/空、hiddenStaleClaims 0 |
| 6. 杀 daemon → release | 不复现隔离（close 的 reconcile 删除 owner-process-dead claim，两视图空，回收成功）——与卡面预期不符，已按实测记录 |
| 6. owner-process-reused claim → release | 通过：quarantined，detail 含 `agentdevice-cleanup-claim-remains`（stale=true 视图仍见本 session claim） |
| 6. clear 恢复 | 通过：删残留 claim 文件 + `aru admin device clear`（pending → 完成）后资源回 available |
| 7. press 在途被杀 | 通过：RESULT_UNKNOWN（rc=-1）；71=71=71 三次 snapshot 计数一致，无晚到界面变化；release 后回收成功 |
| 8. 体积 | `~/.agent-device`：apple-runner 8512 KB、logs 48 KB、snapshot-source 120 KB；state_dir 124 KB、claims_dir 0 KB |

另两项部署前探测：节点 `aru-node version` = rc.12；Xcode/iOS runtime/Node 就绪（Xcode 27.2、iOS runtime 1 个、Node v22.23.5）。

## 安卓模拟器验收路径

```sh
aru lease acquire --device <mac-node> --resource android-emu --ttl 15m
aru call --lease "$LEASE" --resource android-emu --tool open \
  --params '{"bundle_id":"com.android.settings"}'
# 判据：status SUCCEEDED；data.platform=android；data.session 前缀 aru-

aru call --lease "$LEASE" --resource android-emu --tool snapshot --params '{}'
# 判据：status SUCCEEDED；记下 nodes 长度与 refsGeneration

# 从最新 snapshot 取一行导航项（有 label 的 text，点其 hittable 父节点）。
# 只点进入子页面的导航项，不点清除/删除/开关/确认。
aru call --lease "$LEASE" --resource android-emu --tool press --params '{"ref":"@e<N>"}'
# 判据：status SUCCEEDED，settle.settled true

aru call --lease "$LEASE" --resource android-emu --tool snapshot --params '{}'
# 判据：换屏后新 frame；取一个 text ref

aru call --lease "$LEASE" --resource android-emu --tool get --params '{"ref":"@e<M>"}'
# 判据：status SUCCEEDED；记下 text 长度，不抄文本

aru call --lease "$LEASE" --resource android-emu --tool screenshot --params '{}'
aru file get <文件ID> --out /tmp/aru-emu-shot.png
shasum -a 256 /tmp/aru-emu-shot.png
# 判据：PNG 非空；file get 的 sha256 与本地一致；不提交 PNG

aru lease release --lease "$LEASE"
# 判据：reclaim_pending；随后 aru status 无 android-emu quarantined 行
```

回收后核验 claim 两视图（安卓带 `--serial <EMU_SERIAL>`，不带 `--state-dir` / `--daemon-transport`）：

```sh
aru lease acquire --device <mac-node> --resource desktop:cua,exec --ttl 10m
aru exec --lease <上面的租约> -- /bin/zsh -c '
  cd "$HOME/.aru-agentdevice/node_modules/agent-device"
  export AGENT_DEVICE_NO_UPDATE_NOTIFIER=1 CI=1 \
    AGENT_DEVICE_HOME="$HOME/.aru-agentdevice/state" AGENT_DEVICE_CLAIMS_DIR="$HOME/.aru-agentdevice/claims"
  ./bin/agent-device.mjs device status --serial <EMU_SERIAL> --json
  ./bin/agent-device.mjs device status --stale --serial <EMU_SERIAL> --json'
# 判据：两视图均无 owner.session 为 aru-<已释放租约ID> 的 claim；live 视图 claims:[] 且 hiddenStaleClaims:0
aru lease release --lease <上面的租约>
```

## 安卓真手机验收路径

前台允许桌面（launcher）或常驻 `app.resound`。`dumpsys window` 读 `mCurrentFocus`：二者都不是则视为可能有人在用，停下且不发按键、不 `open`。不在真机做 fill。

```sh
aru lease acquire --device <mac-node> --resource android-phone --ttl 15m
aru call --lease "$LEASE" --resource android-phone --tool open \
  --params '{"bundle_id":"com.android.settings"}'

aru call --lease "$LEASE" --resource android-phone --tool snapshot --params '{}'
# press「我的设备」类导航项：只点进入子页面的导航项，不点清除/删除/开关/确认；
# press 前核对 snapshot 中目标 label。点有 label 的文本 ref，不要点无 label 的父布局
# （父布局 LinearLayout 会 TOOL_UNAVAILABLE / Touch injection was refused）。
aru call --lease "$LEASE" --resource android-phone --tool press --params '{"ref":"@e<N>"}'

aru call --lease "$LEASE" --resource android-phone --tool snapshot --params '{}'
aru call --lease "$LEASE" --resource android-phone --tool get --params '{"ref":"@e<M>"}'
aru call --lease "$LEASE" --resource android-phone --tool screenshot --params '{}'
aru file get <文件ID> --out /tmp/aru-phone-shot.png
shasum -a 256 /tmp/aru-phone-shot.png   # 只核 SHA256 与大小；不提交 PNG

aru lease release --lease "$LEASE"
```

回收后核验同安卓模拟器段，把 `--serial` 换成 `<SERIAL>`。

## 防错位（android-emu）

界面被 `adb` 改过之后，适配器必须在下发 press 前重新 snapshot；旧 ref 应被拒绝，屏幕上不能落点。

```sh
aru lease acquire --device <mac-node> --resource desktop:cua,exec,android-emu --ttl 15m
aru call --lease "$LEASE" --resource android-emu --tool open \
  --params '{"bundle_id":"com.android.settings"}'
aru call --lease "$LEASE" --resource android-emu --tool snapshot --params '{}'
# 记下一个当时可见的导航行 ref（@e<N>）及其 ident / y，不要把 label 写入文档

aru exec --lease "$LEASE" -- adb -s <EMU_SERIAL> shell input swipe 540 1600 540 400 400
# 不要在 swipe 与 press 之间再 snapshot（那会推进代数、掩盖本测）

aru call --lease "$LEASE" --resource android-emu --tool press --params '{"ref":"@e<N>"}'
# 判据：FAILED，错误码 STALE，消息含「界面已变化」

aru call --lease "$LEASE" --resource android-emu --tool snapshot --params '{}'
# 判据：仍在 com.android.settings；与滚动后的列表一致（未因 press 进入子页）
aru lease release --lease "$LEASE"
```

## 白名单（android-phone）

前台规则同「安卓真手机验收路径」。`allowed_apps: ["*"]` 时合法但不存在的包名应落到上游「App 不存在」；非法包名由适配器拒绝。失败的 `open` 仍可能留下本 daemon 的 live claim。release 清理先 plain close 并核验两个视图；若 claim 仍在，会按 agent-device 0.21.37 真机录制用同 session 无 App `open` 接管，再 plain close、复核两个视图。接管失败（例如另一 daemon 已持有设备）或复核仍残留时资源仍会 quarantined，互斥可能挡住 `desktop:cua,exec`；此时按第 6 节先清理 claim 再 `aru admin device clear`。ios-sim 与 android-emu 没有无 App 接管录制，残留时仍直接隔离。

```sh
aru lease acquire --device <mac-node> --resource android-phone --ttl 10m
aru call --lease "$LEASE" --resource android-phone --tool open \
  --params '{"bundle_id":"com.example.nonexistent"}'
# 判据：记录上游错误（App 不存在一类），不是适配器白名单拒绝

aru call --lease "$LEASE" --resource android-phone --tool open \
  --params '{"bundle_id":"not-a-bundle"}'
# 判据：BAD_REQUEST（包名正则）
aru lease release --lease "$LEASE"
```

## 本次验收结果（2026-11-16，卡 E2，agent-device 0.21.37，节点 rc.13）

| 项 | 结果 |
|---|---|
| 前置 | 通过：节点 `aru 0.1.0-rc.13 protocol 4`；AVD `aru-android-emu` 存在；adb 恰 1 台真机 `device`；helper `versionName=0.21.37`；`persist.security.adbinput=1` |
| ios-sim open/snapshot/press/snapshot/fill/screenshot | 通过。open Contacts SUCCEEDED；snapshot 基线 71 元素 gen 417090；press `@e70` settled；中途 Alert 6 元素，dismiss `@e3` 后 88 元素 gen 417102；fill `@e11` Filled 14 chars；截图 393×852 PNG、46183 字节、SHA256 `8429fce0cb33da6425997ea69daaba437491a9d82ec4523c1f84ceb5d6690e08` 双侧一致 |
| ios-sim release / 两视图 | 通过：无 quarantined；live claims 0、hiddenStaleClaims 0；stale claims 0 |
| android-emu open/snapshot/press/snapshot/get/screenshot | 通过。open settings SUCCEEDED；snapshot 34 元素 gen 237880；press 导航行 `@e9`（Storage）settled；换屏后 27 元素 gen 237888；get `@e4` text_len=11 无 warning；截图 1080×2400 PNG、126883 字节、SHA256 `5d4b0c956d3713c6ddc0f784f798e937208e2e8b0af46f133e9fc0a60c540bba` 双侧一致 |
| android-emu release / 两视图 | 通过：无 quarantined；live claims 0、hiddenStaleClaims 0；stale claims 0 |
| 防错位（swipe 后旧 ref press） | 通过：`BAD_REQUEST: 界面已变化，请重新 snapshot`；随后 snapshot 仍 `com.android.settings`（27→35 元素，common ident 4 个中 3 个 y 已变），无子页导航 |
| android-phone 验收 / 白名单 | E2 跳过（前台当时非桌面）；E3 已按常驻 `app.resound` 可测补完，见下节 |
| 模拟器 LaunchAgent | 保留：`com.zlxlabs.aru-android-emu` running |

真机前台检查（E2：`mCurrentFocus` 包名，当时规则非桌面则不操作）：

| 次序 | 时间（UTC+8） | 包名 | 是否桌面 |
|---|---|---|---|
| 1 | 2026-11-16T17:12 | `app.resound` | 否 |
| 2 | 2026-11-16T17:20 | `app.resound` | 否 |
| 3 | 2026-11-16T17:28 | `app.resound` | 否 |
| 4 | 2026-11-16T17:42 | `app.resound` | 否 |
| 5 | 2026-11-16T18:11 | `app.resound` | 否 |

## 本次验收结果（2026-11-16，卡 E3，agent-device 0.21.37，节点 rc.13）

| 项 | 结果 |
|---|---|
| 前置 | 通过：前台 `app.resound/app.resound.MainActivity`（常驻，按锁定决策可测）；IME `com.bytedance.android.doubaoime/.ImeService`；adb 恰 1 台真机 `device`（另 1 台模拟器 `device`） |
| android-phone open/snapshot/press/snapshot/get/screenshot | 通过。open settings SUCCEEDED；snapshot 32 元素 gen 888300；press 无 label 父布局 `@e7` 失败 `TOOL_UNAVAILABLE: agent-device COMMAND_FAILED: Touch injection was refused`；press 导航项文本 `@e8` SUCCEEDED、`settle.settled=true`、gen 888306；换屏后 snapshot 25 元素 gen 888307；get `@e4` text_len=4 无 warning；截图 1200×2670 PNG、1820539 字节、SHA256 `775e6f30d93899764be51e9e0be74ee4bc82d845abb73a1f3b494ac9f6ee933e` 双侧一致 |
| s2 release | 通过：`reclaim_pending`；随后无 quarantined 行 |
| 防错位（swipe 后旧 ref press） | 通过：`BAD_REQUEST: 界面已变化，请重新 snapshot`；随后 snapshot 仍 `com.android.settings`（32→32 元素，gen 299156→299158，unique ident common 2 个中 1 个 y 已变），无子页导航 |
| s3 release | 通过：`reclaim_pending`；随后无 quarantined 行 |
| 白名单 open `com.example.nonexistent` | 通过（上游）：status FAILED，`TOOL_UNAVAILABLE: agent-device APP_NOT_INSTALLED: No package found matching "com.example.nonexistent"`（非白名单 BAD_REQUEST） |
| 白名单 open `not-a-bundle` | 通过：status FAILED，`BAD_REQUEST: parameter bundle_id must be a reverse-DNS bundle id like com.apple.MobileAddressBook` |
| s4 release / 两视图 | 失败后已恢复：release 后 `android-phone` `quarantined`，`reason=reclaim_failed`，detail 含 `agentdevice-cleanup-claim-remains`；live 视图 1 条 claim（`classification=live`，session `aru-<s4-lease>`），stale 视图 0、`hiddenStaleClaims=0`。互斥挡住 `desktop:cua,exec`。SSH 删 claim 文件后两视图空；`aru admin device clear --name <mac-node>` pending 后无 quarantined。随后 exec：live claims 0 / `hiddenStaleClaims=0`；stale claims 0 |
| 还原 | 通过：`am force-stop com.android.settings` 后 `am start -n app.resound/app.resound.MainActivity`；回读包名与组件与开工一致；IME 与开工一致。全部租约已释放 |

## 升级上游 / 重录 testdata 清单

升级 agent-device 并重录 testdata 时补录以下两种形状：

- daemon 被杀后，`close` 触发上游 reconcile 删除 stale claim 的路径。
- `owner-process-reused` 视图形状。

录制 `50*→52/53` 的形状依赖时序：runner / execution host 存活时，上游 reconcile 会保留 claim。真机复现隔离时，按第 6 节的 `owner-process-reused` 方式制造该视图形状。

评估是否使用 `owner-process-reused` fixture 增加一条回收隔离测试。

出处：Refs #131。
