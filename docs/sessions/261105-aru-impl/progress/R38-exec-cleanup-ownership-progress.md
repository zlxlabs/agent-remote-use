# R38-exec-cleanup-ownership 进度

## 2026-11-07 开工

- 当前阶段：implementing
- 本段结论：worktree 干净，HEAD `1ef679b` 与卡面基线一致。分诊报告 #39 节与设计「清理的最低保证」「Success Criteria」已整读；在当前主干复核确认：`CleanupSession` 先取走并 delete `leaseStarters` 再清理（`exec.go:82–100`）、`run` 在 afterStart 之后独立登记 retained starter（`exec.go:226–235`），两类竞态与基线一致。
- 关键决策与已否决方案：采用「每租约一份生命周期记录 + inflight 计数」：启动登记与清理认领在 `Adapter.mu` 下做 open/cleaning/done 阶段转换，清理认领后迟到的 starter 由调用自身终止、本轮清理经 inflight 等待其结束。已否决「清理循环轮询迟到登记」（轮询结束之后的登记仍被丢弃，洞没关死）；已否决 POSIX 改为无条件 retain（改变 Linux 回收时序，超出本卡范围）。
- 下一步唯一动作：先写失败测试（迟到登记被接管、并发清理等同信号同结果、清理失败保留并重执行），在基线上跑红并提交。
