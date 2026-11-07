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

## 第 3 段

- **当前阶段**：验证与收尾。
- **本段结论**：E2E `TestE2EClearCompletesFailedReclaim` 一次绿（真实网关+节点：归属失败→隔离且目录保留→修复后 clear 补完，目录消失、资源可再申且 ID 不同）。全量 `make lint` exit 0、`make test`（-race 全仓）exit 0。docs/deploy.md 半句经范围申请 seq=1 批准后落地（commit 5beca51）。`card_scope_check.py` 绿：8 个变更文件均匹配声明 glob。手工注入红验按注入约束留给验收预检机械执行（测试先行红证据已采集：网关旧构造单帧→读帧超时 Fatalf；节点三个 LeaseEnded 用例对旧代码目录未删/未隔离/进程存活 Fatalf）。
- **关键决策与已否决方案**：新测试放同包新文件 `node/reclaim_clear_test.go` 而非塞进 reclaim_test.go——file-size 闸拦截（882>800），按闸建议改同包兄弟文件，scope 内 `node/reclaim_*.go` 已覆盖。
- **下一步唯一动作**：推送分支、开 PR、写 report.md 收尾。

## 第 4 段（第 2 轮：主脑审查反馈修复）

- **当前阶段**：implementing（review round 1 必修项）。
- **本段结论**：审查发现回归：我把 `finishLeaseReclaim`（终止进程+RemoveAll）放在 runReclaim 适配器清理之前，删目录被提前——Windows 上 exec Job 内进程工作目录在租约目录，Job 关闭前 RemoveAll 必败，每次全量回收都进隔离。修复（commit 93bc95b）：拆为既有的 `terminateLeaseProcs` 与新的 `removeLeaseDir` 两个小函数，runReclaim 恢复基线顺序（终止→适配器清理→删目录），runClear 保持清理→终止→删目录。锁顺序测试先在回归分支跑红（探针在清理时报 `lease dir missing during adapter cleanup`、failed_resources=[echo]），修复后转绿；R13「清理失败仍删目录」语义不变。
- **关键决策与已否决方案**：否决保留单个 `finishLeaseReclaim` 而只调整 runReclaim 里的调用位置——两个消费者需要的顺序不同（runReclaim 先终止后清理，runClear 先清理后终止），只有拆成两个小函数才能让两处各自按正确顺序组合。
- **下一步唯一动作**：合并 origin/main（已确认 no-op）、-count=1 全量验证、推送、写报告。
