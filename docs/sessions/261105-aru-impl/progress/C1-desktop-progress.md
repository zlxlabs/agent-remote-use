# C1-desktop 进度

## 2026-11-05 开工

- 当前阶段：implementing
- 本段结论：worktree 干净、基线 `cbbae34`。已整读设计适配器/节点启动/Success Criteria/E1/E-T1/E-T2 与骨架接缝。先写 desktop 声明、argv 白名单和假上游测试，再接节点状态与 doctor。
- 关键决策与已否决方案：`--session` 经 `BindSession` 写入 params 再走既有 `Invoke(tool, params)`，不改 pipeline 四阶段接缝。锁屏探测留未实测 stub。否决经 `.cmd` 启动。
- 下一步唯一动作：写入 `adapter/desktop` 与 argv 字节断言测试。

## 2026-11-05 adapter argv 白名单

- 当前阶段：implementing
- 本段结论：desktop 适配器按白名单拼 argv，`--session` 由 BindSession 注入；含 `&`、`"`、中文的 value 经假二进制原样落盘。Agent 传 session / trace / batch 被拒。截图默认 `--max-depth 25`，offscreen JSON 原样返回。PERMISSION_MISSING 已在骨架 proto/errors.go，本卡用 Health 失败锁死。
- 关键决策与已否决方案：不改 Invoke(tool, params) 接缝。否决经 shell/`.cmd` 拼命令。锁屏方法未实测，不放进本段。
- 下一步唯一动作：提交 adapter 与 proto/device.go。

## 2026-11-05 node doctor 与设备状态

- 当前阶段：implementing
- 本段结论：节点调用前即时检查假状态源（锁屏 10 秒内 DEVICE_UNAVAILABLE、Session 0 不把空窗口列表当正常）。doctor 打印解析后的实际路径，权限失败报 permission_missing。LaunchAgent 模板经 zsh `exec aru node`，不含 cgo。
- 关键决策与已否决方案：锁屏探测是未实测 stub。Session 0 用会话 ID 判定，不用窗口列表是否为空。`--session` 仍走 BindSession，不改 pipeline 四文件。
- 下一步唯一动作：提交 node 设备状态、doctor 与 packaging。

## 2026-11-05 网关 device_status 与 e2e

- 当前阶段：implementing
- 本段结论：节点 WS `device_status` 写入设备 status。真实节点进程拉起假 agent-desktop，argv 含特殊字符且 `--session` 等于租约 ID。call_test 不再假设 decls[0] 是 echo（scope seq=1）。
- 关键决策与已否决方案：无。decls[0] 是测试脆弱点，按 Resource 查找。
- 下一步唯一动作：提交 gateway 声明、status 路径、desktop e2e，跑 make lint test。

## 2026-11-05 红验与收尾

- 当前阶段：implementing
- 本段结论：Session 0 谓词改 `false && sid==0` 后 `TestSession0UnavailableIgnoresEmptyList` 断言 `Error:LEASE_EXPIRED`；BindSession 拒 session 改 `false && ok` 后 `err=<nil>`；Health 改 INTERNAL 后 `err=INTERNAL: list-windows failed`。三处均还原同一行。make lint test 退出码 0。
- 关键决策与已否决方案：无。未改 AGENTS.md（不在 Scope，命令变化记偏差）。
- 下一步唯一动作：scope check、写报告、push。

## 2026-11-05 PR #5 修复轮

- 当前阶段：implementing
- 本段结论：Run 恢复五参数签名，DesktopBin 只走 Config。nil Probe 的 status 上报不再 panic。截图路径落到 `leases/<id>/screenshot.png`。启用 desktop 但二进制缺失时报 `tool_unavailable` / `TOOL_UNAVAILABLE`。不处理 lock-probe-stub。
- 关键决策与已否决方案：DesktopBin 为空且默认路径找不到时仍跳过（echo 节点保持 online），只在配置了 DesktopBin 时上报 tool_unavailable。
- 下一步唯一动作：make lint test、红验、push。
