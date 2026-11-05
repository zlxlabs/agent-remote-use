# A4-selector 进度

## 2026-11-05 设备元数据写入

- 当前阶段：implementing
- 本段结论：迁移 `0120_device_selector.sql` 给 devices 加 platform/tags 列；`admin device add` 写入并回显，标签逗号分隔存储、写入校验无逗号/空白/首尾空白。commit `423d8ce`。
- 关键决策与已否决方案：insertDevice 签名不动，新增 setDeviceMeta（UPDATE）——避免破坏 Scope 外 `gateway/lease_test.go:496` 的现有调用点；与仓内 insertToken+insertDevice 既有两步非原子风格一致。否决了改 insertDevice 签名（需越界改测试）。
- 下一步唯一动作：选择器入口 handleLeaseAcquire 重构。

## 2026-11-05 选择器三态

- 当前阶段：implementing
- 本段结论：handleLeaseAcquire 改为候选遍历：selectorCandidates（名字精确/平台相等/标签全包含 AND）→ 授权过滤 → 名字序取第一台可立即授予；全忙 BUSY（--wait 排队到第一台忙设备）；全部 offline/quarantined DEVICE_UNAVAILABLE；无匹配 NO_MATCH；候选全不在白名单 UNAUTHORIZED。单设备路径行为不变（TestAcquireDeviceSelector 的 NO_MATCH 契约保留）。红验：store.go 平台过滤判据注入 `false &&` 后 `platform=windows got mac1 want win1` 转红（断言对比型），已还原。commit 2 落盘。
- 关键决策与已否决方案：授权未覆盖的候选不参与匹配（等同未匹配），全部被过滤报 UNAUTHORIZED 而非 NO_MATCH——卡面未写授权与选择器交互，取「在你有权限的设备里选一台匹配的」语义，报告已申报。多设备全忙 + --wait 排队到第一台忙设备（名字序），非多队列同时监听——设备级 FIFO 队列的最小延伸，次优性记录在报告。
- 下一步唯一动作：E2E（真实 CLI --platform 申请、调用、归还）。

## 2026-11-05 E2E 与接缝联动

- 当前阶段：implementing
- 本段结论：TestE2ESelectorPlatformTag 全过（--platform/--tag 申请、调用断言假上游收到的 params、归还、三态、忙跳下一台），-count=3 连跑稳定，无子进程残留。make lint / make test（-race 全量）退出码 0。接缝联动一处：mcp_test.go resp2 锁死的 MCP 错误表达层随 device 从 Required 变三选一而变化，scope-request seq=1 已批准后更新。
- 关键决策与已否决方案：E2E 用 waitAvailableAgain 处理归还后 draining 窗口（归还触发回收、互斥延续到清理完成，立即重申请撞 BUSY 是设计行为不是 bug）。
- 下一步唯一动作：scope check、写报告。
