# A2-reclaim 进度

## 2026-11-05 开工

- 当前阶段：implementing
- 本段结论：worktree 干净、基线 `12143bd`（PR #6 合并后），分支 `card/aru-A2-reclaim`。整读设计「租约/调用语义/回收/管理/Success Criteria」与骨架六接缝后开工。归还入口（routes_lease.go）、calls 表 dispatch_id（store.go）、Gateway 字段（gateway.go）、call result 路由（routes_call.go）、status 资源展示（routes_status.go）、admin 测试文件（routes_admin_test.go）不在卡面 Scope-Globs，但行为验收「四种入口同一回收序列」与 RESULT_UNKNOWN 落库必须改它们，已按卡面流程 `delegate scope-request` seq=1 在途申请，等待期间先做 proto/lease/node/gateway 新文件。
- 关键决策与已否决方案：租约更新序号按「每设备会话内单调」实现——网关 hello 时清零计数、节点 hello 后 resetLeases 同步清零 lastSeq；否决跨网关重启持久的全局序号（那需要 hello 对齐协议，超本卡范围且会话内单调已消除乱序回退）。 RESULT_UNKNOWN 兜底落库按 calls.dispatch_id 列定位（待 scope 批准），否决内存 map 方案（网关重启丢索引，SQLite 才是权威状态）。
- 下一步唯一动作：改 proto（LeaseWire.Seq、ActionDecl.Abortable、WSMessage 回收/缓存上报字段），然后节点侧倒计时与回收序列。
