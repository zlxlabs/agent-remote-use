# R14 Windows exec Job 生命周期进度

## 2026-11-06 实现与跨平台验证

- 当前阶段：implementing
- 本段结论：`procStarter` 已接口化；Windows 调用结束保留 Job Object 到租约回收，`CleanupSession` 终止该租约的所有 Job、按 `ActiveProcesses` 等待最多 5 秒并关闭句柄。POSIX 仍不保留进程组；Linux 假 starter 生命周期表测通过，`make lint test` 通过（含 Windows/amd64 交叉编译）。
- 关键决策与已否决方案：即使 Job 已空也留到租约回收关闭，生命周期只由租约回收负责，避免完成与回收并发时重复关句柄；超时或取消仍立即调用终止，不释放 Job。
- 下一步唯一动作：提交本实现，跑 scope 检查并推送分支；Windows 真机链路由主脑按卡面复验。
