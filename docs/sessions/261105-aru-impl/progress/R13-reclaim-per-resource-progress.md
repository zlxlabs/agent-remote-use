# R13 回收失败资源隔离进度

## 2026-11-06 失败测试

- 当前阶段：implementing
- 本段结论：新增真实 CLI、网关、节点场景：浏览器扩展断开导致清理失败，断言仅浏览器隔离、其他资源健康放回、租约目录删除及 clear 恢复。基线红为断言失败：`resource states after browser cleanup failure=map[browser:e2e:quarantined desktop:quarantined exec:quarantined], want browser:e2e quarantined only`。
- 关键决策与已否决方案：继续沿用设计的桌面/浏览器互斥；浏览器隔离后桌面仍应因互斥返回 `DEVICE_UNAVAILABLE`，exec 可独立申请。协议加入失败资源列表，现有节点/网关严格校验版本，字段改变处理语义，协议版本应升为 2。
- 下一步唯一动作：实现节点逐资源清理并将失败资源列表随回收结果交给网关选择性隔离。

## 2026-11-06 实现与验收

- 当前阶段：implementing
- 本段结论：节点清理继续遍历并上报 `failed_resources`，网关选择性隔离；租约目录仍在单资源失败后删除。`make lint test` 与全量 `go test -race -count=1 ./...` 均通过。
- 关键决策与已否决方案：健康检查出现设备级 draining 时，清理失败资源仍隔离、其余资源保持 draining；协议版本升至 2，旧节点会在握手时拒绝，避免忽略新字段而误放资源。
- 下一步唯一动作：对最终提交范围运行 scope check 并提交实现。
## 2026-11-06 全局失败覆盖
- 当前阶段：implementing
- 本段结论：表驱动测试补齐进程树终止失败：该失败仍隔离整租约，跳过资源清理且保留目录。
- 关键决策与已否决方案：全租约步骤失败不进入 `failed_resources`；与可逐资源隔离的适配器清理分开。
- 下一步唯一动作：重跑全量验证、scope check 并推送最终提交。
