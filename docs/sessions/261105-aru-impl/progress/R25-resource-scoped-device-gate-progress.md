# R25 resource-scoped device gate progress

## 2026-11-06 节点与协议字段

- 当前阶段：implementing
- 本段结论：先落端到端测试并确认基线红为缺失 `desktop_only` 的断言失败。`StatusSnap`/`WSMessage` 已能标记仅桌面探活失败，节点按资源放行 browser；回收健康检查也按资源避免桌面故障隔离浏览器。
- 关键决策与已否决方案：浏览器回收后仍走既有节点健康检查，发现该检查原先全局调用桌面探活，会把 browser 资源错误隔离；改为 health check 返回受影响的非 browser 资源，锁屏/会话异常仍按设备级处理。
- 下一步唯一动作：实现网关内存状态、统一资源判定入口与路由接线。
