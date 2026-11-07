# R28 webbridge clear flake 进度

## 2026-11-07 根因排查与第一处修复

- 当前阶段：implementing
- 本段结论：静态排查+本机 145 次压测（含 CPU 抢占负载）未复现自发红；审查确认 `dispatchClearWithOp` 在 `sess.write` 失败时仍返回 true，`handleDeviceClear` 报假 `pending`（宣称节点会回执，实际消息已静默丢弃，quarantined 资源从此没有任何恢复触发点）。修复为返回 false → 走既有 skipped("node offline") 分支；gateway 确定性回归测试 `TestDeviceClearReportsSkippedWhenDispatchWriteFails` 红绿对照锁死（改坏注入：write 失败分支返回 true，红输出 `unreachable node must not be reported pending/cleared, got {"cleared":[],"pending":[{"device":"mac1","resources":["browser:work"]}],"skipped":[]}`）。
- 关键决策与已否决方案：排除 inflight-skip 竞态（窗口微秒级 vs CLI 间隔百毫秒级，物理不可能）；排除 deferred（测试环境设备恒 online）；排除 healthCheck 非 OK（Linux 无 Probe 恒 online）；排除 clear 结果丢失（节点写有 writeMu、网关 readLoop 对 WSReclaimResult 无丢弃路径）。修复不宣称是两次自发红（主干 count=15 一次、PR #58 一次）的确证根因——CI 现场日志不可得。
- 下一步唯一动作：修复后首次 count=60 出现一次红（日志片段：网关 `clear done status=ok` 后测试仍 FAIL，完整输出被容器 tail 截丢），正在用宿主机流式日志 count=100 复跑抓现场。

## 2026-11-07 持锁重启修复自发红

- 当前阶段：implementing
- 本段结论：`monitor()` 重启序列（startProcess+waitReady+状态写入）抽成 `restartProcess()` 全程持 `startMu`；OnLost 仍在锁外。ClearSession 在 waitReady 窗口内排队，定局后再发 close_session。确定性用例 A/B 锁死该行为。
- 关键决策与已否决方案：否决 Health 补实时探测（主脑指定持锁方案）；不加新状态字段、不加重试。Close 不持 startMu，与重启并发不会死锁。
- 下一步唯一动作：提交后做去掉 startMu 的最小注入红验，再撤诊断脚手架并跑 count=150 复核。
