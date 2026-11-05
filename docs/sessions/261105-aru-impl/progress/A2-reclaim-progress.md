# A2-reclaim 进度

## 2026-11-05 开工

- 当前阶段：implementing
- 本段结论：worktree 干净、基线 `12143bd`（PR #6 合并后），分支 `card/aru-A2-reclaim`。整读设计「租约/调用语义/回收/管理/Success Criteria」与骨架六接缝后开工。归还入口（routes_lease.go）、calls 表 dispatch_id（store.go）、Gateway 字段（gateway.go）、call result 路由（routes_call.go）、status 资源展示（routes_status.go）、admin 测试文件（routes_admin_test.go）不在卡面 Scope-Globs，但行为验收「四种入口同一回收序列」与 RESULT_UNKNOWN 落库必须改它们，已按卡面流程 `delegate scope-request` seq=1 在途申请，等待期间先做 proto/lease/node/gateway 新文件。
- 关键决策与已否决方案：租约更新序号按「每设备会话内单调」实现——网关 hello 时清零计数、节点 hello 后 resetLeases 同步清零 lastSeq；否决跨网关重启持久的全局序号（那需要 hello 对齐协议，超本卡范围且会话内单调已消除乱序回退）。 RESULT_UNKNOWN 兜底落库按 calls.dispatch_id 列定位（待 scope 批准），否决内存 map 方案（网关重启丢索引，SQLite 才是权威状态）。
- 下一步唯一动作：改 proto（LeaseWire.Seq、ActionDecl.Abortable、WSMessage 回收/缓存上报字段），然后节点侧倒计时与回收序列。

## 2026-11-05 网关编排与节点序列合拢

- 当前阶段：implementing
- 本段结论：四种回收入口（过期/归还/强制回收/节点重启）都走 startReclaim 置 draining 下发、reclaim_result 应用终态；RESULT_UNKNOWN 经 dispatch_id 列由节点上报恢复或批量 LOST；admin revoke/clear 路由与 CLI 落地。`make lint test` 退出码 0。
- 关键决策与已否决方案：归还不再立即 pump——资源置 draining 互斥延续到回收完成，队列由 applyReclaimResult 驱动；否决归还立即放回（会与旧清理现场并行）。回收终态 saveReleased 兜底：过期标记与 revoke 只置 pending 不置 released，不清则 holdings 永久占用（手动复现定位）。scope-request seq=1..4 批准：gateway.go/store.go/routes_lease.go/routes_call.go/routes_admin_test.go/routes_status.go/client mcp 两文件/cmd e2e 两文件。
- 下一步唯一动作：修 SQLITE_BUSY（PRAGMA 每连接）与 startReclaim 资源语义，跑 E2E。

## 2026-11-05 收尾验证与红验

- 当前阶段：closing
- 本段结论：全量 `go test -race ./...` 与 `make lint test` 退出码 0。四个红验全部以断言失败转红：seq 检查去掉（resources=[echo] want [echo2]）、terminateLeaseProcs 跳过归属判定（want quarantined got ok / child survived）、boot 比对失效（want LOST got RESULT_UNKNOWN）、离线调用续期落库（before=1793891860 after=1793891861）。E2E 三场景真实进程通过。
- 关键决策与已否决方案：红验还原一律 cp 备份不用 git stash；红验 4 首次注入写成行为等价（恒真）被丢弃，换「续期落库提前到 sess 检查前」的最小注入后转红。发现并修复两个骨架期缺陷：PRAGMA 只作用于连接池首条连接（sweep 撞心跳即 SQLITE_BUSY）；工作树残留的 cleaned 修复首次漏 add（红验 cp 备份保住了它），已补提交 5d7eb9a。
- 下一步唯一动作：card_scope_check、写报告、push。

## 2026-11-05 修复轮（dlg-20261105-152416-d71ba5）

- 当前阶段：fix-round
- 本段结论：merge origin/main（bc3fa38，A3/C2 合入）后适配 callFailed 错误原文格式；修复 draining 返回码（BUSY 可排队，quarantined 仍 DEVICE_UNAVAILABLE，混合时 quarantined 优先）；ARU_CALL_TIMEOUT 非法值启动失败；e2e 轮询改回 --wait、删 waitResourceClean 绕行。`make lint test` 退出码 0。
- 关键决策与已否决方案：归还后的排队授予由 applyReclaimResult 的 pump 驱动，draining→BUSY 让队列天然接上；否决在 acquire 路径加等待。防死锁规则（持有者不排队）与 --wait 共存：TestPartialRelease 的 browser:work 申请换用无持有 token c 验证排队。StateMutexHeld 无消费者已删。红验：表驱动三项 want BUSY got DEVICE_UNAVAILABLE 转红；ARU_CALL_TIMEOUT 注入静默回退转红（want BAD_REQUEST got <nil>）。
- 下一步唯一动作：PR #8 合并后把 sql.Open DSN 解成 sqliteDSN 写法（本轮 origin/main 无 sqliteDSN，保持现状）。

## 2026-11-05 修复轮二（dlg-20261105-164209-6bb111）

- 当前阶段：fix-round
- 本段结论：上轮封存失败于 file_size_gate（lease_test.go 802 行 > 800）。本轮把五个回收相关测试逐字移入新文件 gateway/lease_reclaim_test.go（655/159 行，均远低于闸）；从 origin/card/aru-B1-files 逐字带入 sqliteDSN、isASCIILetter 与 sql.Open("sqlite", sqliteDSN(dbPath))（含 _txlock=immediate 与注释），替换 "file:"+dbPath 拼接，与 PR #8 合并无冲突。`make lint test` 退出码 0，scope check 通过（seq=1 批准 gateway/gateway.go）。
- 关键决策与已否决方案：移动不改内容、不压行（卡面明确）；共享 helper（errCode/startNode/waitFor 等）留 lease_test.go 同包引用；DSN 测试在 PR #8，本卡不加。否决顺带修 DSN 行为差异——逐字一致优先。
- 下一步唯一动作：PR #8 合并后确认两处 DSN 实现收敛，无遗留。
