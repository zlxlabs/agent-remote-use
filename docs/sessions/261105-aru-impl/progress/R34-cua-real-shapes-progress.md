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

## 2026-11-07 错误映射与归还确认按真实形状落地

- 当前阶段：implementing
- 本段结论：`adapter/cua` 测试改为回放 `testdata/macos-0.41.2/` 真实字节
  （假 CLI `cat` 录制文件、退出码取自 `.rc`）：refusal.code 映射（BAD_REQUEST/
  TOOL_UNAVAILABLE）、顶层 code 映射 NOT_FOUND、纯文本 stdout 不回显、成功
  原样透传、`effect:unverifiable` 照常成功；`CleanupSession` 改为有界确认
  循环（10 秒上限、500ms 间隔、可注入时钟与暂停点），pending 两次后成功与
  持续 pending 超时（21 次调用恰 10 秒）均有测试。新增
  `TestWhitelistMatchesMacSchema` 机械核对白名单与 Mac describe schema 的
  类型/枚举（结论：无冲突，set_value.delivery_mode 是记录在案的并集参数）。
  `make lint`、`make test` 全绿。
- 关键决策与已否决方案：错误信息只带 code+hint、message 原文不回显；
  session_cleanup_pending 不映射 NOT_FOUND（定位失败才映射，漏出按通用
  TOOL_UNAVAILABLE）；R33 的「退出 0 + effect=refused」分支保留（拒绝不当
  成功的保险，真机无此形状录制）；退出 0 但无 active 字段按 INTERNAL
  fail fast，不进确认循环。
- 下一步唯一动作：最小注入红验两处（refusal 映射判据、归还确认判据）。

## 2026-11-07 闸与绕过：file-size 闸拦截，测试拆分同级文件

- 当前阶段：implementing
- 本段结论：首次提交被 file_size_gate_block 拦下（cua_test.go 718→1008 超
  800 行上限），按守卫自带建议做机械处置：新增测试（录制回放、schema 对齐、
  归还确认）拆到同包同级 `cua_recordings_test.go`（354 行），cua_test.go
  回落 673 行。期间一次 python 切片索引用错造成文件重复块，已从 HEAD 还原
  重做，未产生脏提交。拆分后 make lint、make test 复绿。
- 关键决策与已否决方案：未绕闸、未上调基线。
- 下一步唯一动作：提交本里程碑，做最小注入红验。

## 2026-11-07 红验与端到端

- 当前阶段：implementing
- 本段结论：两处最小注入红验均转红且只还原被改那一行（cp 备份，未用
  stash）：①refusal 判据 BAD_REQUEST→TOOL_UNAVAILABLE 后三个用例红
  「err=TOOL_UNAVAILABLE: cua-driver refused invalid_arguments; hint: …
  want BAD_REQUEST」；②CleanupSession 的 active:false 判据反转后三个子测
  红「TOOL_UNAVAILABLE: cua-driver session cleanup still pending after
  10s」。e2e 新增两条：pending 两次后归还成功（断言 3 次 end_session argv
  带本租约会话、资源回可用可再申请）、持续 pending 超时后 desktop 进
  quarantined。TestCuaE2E 全部通过。
- 关键决策与已否决方案：status 只列异常状态资源（available 不出现），
  「归还成功」的 e2e 判据改为行为验收——同一设备能再次申请 desktop。
- 下一步唯一动作：docs/deploy.md 与 skills/aru/SKILL.md 文档两处。

## 2026-11-07 部署与技能文档

- 当前阶段：documenting
- 本段结论：docs/deploy.md 新增「cua-driver 桌面后端（可选）」节（Mac 安装
  固定版本 tar.gz、checksums 核对、ditto/codesign/lsregister、telemetry
  disable、permissions grant/status、cua.json 接入与回退；Windows 引用上游
  文档并注明未实测）。skills/aru/SKILL.md 在「操作桌面」下补 cua 要点
  （markdown 树与 `<snapshot_id>:<行号>` token、tree_format elements、
  unverifiable 必须读回确认、后台组合键拒绝且不自动切前台、type_text 插入
  光标处、平台参数差异）。decl.go 陈旧的录制文件指引改指新位置。lint/test
  全绿。
- 关键决策与已否决方案：Mac 包内二进制路径无法在本环境解包核实（下载超
  时），文档写「以 tar -tZf 看到的包内布局为准」，不虚构精确路径。
- 下一步唯一动作：收尾全量 make lint test、scope/budget 检查、写报告。

## 2026-11-07 审查修复：被 .gitignore 静默忽略的 .out 录制

- 当前阶段：fixing（R34 第 1 轮审查反馈）
- 本段结论：根 `.gitignore` 的 `*.out` 静默吞掉 15 个录制文件（10 份
  describe、call_help、list_tools、version、shot_badpath、bad_json），
  本地绿而 PR #67 CI 红（干净检出缺 fixture）。`git add -f` 逐个加入并
  在 testdata/README.md 写明此坑；验证改在干净检出（git clone 本分支到
  /tmp）跑 make test。
- 关键决策与已否决方案：不改根 `.gitignore`（不在本卡 Scope）；否决
  `git stash -u` 对照（#2636 禁用），改用克隆验证。
- 下一步唯一动作：干净检出 make test 后提交推送。
