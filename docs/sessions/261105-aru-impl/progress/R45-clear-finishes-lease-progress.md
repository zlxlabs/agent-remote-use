# R45 clear 解除整租约隔离时补完原回收（#35）进度

## 第 1 段

- **当前阶段**：implementing，开工。
- **本段结论**：现场核查完成：worktree `card/r45-clear-lease` 干净，HEAD=b78532f（=卡面 base）。已整读分诊报告 #35 小节并在当前主干复核：`gateway/reclaim_engine.go` 的 `dispatchClearWithOp` 仍取第一个非空 LeaseID 代表全批；`node/reclaim_engine.go` 的 `runClear` 仍只跑适配器清理+健康检查，不终止进程不删目录。
- **关键决策与已否决方案**：判定「租约已结束」的唯一谓词取 `leases.released_at` 非空——过期/强制回收/重启/全量回收终态都经 `MarkReclaimPending`/`lease.Release` 落该标记，部分归还不落；不新增归属表（卡面锁定决策）。租约行缺失时按「未证实结束」处理（LeaseEnded=false，不删目录），删目录是危险方向，未知事实必须落在安全侧并留日志。
- **下一步唯一动作**：先写网关分组下发帧的失败测试（gateway/reclaim_clear_lease_test.go），跑红后实现 `dispatchClearWithOp` 按租约分组 + `LeaseEnded` 字段。
