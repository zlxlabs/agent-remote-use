# R38-exec-cleanup-ownership 进度

## 2026-11-07 开工

- 当前阶段：implementing
- 本段结论：worktree 干净，HEAD `1ef679b` 与卡面基线一致。分诊报告 #39 节与设计「清理的最低保证」「Success Criteria」已整读；在当前主干复核确认：`CleanupSession` 先取走并 delete `leaseStarters` 再清理（`exec.go:82–100`）、`run` 在 afterStart 之后独立登记 retained starter（`exec.go:226–235`），两类竞态与基线一致。
- 关键决策与已否决方案：采用「每租约一份生命周期记录 + inflight 计数」：启动登记与清理认领在 `Adapter.mu` 下做 open/cleaning/done 阶段转换，清理认领后迟到的 starter 由调用自身终止、本轮清理经 inflight 等待其结束。已否决「清理循环轮询迟到登记」（轮询结束之后的登记仍被丢弃，洞没关死）；已否决 POSIX 改为无条件 retain（改变 Linux 回收时序，超出本卡范围）。
- 下一步唯一动作：先写失败测试（迟到登记被接管、并发清理等同信号同结果、清理失败保留并重执行），在基线上跑红并提交。

## 2026-11-07 实现落地

- 当前阶段：implementing
- 本段结论：红验三例在基线均为断言失败转红（`error=<nil> want wait timeout`、`cleanup returned before the late registration resolved: <nil>`、`second cleanup returned empty success while first still cleaning: <nil>`），提交 `24432db`。实现提交 `329f649`：leaseLifecycle 记录 + inflight 计数 + cond 等待，`adapter/exec` 与 `node` 包 `-race` 全绿。首轮实现曾把失败批在同一轮内反复重清导致测试死循环，已改为一轮只取一批。
- 关键决策与已否决方案：retain 决策提前到登记锁外（拒绝路径 release 不重复关闭 Job）；拒绝路径不写 lease.json（残留 PID 会被回收误判 PID 复用进隔离）；否决在清理轮询内重试失败批（应留给下一次显式清理）。
- 下一步唯一动作：跑 `make lint test` 全量门与 cmd/aru e2e，更新报告。

## 2026-11-07 验收绿、已推送

- 当前阶段：verifying
- 本段结论：终态 `6fa9df0` 上 `make lint test` 退出码 0（首次真实耗时：exec 6.679s / cmd/aru 63.120s / gateway 39.368s / node 2.930s；复跑全缓存命中退出码 0）。基线红验用 HEAD 测试文件 vs base 代码机械复现，三个新契约均为断言失败（`proc_lifetime_test.go:118 error=<nil> want wait timeout`、`:138 cleanup returned before the late registration resolved: <nil>`、`:173 second cleanup returned empty success while first still cleaning: <nil>`），原始输出存派发目录 executor-material/red-on-base.log。scope 闸绿（3 个变更文件均匹配 glob）；分支已推远端并 `git ls-remote` 核实 `6fa9df00`。
- 关键决策与已否决方案：注释压缩到 270 行以进 hard 280（target 150 超出已在报告偏差中说明）。否决 git stash 做红绿对照（#2636），改用临时 base worktree。
- 下一步唯一动作：推送分支，写 report.md（含门禁问题答复）并过 contract check。

## 2026-11-07 审查返修（迟到终止失败被覆盖）

- 当前阶段：implementing
- 本段结论：主脑必修 1 属实——清理方收尾 `rec.err = cleanupErr` 覆盖拒绝路径并入的错误，静默报成功。修复：收尾与 `rec.err` 合并发布、返回合并结果、非 nil 不删记录；拒绝路径终止失败时 starter 留在 `rec.starters` 待重执行；顺带修掉 race 实测出的 publish 后无锁 `return rec.err` 数据竞争（改为局部变量持锁快照）。新测试 `late_refusal_failure_surfaces` 在基线断言失败转红（`error=<nil> want late kill failed`），四例新契约在 base 全红（断言失败，行号 112/129/152/179）；`make lint test` 退出码 0。
- 关键决策与已否决方案：否决「错误并入但记录照删」（审查要求失败可重执行，须保留 starter）；预算从返修中段 306 压回 278（hard 280 内），靠注释等量精简与测试排版收致，未动断言语义。测试时序用 notDone 屏障等认领落地再关闸（否决 sleep）。
- 下一步唯一动作：推送分支，写 report.md（含门禁问题答复）并过 contract check。
