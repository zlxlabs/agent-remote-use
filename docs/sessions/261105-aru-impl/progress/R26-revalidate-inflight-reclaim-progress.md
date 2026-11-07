# R26-revalidate-inflight-reclaim 进度

## 2026-11-07 实现落地

- 当前阶段：implementing
- 本段结论：登记方案落地（`g.reclaimInFlight`，`map[device]map[resource]leaseID`，受 `g.mu` 保护）：`startReclaim`/`dispatchClearWithOp` 在 `sess.write` 前登记、写失败撤销；`applyReclaimResult` 入口按回执解除（revalidate/clear 按资源，普通回收全量按租约、资源级按资源，`ReclaimDraining` 也解除）；`dropConn` 与 `handleWS` 覆盖连接时清空；`clearTargetsForDevice` 把在飞资源与设备不放行资源分开返回，`handleDeviceClear` 对在飞输出 `reclaim in progress` 到 `skipped`。表驱动六场景测试（真实 WS 帧断言）绿，`make lint test` 退出码 0。
- 关键决策与已否决方案：测试必须走**部分归还**（`req.Resource` 非空）——它不调 `MarkReclaimPending`，租约不在 `pendingReclaimLeases` 里，全量归还场景现有 pending 排除就能拦住，测不出缺口；哨兵资源正向断言（重验帧恰好只含哨兵）替代负读超时——负读超时会关闭 coder/websocket 连接（实测 `use of closed network connection`），后续帧无法继续验证。否决了在 `reclaimInFlightResources` 独立 helper（无第二消费者，`clearTargetsForDevice` 已返回在飞列表）。
- 下一步唯一动作：红验（登记检查注入恒假，(a)/(d) 必须转红为断言失败），还原后全量复跑，报告收尾。

## 2026-11-07 返工：解除登记改为 defer

- 当前阶段：implementing
- 本段结论：审查 finding 落实：入口立即解除在「状态落库、队列驱动完成前」开窗（readLoop 同步处理状态帧与 `go applyReclaimResult` 并发），改为入口声明 `defer` 解除，保留原 switch 逻辑，覆盖全部提前返回。新测试用 `blockWrite` 会话把 OK 分支的 `pushLeaseTo` 变成确定性暂停点（排队授予者 + 资源已放回、函数未返回），断言暂停点登记仍在、窗口内状态上报无下发、放行后登记解除且重验通道照常——首跑在旧代码上转红（断言失败），改 defer 后绿。
- 关键决策与已否决方案：`advanceToRevalidateInFlight` 的同步点从「pending 清空」改为「登记已解除」——pending 清除在函数体中段，defer 语义下它不再蕴含处理完成，旧同步点会让 (c)(d)(e) 的 online 上报落在窗口内而漏发重验帧。否决了在生产代码加测试钩子（卡面明令禁止），否决了用 `getLease` 提前返回做直接单测（defer 与立即解除在该路径行为相同，无区分度，无法支撑红验）。
- 下一步唯一动作：commit 后注入 defer→立即 复红验证，跑 `CGO_ENABLED=1 go test -race -count=1 ./...`，scope check，报告收尾。
