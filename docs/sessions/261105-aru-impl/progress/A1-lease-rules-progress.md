# A1-lease-rules 进度

## 2026-11-05 开工

- 当前阶段：implementing
- 本段结论：worktree 干净、基线 `cbbae34`。已整读设计「### 租约」「状态分两层」「Success Criteria」。纯 lease 包重写为多资源模型（互斥矩阵、全拿或全不拿、Renew/ReleaseResource/MarkExpired/Recover 纯函数），`go test -race ./lease/` 通过。
- 关键决策与已否决方案：锁定的规则全部落在 lease 包纯函数，网关只做装填；待回收租约保留资源清单继续参与互斥（离线归还后旧进程仍在跑，清理完成前资源不能放出去）。否决在网关里散写互斥逻辑。scope 外必需改动已走 scope-request：gateway.go（心跳/恢复挂 Open，seq=1）、client/ops.go（--desktop 裸 bool 旗标，seq=2）、gateway/ws.go（pushLeaseTo 回填多资源 LeaseWire，seq=3）、gateway_test.go（两个用例在 offline 设备上 acquire 期待 200，与锁定决策「离线立即 DEVICE_UNAVAILABLE」冲突，seq=4）。
- 下一步唯一动作：proto LeaseWire 多资源化 + 迁移 0100 + store.go 装填。

## 2026-11-05 网关接线完成

- 当前阶段：implementing
- 本段结论：迁移 0100（lease_resources 表 + 活跃唯一索引 + resource_states + gateway_state，DROP 旧列）、store 装填、路由五端点（acquire 带排队、renew、extend、release 支持部分归还、get）、队列 FIFO+pump、心跳+停机顺延+过期清扫、call 调用即续期+资源隶属校验、ws 推送多资源 wire、node authorize 资源列表、CLI --desktop/--browser/--wait。scope 申请 seq1-4 全部批准。`go vet ./...`、`go build ./...`、全量 `go test ./...` 退出码 0。
- 关键决策与已否决方案：待回收租约保留资源占用（互斥延续到清理完成）；离线部分归还返回 DEVICE_UNAVAILABLE（无法确认资源侧清理点，整租离线归还才允许）；队列 pump 严格 FIFO（队首不能授就不看后面，天然实现防饿死）；网关内部错误送达排队等待者而不是吞成继续等。否决在 leases 表留 legacy resource 列（SQLite 3.53 支持 DROP COLUMN，直接删干净）。
- 下一步唯一动作：网关侧租约规则测试（互斥/排队/防饿死/离线续期/重启顺延/反例 26）。
