# B1-fix3 进度

## 2026-11-05 修复一：节点文件按设备与活动资源授权

- 当前阶段：repairing
- 本段结论：`handleNodeFileGet` 现在要求文件设备等于节点令牌设备、文件资源非空，并且该设备存在未过期且仍持有文件资源的活动租约；真实 HTTP 测试覆盖跨设备拒绝且无内容字节、正确设备活动租约放行、租约归还后拒绝。红验原文：`--- FAIL: TestNodeFileGetRejectsCrossDevice (0.03s)` / `file_test.go:298: GET /v1/node/files/f_d403513e7462bbab5a910708ed73bb29 status=200 want=401 body=device-b-secret-bytes`。
- 关键决策与已否决方案：不只检查设备字段；节点只能在当前设备资源有有效活动租约时拉取；过期租约也用 `lease.CheckUsable` 排除。
- 下一步唯一动作：提交本修复与真实 HTTP 测试。
