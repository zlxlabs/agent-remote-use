# R45 clear 解除整租约隔离时补完原回收（#35）进度

## 第 1 段

- **当前阶段**：implementing，开工。
- **本段结论**：现场核查完成：worktree `card/r45-clear-lease` 干净，HEAD=b78532f（=卡面 base）。已整读分诊报告 #35 小节并在当前主干复核：`gateway/reclaim_engine.go` 的 `dispatchClearWithOp` 仍取第一个非空 LeaseID 代表全批；`node/reclaim_engine.go` 的 `runClear` 仍只跑适配器清理+健康检查，不终止进程不删目录。
- **关键决策与已否决方案**：判定「租约已结束」的唯一谓词取 `leases.released_at` 非空——过期/强制回收/重启/全量回收终态都经 `MarkReclaimPending`/`lease.Release` 落该标记，部分归还不落；不新增归属表（卡面锁定决策）。租约行缺失时按「未证实结束」处理（LeaseEnded=false，不删目录），删目录是危险方向，未知事实必须落在安全侧并留日志。
- **下一步唯一动作**：先写网关分组下发帧的失败测试（gateway/reclaim_clear_lease_test.go），跑红后实现 `dispatchClearWithOp` 按租约分组 + `LeaseEnded` 字段。

## 第 2 段

- **当前阶段**：implementing，网关与节点两侧主体完成。
- **本段结论**：单元 1（commit 44be03d）：proto 新增 `LeaseEnded`，`dispatchClearWithOp` 按租约分组、每组独立 ReclaimID 与 `LeaseEnded`（`released_at` 非空即 true；租约行查不到按 false 安全侧处理并留日志），`TestClearDispatchGroupsTargetsByLease` 先红（旧代码单帧，第二帧读取超时）后绿，gateway 包全绿（43.7s）。单元 2：`finishLeaseReclaim`（终止归属进程→删目录）从 `runReclaim` 抽出，`runClear` 仅在 `LeaseEnded=true && LeaseID!=""` 时补完，node 包 4 个新测试（补完成功/终止失败隔离保留目录/未结束保留目录/linux 真进程组终止）先红后绿，node 包全绿。
- **关键决策与已否决方案**：否决「revalidate 不带 LeaseEnded」——重验与 clear 走同一 `dispatchClearWithOp`/`runClear`，统一带标记才不产生两套语义；已验证重验场景（全量回收后 draining）目录早已删除，补完步骤幂等（lease.json 与目录已不存在时 terminate/RemoveAll 均返回 nil）。否决「租约行查不到时视为已结束」——删目录是危险方向，未知事实落在不删的安全侧。
- **下一步唯一动作**：写 cmd/aru 真实二进制端到端（注入 lease.json 归属失败→隔离保留目录→修复后 clear 补完、目录消失、资源可再申请），然后全量 `make lint test`。
