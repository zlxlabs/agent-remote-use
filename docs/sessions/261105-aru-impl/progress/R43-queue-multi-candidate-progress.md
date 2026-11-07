# R43-queue-multi-candidate 进度存档

## 2026-11-08 开工

- 当前阶段：implementing——现场核查完毕，先写失败测试。
- 本段结论：HEAD `f738fc9` 干净，分支 `card/r43-queue-multi`。现状确认：`queueEntry` 只存一台、`pumpLocked` 按设备找队首、入队用 `busyDevs[0]`。FairnessBlocked 消费方是 `queuedWantsLocked`，按候选集合过滤即可，`lease` 包只读不改。
- 关键决策与已否决方案：否决按设备复制条目再跨队去重。保留 `queueEntry.device` 给 Scope 外单设备构造（`device_status_test` / `reclaim_inflight_test` / `lease_grant_declared_test`），生产同时写 `devices`。否决改 `pumpLocked` 签名（`reclaim_engine.go` 非本卡范围）。
- 下一步唯一动作：写入会在旧实现上失败的跨设备排队测试。
