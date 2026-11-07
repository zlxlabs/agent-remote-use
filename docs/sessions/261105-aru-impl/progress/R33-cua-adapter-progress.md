# R33 cua 适配器进度

## 2026-11-07 开工

- 当前阶段：implementing
- 本段结论：worktree 干净、基线 `01d2a88`（与卡面 Base commit 一致）。已整读调研报告（接口事实按其 1.2/1.3/1.5/5.1 节）、设计文档 Constraints/适配器表/Success Criteria、骨架六处接缝。开始按声明→适配器→节点→e2e 顺序落码，每单元独立提交。
- 关键决策与已否决方案：卡面「非目标」禁止改 `docs/designs/`，但目标第 10 条与 Scope-Globs 都明确要求改该文件两处——按 Scope-Globs（唯一修改授权）与目标段执行，矛盾记入报告。click 不放行 `from_zoom`/`capture_id`/`x,y`（依赖未开放的 zoom 与坐标点击），是对卡面白名单的收窄而非放宽。`timeout_ms` 不放行（报告 2.2「首期不要照搬暴露整个上限」），上游默认 1000ms。
- 下一步唯一动作：提交声明包，写 adapter/cua 配置与核心实现。

## 2026-11-07 适配器与节点接线完成

- 当前阶段：implementing
- 本段结论：声明、配置、适配器、节点接线、e2e 全部落码且各自独立提交；`adapter/cua` 单元测试、node attacher 测试、`TestCuaE2E`（session 注入、截图上传下载、归还 end_session）全部绿。上游 `cua-driver-rs-0.41.2-linux-x86_64` 发布包已下载并核对官方 checksums.txt（包 SHA-256 `da11b0ad…ae4b86`），`--version/--help/call --help/list-tools/describe×10` 真实输出已录进 `adapter/cua/testdata/`。
- 关键决策与已否决方案：真实 Linux schema 的 `get_window_state` 只必需 `pid`，与报告表（`pid!,window_id!`）不一致——按设计卡保持双必需（更严），差异录进 testdata/README 与声明注释，真机后由主脑裁决。修复了 upstreamErrorCode 多包一层 `error` 键导致取不到上游错误码的 bug（单元测试抓出）。e2e 曾报 end_session 未记录，实为测试轮询未按 `tool json` 切分（argv 证据在 Fatalf 输出中确认上游链路正常）。
- 下一步唯一动作：提交 testdata 与设计文档两处，做最小注入红验。

## 2026-11-07 红验与收尾验证

- 当前阶段：verifying
- 本段结论：两个最小注入红验均转红且只还原被改那一行（`cp` 备份对照，未用 stash）：①`exitError` 的 `code == 2` 判据删去后 `TestInvokeExitCodes/exit_2_is_bad_request` 红 `err=TOOL_UNAVAILABLE: cua-driver exit=2 stderr_bytes=13 want BAD_REQUEST`；②`BindSession` 拒绝判据字段改成 `session_marker` 后双包红 `agent session err=<nil>`。还原后 diff 与备份逐字节一致、测试复绿。收尾 `make lint` exit 0，`go test -race -count=1 ./...` exit 0（含 `adapter/cua`、`cmd/aru`、`adapter/desktop` 未改仍绿），scope check 11 个变更文件全部匹配。
- 关键决策与已否决方案：无。
- 下一步唯一动作：写报告并推送。
