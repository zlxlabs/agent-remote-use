# R27 Mac 固定本地签名进度

## 2026-11-07 开工

- 当前阶段：implementing
- 本段结论：worktree 干净、基线 `2e6bc362a480096a9af47b364f3f90b9959a0cc0`。已整读设计 Success Criteria 反例 19、Mac 启动链、`healthProbeFailure`、doctor 与 resource-gate e2e。先改 `-25211` 分类，再补 request-permissions 与签名脚本。
- 关键决策与已否决方案：沿用已录制的 `surface_read_retry_safe.json`（含 `ax_error=-25211`）作为授权不匹配用例；其它 `ax_error` 加 `retry=safe` 仍走 `TOOL_UNAVAILABLE`。否决改 `exec aru node` 启动方式。
- 下一步唯一动作：写 `-25211` 表驱动失败测试并改 `healthProbeFailure`。

## 2026-11-07 -25211 分类与签名脚本骨架

- 当前阶段：implementing
- 本段结论：`surface_read` 且 `ax_error=-25211` 判 `PERMISSION_MISSING`（授权对不上当前程序），其它 `surface_read`+`retry=safe` 仍 `TOOL_UNAVAILABLE`；`DesktopOnly` 不变。resource-gate e2e 期望改为 `permission_missing`。签名脚本与 `aru-node.zsh` 注释已落盘，`zsh -n` 通过。
- 关键决策与已否决方案：沿用已录制 fixture 作为 -25211 用例，其它 ax_error 内联 JSON。否决改 `exec` 启动方式；钥匙串搜索列表退出时恢复原值，不写死 login。
- 下一步唯一动作：提交本段并补 `request-permissions`。

## 2026-11-07 request-permissions

- 当前阶段：implementing
- 本段结论：`aru node request-permissions --data-dir` 解析 agent-desktop 后由 aru 直接启动 `permissions --request`，stdout JSON 与退出码透传。真实 aru + 假上游锁定 argv。
- 关键决策与已否决方案：不 syscall.Exec（responsible 必须仍是 aru）。不增加 `--desktop-bin`，只按卡面 `--data-dir` 解析。
- 下一步唯一动作：提交本段并更新 deploy.md 与 Makefile `zsh -n`。
