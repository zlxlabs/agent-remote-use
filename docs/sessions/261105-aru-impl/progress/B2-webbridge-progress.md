# B2 WebBridge 进度

## 2026-11-05 独立适配器与节点接缝

- 当前阶段：implementing（独立部分已完成，跨网关故障回收被 scope 拒绝阻塞）
- 本段结论：新增 WebBridge 适配器、profile 独立进程/端口/HOME、`POST /command` 与回显上传页；真实 aru 节点进程通过真实 HTTP 假守护进程验证两 profile 的请求体和租约目录绝对路径。`make lint test` 退出码 0。
- 关键决策与已否决方案：profile 配置放节点数据目录 `webbridge.json`，由资源名 `browser:<profile>` 路由；守护进程丢失后只重启进程且旧 session 返回 `LEASE_EXPIRED`，不把重新探活当作旧 session 恢复。网关通配路由与资源隔离状态依赖 A2 占用文件；scope seq=2 被拒，delegate 指示 #10 合并后 resume。
- 下一步唯一动作：主脑在 #10 合并后 resume 本卡，获准扩展后接通 Gateway profile 匹配、活跃租约丢失隔离与关闭清理。
