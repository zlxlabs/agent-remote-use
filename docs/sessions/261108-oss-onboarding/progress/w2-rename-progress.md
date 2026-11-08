# w2-rename 进度

## 2026-11-08 开工

- 当前阶段：implementing
- 本段结论：按 #96 把资源名改成带后端。`desktop` → `desktop:agent-desktop`；WebBridge/ego 改为 `browser:<backend>:<profile>[#N]`。旧名无别名。CLI `--desktop` 指向 agent-desktop；`--browser` 必须写 `webbridge:work` / `ego:work#2`，不猜测后端。profile 名沿用现有校验，禁止 `#` `:` `/` `\`。删除 ego/WebBridge 同名 profile 启动约束。
- 关键决策与已否决方案：CLI 不拆 `--webbridge`/`--ego`（MCP 共用一张操作表，一个 `--browser` 旗标对应资源名第二段）。不改协议号：新旧节点 hello 的声明匹配会 hello_reject，不是静默错配。不把 `DeclarationMatches` 做成新接口，只把网关/节点两处重复的模板匹配收到 `lease`（已有两个消费者）。
- 下一步唯一动作：改 decl、解析器、hello 匹配、CLI，并跟着改测试与文档。

## 2026-11-09 代码与测试

- 当前阶段：implementing
- 本段结论：生产路径已按新名改完。CLI 保持 `--browser backend:profile`，不拆 `--webbridge/--ego`。删掉 ego/WebBridge 同名 profile 启动约束。hello 字节、lease_resources 落库、旧名 fail fast 都有测试。profile 名禁止 `#` 和 `:`（WebBridge 现有 `/\:#`，ego 只允许字母数字 `-_ .`）。
- 关键决策与已否决方案：不改协议号。不把 `DeclarationMatches` 做成新接口。测试夹具路径误写成 `adapter/desktop:agent-desktop/` 已改回 `adapter/desktop/`。
- 下一步唯一动作：改 README / deploy / skill / CHANGELOG，然后提交推送并开 draft PR。

## 2026-11-09 文档与收尾

- 当前阶段：implementing
- 本段结论：中英文 README 资源表加了上游链接、deploy 小节列和后端区别；deploy/skill/CHANGELOG Breaking 已跟新名。旧名无兼容。准备提交、推送、开 draft PR（Refs #96）。
- 关键决策与已否决方案：无。
- 下一步唯一动作：commit、push、开 draft PR，写 report.md 过 contract check。

## 2026-11-09 旧名错误码

- 当前阶段：implementing
- 本段结论：新令牌申请旧名走白名单，返回 `UNAUTHORIZED`，不是 `DEVICE_UNAVAILABLE`。后者留给「令牌同时授权旧名和新名、但节点未声明旧名」的网关测试。
- 关键决策与已否决方案：无。
- 下一步唯一动作：提交这处测试预期修正，推送并开 draft PR。

## 2026-11-09 门禁红修复

- 当前阶段：implementing
- 本段结论：WebBridge/ego 生产路径里残留的 `"browser:"+profile` 已改走 `resourcePrefix`/`resourceName`。OnLost 与 cleanup 用新名。ego 的 run_script 测试从误改的 `browser:webbridge:` 改回 `browser:ego:`。本地先跑完整 `make lint test`，全绿再推。
- 关键决策与已否决方案：不调大超时；gateway 卡住是 run_script 打到 WebBridge 声明上等不到。
- 下一步唯一动作：`make lint test` 全绿后提交推送。

## 2026-11-09 本地全绿

- 当前阶段：implementing
- 本段结论：`make lint test` 退出码 0。cmd/aru 68s、gateway 56s，无 FAIL。准备提交推送。
- 关键决策与已否决方案：无。
- 下一步唯一动作：提交、写报告、推送 PR #101。
