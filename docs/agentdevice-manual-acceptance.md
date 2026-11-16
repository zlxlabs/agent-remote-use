# agentdevice 手工验收清单（iOS 模拟器资源）

部署完成后（见 [deploy](deploy.zh-CN.md) 的「agentdevice（iOS 模拟器，可选）」），按本清单在真实链路上验收：真实 `aru` CLI → 网关 → Mac 节点（LaunchAgent）→ agent-device 0.21.37 → iOS 模拟器。验收只走 aru CLI 与 `aru exec`，不走 SSH（例外：节点离线时的配置回退）。每条记录：命令、返回码/错误码、计数、SHA256、体积；不要把模拟器画面内容写进任何报告或文档。

约定：`<mac-node>` 是 Mac 节点设备名；`<UDID>` 是专用模拟器的 UDID；`$LEASE` 是当前租约 ID。准备：`export ARU_GATEWAY=... ARU_TOKEN=...`（令牌须含 `<mac-node>:ios-sim`、`<mac-node>:desktop:agent-desktop`、`<mac-node>:exec` 与 exec 能力）。从 rc.12 迁过来时把白名单里的 `<mac-node>:agentdevice` 换成 `<mac-node>:ios-sim`。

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
