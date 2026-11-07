# R31 WebBridge profile 槽位进度

## 2026-11-07 开工

- 当前阶段：implementing
- 本段结论：worktree 干净、基线 `119014a`。整读设计 Recommended Approach 的租约/适配器/WebBridge 规则与 Success Criteria 后开工。先加 `slots` 配置与槽资源命名，再挂轻量槽对象复用同一守护进程。
- 关键决策与已否决方案：`slots` 用 `*int` 区分缺省（nil→1）与显式 0（非法 fail fast），避免把 0 静默当成 1。`ProfileFromResource` 拒绝 `#`；槽名走 `SlotNameFromResource`。否决在 aru 里重造多持有者模型。
- 下一步唯一动作：写入 `slots` 校验、槽对象、节点登记与失败测试。

## 2026-11-07 槽位实现与测试绿

- 当前阶段：implementing
- 本段结论：profile 可选 `slots`（`*int`，缺省 1，非法 fail fast）；`slots>1` 登记 `browser:<p>#1..N` 且共用一个守护进程。单元测试与 `TestWebBridge*` e2e（含新 slots 用例）`-count=1` 通过。现有缺省 WebBridge 测试未改且绿。
- 关键决策与已否决方案：`ProfileFromResource` 拒绝 `#`，槽名走 `SlotNameFromResource`（session binder 用槽名）。否决把 `slots=0` 静默当成 1。否决网关挑槽。Slot 包装层的第二消费者是节点 invoker 表与槽测试。
- 下一步唯一动作：提交后做 OpenSlots 槽数谓词的最小注入红验。

## 2026-11-07 OpenSlots 红验

- 当前阶段：implementing
- 本段结论：已提交真修复 `fe7bdf5` 后，把 `OpenSlots` 的 `n <= 1` 改成 `n <= 2`（只改这一行谓词）。`TestOpenSlotsNamesAndBindSession` 断言失败：`slot_test.go:95: slots=2 resources=[browser:work]`。已只还原该行，测试复绿。scope check 通过。
- 关键决策与已否决方案：无。未用 stash，未整文件 checkout。
- 下一步唯一动作：写报告并 push。
