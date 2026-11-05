# B2 WebBridge 进度

## 2026-11-05 独立适配器与节点接缝

- 当前阶段：implementing（独立部分已完成，跨网关故障回收被 scope 拒绝阻塞）
- 本段结论：新增 WebBridge 适配器、profile 独立进程/端口/HOME、`POST /command` 与回显上传页；真实 aru 节点进程通过真实 HTTP 假守护进程验证两 profile 的请求体和租约目录绝对路径。`make lint test` 退出码 0。
- 关键决策与已否决方案：profile 配置放节点数据目录 `webbridge.json`，由资源名 `browser:<profile>` 路由；守护进程丢失后只重启进程且旧 session 返回 `LEASE_EXPIRED`，不把重新探活当作旧 session 恢复。网关通配路由与资源隔离状态依赖 A2 占用文件；scope seq=2 被拒，delegate 指示 #10 合并后 resume。
- 下一步唯一动作：主脑在 #10 合并后 resume 本卡，获准扩展后接通 Gateway profile 匹配、活跃租约丢失隔离与关闭清理。

## 2026-11-05 按注册表接入 session binder

- 当前阶段：implementing（遵循 scope seq=1 的批准方案）
- 本段结论：桌面与 WebBridge 的租约 session 绑定改为按资源前缀注册；`node/adapter_desktop.go` 不再出现 WebBridge 专属分支，profile binder 在 WebBridge 适配器 init 注册。
- 关键决策与已否决方案：用同一注册表服务 desktop 与 browser 两个消费者，避免继续在共用节点分发函数里堆适配器条件分支。
- 下一步唯一动作：重跑 `make lint test`、scope check 并提交该修正。

## 2026-11-05 独立部分提交并等待跨卡集成

- 当前阶段：blocked（已提交可独立验证部分）
- 本段结论：session binder 注册表修正已提交；`make lint test` 退出码 0、scope check 通过、远端分支已确认包含提交，测试后没有 fake WebBridge 守护进程残留。Gateway profile 通配和进程丢失后的租约隔离仍未完成。
- 关键决策与已否决方案：scope seq=2 被拒，原因是 `gateway/gateway.go`、`node/node.go`、`proto/protocol.go` 由 A2 占用且租约丢失回收依赖 A2；遵循 delegate 指示，不跨卡改写。
- 下一步唯一动作：等待 #10 合并后由主脑 resume 并重新授权跨网关故障回收集成。

## 2026-11-05 合入 A2 后接通 profile 丢失回收

- 当前阶段：implementing（PR #10 主干已合并，修复轮 scope seq=1 已批准）
- 本段结论：Gateway 的 `browser:*` 动作/文件字段匹配、节点资源 binder/attacher 注册、守护进程丢失 WS 事件和 A2 reclaim/clear 路径已接通；真实 aru + Gateway + 假 HTTP 守护进程 E2E 验证状态 quarantine、lease 失效、探活恢复不清隔离及 admin clear 后可用。`make lint test` 退出码 0。
- 关键决策与已否决方案：使用 A2 的资源级 reclaim 保持同一租约内兄弟 profile 可用；daemon loss 即使之后进程恢复仍强制返回 quarantined，只有 ClearSession/admin clear 才能清除丢失 session 记录。
- 下一步唯一动作：提交本轮代码与进度，并按卡面做 daemon-loss 上报红验。

## 2026-11-05 A2 reclaim E2E 与上报红验

- 当前阶段：implementing（代码和回归验证完成，待推送/报告）
- 本段结论：真实 Gateway + aru Node + 两个假守护进程 E2E 通过：杀掉 work 进程后其资源 quarantine、旧租约失效、守护进程健康恢复仍隔离，admin clear 后资源可重新申请；personal profile 未受影响。`make lint test` 退出码 0，scope check 通过。
- 关键决策与已否决方案：红验先提交真实修复，再在 `reportWebBridgeLost` 入口临时插入 `return`；断言确实失败：`webbridge_e2e_test.go:167: resource browser:work state never became "quarantined"`；只撤销这一行，恢复后全量验收再绿。
- 下一步唯一动作：推送本分支并将提交、scope 与红绿验证证据写入 dispatch 报告。
