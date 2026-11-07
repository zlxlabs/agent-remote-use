# R26-revalidate-inflight-reclaim 进度

## 2026-11-07 实现落地

- 当前阶段：implementing
- 本段结论：登记方案落地（`g.reclaimInFlight`，`map[device]map[resource]leaseID`，受 `g.mu` 保护）：`startReclaim`/`dispatchClearWithOp` 在 `sess.write` 前登记、写失败撤销；`applyReclaimResult` 入口按回执解除（revalidate/clear 按资源，普通回收全量按租约、资源级按资源，`ReclaimDraining` 也解除）；`dropConn` 与 `handleWS` 覆盖连接时清空；`clearTargetsForDevice` 把在飞资源与设备不放行资源分开返回，`handleDeviceClear` 对在飞输出 `reclaim in progress` 到 `skipped`。表驱动六场景测试（真实 WS 帧断言）绿，`make lint test` 退出码 0。
- 关键决策与已否决方案：测试必须走**部分归还**（`req.Resource` 非空）——它不调 `MarkReclaimPending`，租约不在 `pendingReclaimLeases` 里，全量归还场景现有 pending 排除就能拦住，测不出缺口；哨兵资源正向断言（重验帧恰好只含哨兵）替代负读超时——负读超时会关闭 coder/websocket 连接（实测 `use of closed network connection`），后续帧无法继续验证。否决了在 `reclaimInFlightResources` 独立 helper（无第二消费者，`clearTargetsForDevice` 已返回在飞列表）。
- 下一步唯一动作：红验（登记检查注入恒假，(a)/(d) 必须转红为断言失败），还原后全量复跑，报告收尾。
