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

## 2026-11-07 部署文档与 lint

- 当前阶段：implementing
- 本段结论：Mac 节点改为 setup → install → 数据目录软链到已签名 agent-desktop → plist `ARU_BIN` 指向 aru-node → request 两次。写明必须先签名后授权；升级只跑 install。`make lint` 增加 `zsh -n`，无 zsh 时打印 skip。
- 关键决策与已否决方案：软链允许（TCC 看真实路径）。不把证书放进登录钥匙串或系统域。Linux 不写假 codesign 测试。
- 下一步唯一动作：红验 `-25211` 分类断言后跑 scope check。

## 2026-11-07 红验与收口

- 当前阶段：implementing
- 本段结论：`-25211` 改成 `25211` 后表驱动断言红：`want PERMISSION_MISSING` 实际 `TOOL_UNAVAILABLE`。request-permissions 改成 `--grant` 后 e2e 断言红：`actual argv="permissions --grant"`。均只还原刚改的那一行。scope check 通过。
- 关键决策与已否决方案：红验不用 `git checkout --` 整文件，不用 stash。
- 下一步唯一动作：写报告、push，不在本进程等 CI。

## 2026-11-07 返工：钥匙串列表解析与 request 退出码

- 当前阶段：implementing
- 本段结论：`parse_keychain_list` 用 sed 抽路径，改搜索列表前空列表/非文件 fail fast。`request` 等到 `last exit code` 不是 `(never exited)` 再 bootout，透传退出码；err 空时不再因 `&&` 退出 1。setup 失败路径由 trap 删除 key.pem/p12/cnf。
- 关键决策与已否决方案：不用 `local path`（zsh 会绑 PATH）。成功路径只靠函数 EXIT trap 恢复，不手动再 restore 一遍。否决假 codesign/launchctl 测试。
- 下一步唯一动作：提交、红验旧解析、push 一次并等 PR #58。
