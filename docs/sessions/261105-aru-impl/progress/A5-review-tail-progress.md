# A5-review-tail 进度

## 2026-11-05 开工

- 当前阶段：implementing
- 本段结论：worktree 干净、基线 `fbf694d`，设计 Recommended Approach / 租约 / 回收 / 文件通道 / Success Criteria 已整读。十八项主审 finding 逐项定位到源码，按依赖排序：先 store 的 LOST 改写（第 3 项，是第 2 项的前提），再逐项一 commit。
- 关键决策与已否决方案：第 2 项「中止结果走专用字段」落为 reclaim_result 新增 AbortedResult 结构（Status 字段已被回收状态占用）；第 17 项落为 saveReleased 时把租约绑定文件的 expire_at 重锚到 released_at+7 天（写入时锚 ExpiresAt 保留为下界，续期超出原 ExpiresAt 的窗口由重锚覆盖）。
- 下一步唯一动作：第 3 项失败测试 + 修复 + commit。

## 2026-11-05 前七项

- 当前阶段：implementing
- 本段结论：第 3（LOST 改写）、2（aborted_result 专用字段）、4（clear 报 pending）、
  5（完整调用标识定位）、7（错误补 call_id）、8（倒计时拒绝不入记录，注入红验通过）、
  6（drain 整体截止，注入红验通过）已各自一 commit，gateway/node 全绿。
- 关键决策与已否决方案：第 8 项按 testing 型 finding 只加断言不改行为，红验用
  去掉倒计时闸的注入；第 6 项旧实现与截止语义等价（仅 select 竞态窗口不同），
  红验用推远截止的注入锁新不变式。第 6 项红验时误用 git checkout 还原带未提交
  修复的文件，已重落修复并立即 commit（已记入报告踩坑）。
- 下一步唯一动作：第 13 项空标签选择器 BAD_REQUEST。

## 2026-11-05 全部十八项完成

- 当前阶段：收尾
- 本段结论：十八项全部落地，16 个 commit（14+15 同一 prepareExec 重写共享
  一个 commit），`make lint` 与 `make test` 退出码均 0。第 12 项核对结论：
  实现与设计一致（混合租约丢 profile 只释放该资源行并隔离、桌面继续持有、
  唯一资源租约判丢失 webbridge_lost、隔离不被重探活清除），测试锁定 + 注入
  红验（整租约判死形态转红），无代码改动。
- 关键决策与已否决方案：第 16 项旧实现在 Go 1.25 下不是 panic 而是 10s
  兜底后带 nil ProcessState 风险返回，红验改为断言 5s 返回窗口；第 11 项
  channel 改互斥队列（生产者永不阻塞 + 失败放回队首保序）；第 2 项新增
  proto.AbortedResult 线格式字段（第二个消费者是网关 applyReclaimResult 与
  回收证据）。
- 下一步唯一动作：scope check、report 契约检查、写 report.md。
