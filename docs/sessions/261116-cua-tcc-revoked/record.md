# cua TCC 撮销录制（#147 证据）

设备：一台 Mac 测试节点（macOS 27.2.1 arm64，cua-driver 0.41.2，节点 LaunchAgent）。录制
经一次性 LaunchAgent 在登录桌面会话执行；SSH 下 `permissions status` 只报
unknown（deploy-deltas 第 4 条），不入库。本文不写主机名、用户名、home
绝对路径；引用的字节已把用户 home 路径前缀替换为 `<home>/`。

## 结论

1. **回收失败发生在 adapter cleanup（`CleanupSession` → `end_session`）**，
   不是健康检查。证据见「回收失败证据」。
2. **`permissions status` 不能作为屏幕录制授权的可靠探针**。辅助功能一项
   实时准确；屏幕录制一项依赖 daemon 存活与刷新，有窗口期滞后；daemon
   消失后两行都变 unknown，与「读不到」无法区分。
3. **#147 现场的上游 exit 75 形状未录到**：撤销屏幕录制（或设备重启）后
   daemon 消失，`call` 动作的失败形状变成 daemon-not-running（rc 1）。
   存活但 TCC 被拒的形状随进程消失不可复现，未入库。

## 三态字节（`permissions status`，均在桌面会话录制）

granted（授权，daemon 活）——退出码 0：

    Accessibility:    ✅ granted
    Screen Recording: ✅ granted
    Direct Capture:     ✅ previously verified (permissions_grant, 2026-11-16T09:44:35Z, com.trycua.driver)
      ℹ️  historical observation; this read-only status did not run a live probe.
    Source: driver-daemon

denied/not granted（已撤销，daemon 活；`permissions_status_denied`）——
退出码仍 0。注意 Screen Recording 行与之后的系统设置截图（两项均关）
不一致，该时刻之后 daemon 消失：

    Accessibility:    ❌ not granted
    Screen Recording: ✅ granted
    Direct Capture:     ✅ previously verified (permissions_grant, 2026-11-16T09:44:35Z, com.trycua.driver)
      ℹ️  historical observation; this read-only status did not run a live probe.
    Source: driver-daemon
      → To grant for the driver, run: cua-driver permissions grant

unknown（daemon 消失；与 SSH 下同形）——退出码 0：

    Accessibility:    ❓ unknown
    Screen Recording: ❓ unknown
    No CuaDriver daemon is running under the driver's own identity (com.trycua.driver), so its real TCC status can't be read from this process. Run `cua-driver permissions grant` to grant + verify and start the daemon, then re-run this command.

## 时间线（当日，轮询每 60s）

- 20:05 基线四条：status 两项 granted；`--version` rc 0；`list_windows`
  成功（8KB JSON，未入库）；`end_session aru-probe-baseline` 返回
  `{"active": false, "session": "aru-probe-baseline"}` rc 0（幂等空会话形状）。
- 20:05 NEED_USER 请求撤销；轮询 0-79（20:06-21:20）两项保持 granted。
- 21:25-21:35（轮询 80-89）：Accessibility 变 `❌ not granted`，Screen
  Recording 仍 granted——辅助功能撤销被实时反映。
- 21:36-21:58（第二轮轮询 0-22）：同一混合状态保持；最后一条即入库的
  `permissions_status_denied`。
- 22:02 设备重启（boot_id 变更），daemon 消失；主脑系统设置截图确认两
  项均已关。此后 fresh `permissions status` 变 unknown/unknown。
- 无法精确判定 daemon 是随屏幕录制撤销退出还是随重启消失（两因素重叠）。

## 撤销后其余形状

- `version_denied`：`--version` 输出与授权时逐字相同（`cua-driver
  0.41.2`，rc 0）。适配器 Health 只查版本，授权缺失时仍报健康。
- `list_windows_denied` / `end_session_denied`（会话 aru-probe-baseline）：
  stdout 空，stderr 两行：

      Cua Driver daemon is not running on <home>/Library/Caches/cua-driver/cua-driver.sock.
      Start it first with: cua-driver serve --socket <home>/Library/Caches/cua-driver/cua-driver.sock

  退出码 1。call 不会自动拉起 daemon。

## 回收失败证据

撤销后走真实租约链路（agent 令牌，租约
`l_fb3d85df074d36d5e27d532ae1e1bc54`，资源 `desktop:cua`）：

- 申请成功；`call list_windows` 返回
  `TOOL_UNAVAILABLE: cua-driver exit=1 stderr_bytes=190`。
- 归还后 `aru status` 中 `desktop:cua` 进入隔离：

      state: quarantined
      reason: reclaim_failed
      detail: adapter cleanup: TOOL_UNAVAILABLE: cua-driver exit=1 stderr_bytes=190

  **detail 以 `adapter cleanup:` 开头——失败步骤是适配器清理
  （`CleanupSession` → `end_session`），不是健康检查**。对应节点侧
  `node/reclaim_engine.go` 的 cleanupResource 循环把资源加入
  FailedResources；健康检查分支未参与（`--version` 与授权无关，rc 0）。
- 节点日志无源可用：该节点 LaunchAgent 未配 StandardErrorPath，
  `proto.Log`（stderr）全部进 `/dev/null`，本次链路没有任何节点日志可
  grep。步骤判定依据网关落库的隔离 detail（内容即节点上报的 errMsg）
  加下一行的手工复现。
- 同一 LaunchAgent 上下文对本次租约会话手工执行
  `call end_session {"session":"aru-l_fb3d85df074d36d5e27d532ae1e1bc54"}`：
  stdout 空，stderr 与上面 daemon-not-running 两行相同（190 字节），
  退出码 1——与 CleanupSession 当时所见一致；该错误即 FailedResources
  的来源。

## 探针可靠性判定

- Accessibility 行：实时准确（撤销后 60s 内即反映）。
- Screen Recording 行：不可靠。它报的值只在 daemon 存活且未滞后时可信；
  本次录制中它最后一次报 granted（21:58），之后 daemon 消失，系统设置
  实际已关。
- unknown：daemon 不可达（消失或从未启动）与 SSH 上下文同形，无法区分
  「未授权」与「读不到」，退出码恒 0，不能当失败信号。
- 授权恢复判据（本卡实践）：`permissions status` 的 Accessibility 行
  granted **加**一次实际 `list_windows` 成功（rc 0）。单靠 status 不够。
- 恢复验证：用户恢复授权（重开两项 + 重启 daemon）后，status 两项
  granted，桌面会话 `list_windows` rc 0；主脑 admin clear 解除
  `desktop:cua` 隔离后，重新租约（`l_468502cf6ae98315fe0b6f00277f60d0`）
  调 `list_windows` 成功（19 个窗口，未回显内容），归还后无隔离——同一
  归还路径干净，反证回收失败确与授权状态绑定。
