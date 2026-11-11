# agent-remote-use-20261111-113-cleanup 进度

## 2026-11-11 对照 C/D 清理与失败日志

- 当前阶段：implementing（待验收）
- 本段结论：多槽归还改为先关掉本租约 `pages()` 再 `finish({keep:[]})` 再 list；同名空间无论 ownership 仍在即失败，错误带 CLI stderr。假上游用录制 `listTaskSpaces` JSON 真正执行 stdin JS：有页 finish 只改 ownership=user（对照 C），关完页再 finish 空间消失（对照 D）。网关 ReclaimOK+FailedResources 点名失败资源和原因。
- 关键决策与已否决方案：close 只作用于 name 匹配 `aru-<leaseID>` 的空间页面，不 claim、不关 id=0 空名 user 空间。否决 grep -v 删行、臆造 Page.openedBy、放宽隔离。
- 下一步唯一动作：提交、开 draft PR `Refs #113`，等验收预检红验。
