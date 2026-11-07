# R32 ego profile 槽位进度

## 2026-11-07 开工

- 当前阶段：implementing
- 本段结论：worktree 干净、基线 `01d2a88`（R31 合并后主干）。整读设计适配器章节与 Success Criteria、R31 WebBridge 槽实现（`adapter/webbridge/slot.go`、`node/adapter_webbridge.go`）、ego 现状（`adapter/ego/ego.go` 约 600 行）后开工。槽逻辑放同包新文件 `slot.go`。
- 关键决策与已否决方案：卡面「slots=1 也注入 `aru.space`」与「现有 ego 测试全部不改仍绿」矛盾：`TestRunScriptUsesExactArgvStdinAndCopiesTemplate` 逐字节断言 wrapper 前缀，注入 space 必然改变该字节。按卡面「给执行器的一条要求」处理：以目标段为准（slots=1 也注入），仅更新该测试 prefix 断言一行，偏差写入 report.md。
- 下一步唯一动作：写 `slot_test.go` 失败测试与可编译骨架，跑红后提交。

## 2026-11-07 槽位实现与注入红验

- 当前阶段：implementing
- 本段结论：骨架+失败测试 `3b19c47`（8 个测试全红且为断言失败）；实现 `e97b70b` 后 `adapter/ego` 与全量 `go test -race -count=1 ./...`、`make lint` 绿。三处最小注入红验（真修复已提交后改判据行、只还原该行）：① `OpenSlots` 槽数谓词改字面量 1 → `slot_test.go:89: slots=2 opened [browser:work#1]`；② space 注入改空串 → prefix 测试与 `slot_test.go:127` 期望-实际对比红；③ monitor 通知改 `resourceName(0)` → `slot_test.go:332: lost notifications=map[browser:work#1:L1:true browser:work#1:L2:true]`。还原后复绿。
- 关键决策与已否决方案：`slotState{callMu, leaseID}` 每槽一把串行锁、共享 `calls` 表供跨槽 CancelCall；归还按「清空间（listTaskSpaces→finish→确认）→ 最后持有者才关实例」两段；slots=1 与今天路径逐字保持（Browser.close+杀树）。容器内 `go build` VCS stamping 失败为环境继承红，`make lint`/`make test` 在本机 docker 下绿。否决了在 `Invoke` 里加槽参数（会改 node 调用链）——以 Slot 包装转发。
- 下一步唯一动作：节点注册 Slot、e2e 测试与文档。

## 2026-11-07 节点注册与 e2e

- 当前阶段：implementing
- 本段结论：`attachEgo` 改为登记 `OpenSlots` 的槽对象（slots=1 也走 Slot 包装，resource 不变）；`node/adapter_ego_test.go` 类型断言从 `*ego.Adapter` 改为 `*ego.Slot`（注册结构变化的必然结果，与 R31 WebBridge 同理）。新增 `cmd/aru/ego_slots_e2e_test.go` 两个端到端：两租约并发共享单实例、各自 `aru.space`、归还逐槽清空间、最后归还关实例；超时只杀客户端、杀实例后两槽 quarantined。`./node/ ./cmd/aru/` `-count=1` 绿。
- 关键决策与已否决方案：e2e 令牌额外授权裸 `browser:work` 以对齐 webbridge slots e2e 的 NOT_FOUND 断言（白名单先于资源存在性检查，否则 UNAUTHORIZED）；fake_cli.sh 新增 `EGO_CLI_STDIN_LOG`（append 全部调用脚本）与 `EGO_FAKE_SPACES`（空间目录文件）+ `EGO_CLEAN_FAIL` 注入，均在未设 env 时无行为变化。
- 下一步唯一动作：文档（deploy.md、SKILL.md）与收尾。

## 2026-11-07 预算压缩与收尾

- 当前阶段：implementing（待验收）
- 本段结论：首次全量 diff 935 行超 hard 800；压缩至预算口径 799（`git numstat` ins+del 合计且排除 `docs/sessions/`，progress 文件不计入）。压缩手段：合并同 fixture 测试场景（space 注入并入串行锁测试、超时并入丢失通知）、抽 `must(t, err)` helper 消重复错误块、紧凑化 fake_cli.sh 分支；未删除任何卡面要求的行为断言。`card_scope_check.py` 11 文件全部命中 Scope-Globs；`make lint`、`make test` 退出码均 0。
- 关键决策与已否决方案：否决删除 NOT_FOUND 与清理失败隔离等断言（锁定决策/行为验收覆盖），改为结构去重。否决删除 `TestOpenSlotsResourceNames`（红验①引用它的红输出已存档）。gofmt 会强制展开单行 if 体，单行化策略对 Go 文件无效，改用 helper 抽取。
- 下一步唯一动作：push 分支并写 report.md。

## 2026-11-07 第 1 轮审查修复

- 当前阶段：fixing（审查反馈轮）
- 本段结论：必修 1 修复——`finishLeaseSpaces` 清理脚本改为 `await (await taskSpace(n)).finish({ keep: [] })`（ego.go:582）；`TestSlotReleaseFinishesOnlyOwnSpaces` 清理脚本断言追加 `await (await taskSpace(` 与 `.finish(` 形状条件锁死。TDD 红（修复前 `slot_test.go:207: cleanup script stdin=...` 断言失败）+ 提交后二次注入红（`slot_test.go:206` 同型断言失败），只还原被改的那一行后复绿。必修 2：开非草稿 PR。`make lint`、`make test` 退出码 0。
- 关键决策与已否决方案：测试锁选 slot_test.go 断言假 CLI 实际收到的 stdin 脚本形状（审查者建议的更优做法），不改假 CLI（省预算且不重复覆盖）。预算等量削减：fake_cli.sh stdin log 块单行化、删两条冗余注释，预算 799→798。
- 下一步唯一动作：push、开 PR、写 report.md。
