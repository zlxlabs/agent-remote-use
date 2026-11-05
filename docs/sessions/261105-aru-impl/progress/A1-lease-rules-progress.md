# A1-lease-rules 进度

## 2026-11-05 开工

- 当前阶段：implementing
- 本段结论：worktree 干净、基线 `cbbae34`。已整读设计「### 租约」「状态分两层」「Success Criteria」。纯 lease 包重写为多资源模型（互斥矩阵、全拿或全不拿、Renew/ReleaseResource/MarkExpired/Recover 纯函数），`go test -race ./lease/` 通过。
- 关键决策与已否决方案：锁定的规则全部落在 lease 包纯函数，网关只做装填；待回收租约保留资源清单继续参与互斥（离线归还后旧进程仍在跑，清理完成前资源不能放出去）。否决在网关里散写互斥逻辑。scope 外必需改动已走 scope-request：gateway.go（心跳/恢复挂 Open，seq=1）、client/ops.go（--desktop 裸 bool 旗标，seq=2）、gateway/ws.go（pushLeaseTo 回填多资源 LeaseWire，seq=3）、gateway_test.go（两个用例在 offline 设备上 acquire 期待 200，与锁定决策「离线立即 DEVICE_UNAVAILABLE」冲突，seq=4）。
- 下一步唯一动作：proto LeaseWire 多资源化 + 迁移 0100 + store.go 装填。
