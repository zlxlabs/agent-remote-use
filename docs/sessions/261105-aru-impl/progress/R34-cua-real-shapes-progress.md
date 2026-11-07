# R34 cua 真实形状修正进度

## 2026-11-07 开工与录制入库

- 当前阶段：implementing
- 本段结论：worktree 干净、基线 `ec33513`（与卡面 Base commit 一致）。已整读
  `adapter/cua`（cua.go/config.go/decl/cua_test.go）、`node/adapter_cua.go`、
  回收清理链（`reclaim_engine.go` 的 cleanupResource/quarantine）、issue #65
  正文与两条评论、设计文档适配器表与 Success Criteria。Mac 真机录制 59 个文件
  复制进 `adapter/cua/testdata/macos-0.41.2/`，复制前后各做一次脱敏扫描
  （`/Users/`、`/home/`、用户名、主机名、token 字面量），无命中。
- 关键决策与已否决方案：卡面 Diff-Lines-Target 400 / Hard 800 与目标第 1 条
  「复制整个录制目录」直接冲突——录制共 1878 行，仅此项即超 Hard。按卡面
  「给执行器的一条要求」在 report.md 显式提出，不默默改录制内容（压缩/裁剪
  都构成「自己改内容」）；代码侧尽量精简不放大差值。
- 下一步唯一动作：按真实录制重写 adapter/cua 错误映射测试（先红后绿）。
