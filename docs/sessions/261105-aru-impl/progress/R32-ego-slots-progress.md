# R32 ego profile 槽位进度

## 2026-11-07 开工

- 当前阶段：implementing
- 本段结论：worktree 干净、基线 `01d2a88`（R31 合并后主干）。整读设计适配器章节与 Success Criteria、R31 WebBridge 槽实现（`adapter/webbridge/slot.go`、`node/adapter_webbridge.go`）、ego 现状（`adapter/ego/ego.go` 约 600 行）后开工。槽逻辑放同包新文件 `slot.go`。
- 关键决策与已否决方案：卡面「slots=1 也注入 `aru.space`」与「现有 ego 测试全部不改仍绿」矛盾：`TestRunScriptUsesExactArgvStdinAndCopiesTemplate` 逐字节断言 wrapper 前缀，注入 space 必然改变该字节。按卡面「给执行器的一条要求」处理：以目标段为准（slots=1 也注入），仅更新该测试 prefix 断言一行，偏差写入 report.md。
- 下一步唯一动作：写 `slot_test.go` 失败测试与可编译骨架，跑红后提交。
