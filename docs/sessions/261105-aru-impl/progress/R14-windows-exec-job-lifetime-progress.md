# R14 Windows exec Job 生命周期进度

## 2026-11-06 实现与跨平台验证

- 当前阶段：implementing
- 本段结论：`procStarter` 已接口化；Windows 调用结束保留 Job Object 到租约回收，`CleanupSession` 终止该租约的所有 Job、按 `ActiveProcesses` 等待最多 5 秒并关闭句柄。POSIX 仍不保留进程组；Linux 假 starter 生命周期表测通过，`make lint test` 通过（含 Windows/amd64 交叉编译）。
- 关键决策与已否决方案：即使 Job 已空也留到租约回收关闭，生命周期只由租约回收负责，避免完成与回收并发时重复关句柄；超时或取消仍立即调用终止，不释放 Job。
- 下一步唯一动作：提交本实现，跑 scope 检查并推送分支；Windows 真机链路由主脑按卡面复验。

## 2026-11-06 收口

- 当前阶段：finalizing
- 本段结论：提交 `e8311b433579a0ee57f930b16fc9a4bab7c80835` 已推送，远端确认输出：`e8311b433579a0ee57f930b16fc9a4bab7c80835\trefs/heads/card/aru-R14-windows-exec-job-lifetime`；scope 检查通过，工作树干净。
- 关键决策与已否决方案：实际代码 diff 为 303 行，超过卡面 `Diff-Lines-Hard=240`；未改预算或绕过守卫，在报告中作为卡面偏差上报。
- 下一步唯一动作：主脑在 Windows 真机跑记事本主链路并确认回收后进程退出、目录删除。

## 2026-11-06 等待真实进程对象退出

- 当前阶段：implementing
- 本段结论：按主脑真机证据修正回收等待：终止前按 `JobObjectBasicProcessIdList` 获取完整 PID 集合并保留 `SYNCHRONIZE` 句柄；回收用共享 5 秒截止时间等待句柄信号，再以 `ActiveProcesses` 归零作补充检查。主脑提供的原始复现为：`remove lease dir: unlinkat <租约目录>: The process cannot access the file because it is being used by another process`，仅轮询 ActiveProcesses 时 10/10 失败、WaitForSingleObject 时 0/10 失败。
- 关键决策与已否决方案：ActiveProcesses 不是退出完成判据；只将它保留为 PID 快照之后新建进程的补充兜底。Job PID 列表按 ULONG_PTR 布局扩容完整读取，OpenProcess 的 ERROR_INVALID_PARAMETER 仅代表 PID 已退出，其他错误返回。
- 下一步唯一动作：跑 `make lint test`、scope 检查，提交并推送；Windows 真机由主脑复验。

## 2026-11-06 交叉构建与回归通过

- 当前阶段：finalizing
- 本段结论：`make lint test` 退出码 0，包含 Windows/amd64 交叉编译与 `go test -race ./...`；`git diff --check` 通过。实现把进程句柄等待和 ActiveProcesses 检查绑定到同一个 5 秒截止时间。
- 关键决策与已否决方案：不再把 `ActiveProcesses==0` 当作最终退出证明；终止前取得并保留当前 Job 进程对象句柄，清理时等待句柄信号。
- 下一步唯一动作：提交并推送此修正，跑本派发的 scope 检查；Windows 真机由主脑复验。

## 2026-11-06 本轮收口

- 当前阶段：finalizing
- 本段结论：修正提交 `d8af6900509711c37e6e3a3cf82d868876695718` 已推送；远端读取确认 `d8af6900509711c37e6e3a3cf82d868876695718\trefs/heads/card/aru-R14-windows-exec-job-lifetime`。Scope 检查通过，工作树干净。
- 关键决策与已否决方案：累计代码 diff 为 406 行，卡面 hard 为 240；保留本轮要求的 Windows 进程对象等待实现，不改预算、不绕过守卫，在报告中说明超限。
- 下一步唯一动作：主脑在 Windows 真机复验归还后租约目录可立即删除。
