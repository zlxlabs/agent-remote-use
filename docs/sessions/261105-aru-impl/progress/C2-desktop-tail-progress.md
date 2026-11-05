# C2-desktop-tail 进度存档

## 段 1（commit 31abbb7：adapter/desktop Health 收紧 + 上游错误原文）

- 当前阶段：implementing（finding correctness-health-treats-empty-list-as-ok + correctness-run-error-discards-upstream-output 的 adapter 侧已落，单测绿已提交）
- 本段结论：Health 严格解析 list-windows（缺 windows 数组/条目缺 id=非预期输出，判 PERMISSION_MISSING 不判健康）；空列表结合会话判定，仅确认交互会话才健康，非交互/无法确认判 DEVICE_UNAVAILABLE；run() 非零退出把 stderr/stdout 原文（4KiB 截断）编进 proto.Error.Message。红验：判据行改坏后 TestHealthEmptyListNeedsInteractiveSession 报 `nil probe: err=<nil>`，TestRunErrorKeepsUpstreamOutput 报 `upstream output lost`，均还原。
- 关键决策与已否决方案：SessionInteractive 用 `func() (bool, error)` 三态注入（nil/error=无法确认→判不可用）；否决把空列表判据放在 node 包 Evaluate 里做——finding 针对的是 Health 本身，doctor/cmd 直调 Health 的路径必须同样收紧。
- 下一步唯一动作：node 会话判定接缝改造（SessionState + WTS/darwin 实现）。

## 段 2（commit 3e30639：node 会话判定 + 错误原文过线）

- 当前阶段：implementing（finding correctness-session0-only-zero + finding 3 的 wire 段已落，make lint test 全绿已提交）
- 本段结论：Probe 接缝 SessionID→SessionState{ID,Interactive}；windows 用 WTSQuerySessionInformationW 查连接态（无 cgo），darwin 用 launchctl managername 区分 Aqua/System（真机验证归 E-T5），其余平台保持骨架占位；Session 0、断开（ID=3 非交互）、SSH、判定源报错一律 DEVICE_UNAVAILABLE。callFailed 把 pe.Error()（CODE: message）放回 wire。红验：`if !ss.Interactive` 改 `if false` 后三个子用例全红（含 windows_disconnected ID:3）；callFailed 改回 pe.Code 后 TestSessionStateErrorUnavailable 报 `probe error not carried`。均还原。
- 关键决策与已否决方案：wire 传原文选择复用 WSMessage.Error 单字段（CODE: message 格式，proto.Error.Error() 同构），否决新增 error_message 字段——那要动 proto+gateway 存储+调用方三层，gateway 是并行卡共用的高风险区。node/node.go、node/adapter_desktop.go 走在途申请（seq=1、2 均 approved）。波及的错误码精确断言全在卡内 scope 文件里，已同步改 HasPrefix。
- 下一步唯一动作：写 report.md 并收尾（scope check 已绿）。
