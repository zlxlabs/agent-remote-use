# R25 resource-scoped device gate progress

## 2026-11-06 节点与协议字段

- 当前阶段：implementing
- 本段结论：先落端到端测试并确认基线红为缺失 `desktop_only` 的断言失败。`StatusSnap`/`WSMessage` 已能标记仅桌面探活失败，节点按资源放行 browser；回收健康检查也按资源避免桌面故障隔离浏览器。
- 关键决策与已否决方案：浏览器回收后仍走既有节点健康检查，发现该检查原先全局调用桌面探活，会把 browser 资源错误隔离；改为 health check 返回受影响的非 browser 资源，锁屏/会话异常仍按设备级处理。
- 下一步唯一动作：实现网关内存状态、统一资源判定入口与路由接线。

## 2026-11-06 网关路由与排队

- 当前阶段：implementing
- 本段结论：网关按设备内存保存节点最近上报的 `desktop_only`，`deviceAllowsResource` 集中判定申请、续租、追加、排队与选择器资源；旧节点缺字段默认 false，未加迁移。网关 race 测试通过。
- 关键决策与已否决方案：offline/disabled 及锁屏等状态即使有陈旧标记也拒绝；队列中已等待的 desktop/exec 在桌面-only 时立即出队报不可用，浏览器项可继续等待互斥资源释放。
- 下一步唯一动作：跑真实 aru + 节点 + 假 agent-desktop/WebBridge 端到端测试并收尾验证。

## 2026-11-06 端到端回归

- 当前阶段：implementing
- 本段结论：真实 aru、节点、假 agent-desktop 与假 WebBridge 端到端通过，覆盖状态回报、浏览器申请/续租/调用、desktop/exec/mixed 拒绝、platform/tag 选择以及故障恢复前后浏览器租约保留。调用断言检查节点实际发出的 `/command` 请求体。
- 关键决策与已否决方案：发现并修正浏览器归还仍被全局桌面健康检查隔离的问题；现按回收资源报告失败资源，浏览器回收不受 DesktopOnly 影响，桌面/exec 仍隔离。
- 下一步唯一动作：运行 `make lint test`、scope check，提交 E2E 与最终报告并推送分支。

## 2026-11-06 验收与交付

- 当前阶段：completed
- 本段结论：`make lint test`、`go test -race -count=1 ./...`、scope check 均通过；三笔代码提交已推送，PR #56 主门禁 run/job 结论 success。
- 关键决策与已否决方案：`node/reclaim_engine.go` 经 scope-request seq=1 批准后纳入；未改协议版本、迁移或验证基线。
- 下一步唯一动作：主脑复核 PR #56 并在合并后执行 Mac 真机复验。

## 2026-11-06 FailedResources 特殊回收结果

- 当前阶段：implementing
- 本段结论：`clear` 与 `revalidate` 在 `ReclaimOK` 下已逐资源应用 `FailedResources`；失败资源保持隔离/转入隔离，其他资源按原路径恢复。两分支表驱动测试通过。
- 关键决策与已否决方案：将 failed resource 集合在结果分支前统一解析，避免普通租约回收、clear、revalidate 对同一字段解释不一致。
- 下一步唯一动作：修正 DesktopOnly 下 `permission_missing` 的节点回收状态语义。

## 2026-11-06 permission_missing 回收语义

- 当前阶段：implementing
- 本段结论：DesktopOnly 且包含非浏览器资源时，`permission_missing` 返回 `ReclaimDraining` 且不填 `FailedResources`；`tool_unavailable` 仍只隔离桌面资源。状态与资源组合测试通过。
- 关键决策与已否决方案：保留权限缺失原先的可自动重验语义，不将它与持续工具错误合并为隔离。
- 下一步唯一动作：让 DesktopOnly 状态上报触发仅浏览器资源的 draining 重验。

## 2026-11-06 DesktopOnly 浏览器 draining 重验

- 当前阶段：implementing
- 本段结论：节点状态为 `tool_unavailable + desktop_only=true` 时触发既有重验流程；该流程实际下发的资源只有 browser，回 `ok` 后 browser 恢复，desktop 保持 draining。
- 关键决策与已否决方案：沿用 `clearTargetsForDevice` 的统一资源判定，不新增重验入口；desktop/exec 继续等待桌面探活恢复。
- 下一步唯一动作：完成三处反向红验、全量 lint/race 验证并推送一次，等待 PR #56 最终门禁。

## 2026-11-06 R24 合并后返工验收

- 当前阶段：ready_to_push
- 本段结论：按要求 fetch 并 merge `origin/main`（含 R24）；三处回收缺陷各有红绿对照，`make lint test` 与 `CGO_ENABLED=1 go test -race -count=1 ./...` 通过，scope check 覆盖 19 个最终差异文件。
- 关键决策与已否决方案：返工只改 `applyReclaimResult` 的 clear/revalidate 失败资源处理、DesktopOnly 下 permission_missing 回收语义、以及 DesktopOnly 状态触发既有资源过滤重验；未改原 PR 的其他已验收行为。
- 下一步唯一动作：一次性推送返工提交并等待 PR #56 最终 head 的门禁终态。

## 2026-11-07 clear 响应列出 deferred 资源

- 当前阶段：implementing
- 本段结论：`clearTargetsForDevice` 额外返回因设备状态不允许而略过的 quarantined/draining 资源；admin clear 同设备可同时报告 browser pending 与 desktop skipped，只有 desktop-only 时也报告真实设备状态，offline 响应保持原样。表驱动 HTTP 测试覆盖三种组合。
- 关键决策与已否决方案：不放行 desktop/exec 清理，只把既有资源过滤的结果显式报告；无可处理资源时从数据库取当前状态构造 skipped reason，不把非 offline 状态伪报为 offline。
- 下一步唯一动作：对 deferred 响应做最小反向红验并运行全量 lint/race，然后按返工卡只推送一次。

## 2026-11-07 clear deferred 报告初步通过

- 当前阶段：implementing
- 本段结论：desktop-only 单资源、desktop 与 browser 混合、offline 三种 HTTP clear 响应表驱动测试通过；混合时同时报告 browser pending 与 desktop deferred skipped。
- 关键决策与已否决方案：offline 响应保持原有 `reason=offline` 形状；非 offline 的 deferred 资源带当前设备状态和资源列表。
- 下一步唯一动作：提交本单元后做最小反向红验，再执行全量验证。

## 2026-11-07 deferred 响应验收

- 当前阶段：ready_to_push
- 本段结论：`deferred` 资源摘要在 only-desktop、desktop+browser、offline 三种响应中均由表驱动测试锁定；反向单行注入分别使两种 DesktopOnly 场景的断言失败。`make lint test`、全量 race count=1 与 scope check 均通过。
- 关键决策与已否决方案：不改变准入/清理许可、不新增错误码，只把被过滤资源和真实 status 透明返回；offline wire response 保持不变。
- 下一步唯一动作：合并所有本轮提交后单次推送，等待 PR #56 门禁终态。
