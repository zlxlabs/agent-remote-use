# B1-fix3 进度

## 2026-11-05 修复一：节点文件按设备与活动资源授权

- 当前阶段：repairing
- 本段结论：`handleNodeFileGet` 现在要求文件设备等于节点令牌设备、文件资源非空，并且该设备存在未过期且仍持有文件资源的活动租约；真实 HTTP 测试覆盖跨设备拒绝且无内容字节、正确设备活动租约放行、租约归还后拒绝。红验原文：`--- FAIL: TestNodeFileGetRejectsCrossDevice (0.03s)` / `file_test.go:298: GET /v1/node/files/f_d403513e7462bbab5a910708ed73bb29 status=200 want=401 body=device-b-secret-bytes`。
- 关键决策与已否决方案：不只检查设备字段；节点只能在当前设备资源有有效活动租约时拉取；过期租约也用 `lease.CheckUsable` 排除。
- 下一步唯一动作：提交本修复与真实 HTTP 测试。

## 2026-11-05 修复二：文件资源白名单与多资源上传

- 当前阶段：repairing
- 本段结论：删除空资源的设备级白名单降级；单资源文件上传自动绑定资源，多资源上传要求 `resource` 且只能选该租约当前持有的资源；CLI 操作表新增可选 `--resource`，MCP 从同一操作表自动获得参数。HTTP 表驱动测试覆盖缺参、租约外资源、正确资源以及同 User 仅有另一资源白名单时读取/引用拒绝；真实 `aru` E2E 用多资源租约验证缺参 `BAD_REQUEST`、`--resource echo` 上传成功。实现前红验：多资源缺参实际 `status=200 want=400`、传租约外 `desktop` 实际 `status=200 want=400`，且正确资源上传后 `stored resource="" want="echo"`；空资源行读取实际 `status=200 want=401 body=resource-secret`。
- 关键决策与已否决方案：多资源判定基于租约原始资源集合（部分归还后仍要求显式资源），但指定资源必须仍处于活动持有；历史空资源文件按无授权处理，不保留兼容降级。
- 下一步唯一动作：提交本修复、表驱动测试与真实 CLI E2E。

## 2026-11-05 修复三：节点缓存复用前校验 SHA-256

- 当前阶段：repairing
- 本段结论：节点发现租约目录已有目标文件时，会计算本地 SHA-256 与网关 `X-ARU-SHA256` 比较；相同才缓存复用，不同则重新下载并覆盖，下载完成后的既有校验保持不变。红验原文：`file_test.go:270: upstream artifact bytes=[{"out_path" "TAMPERED-CONTENT-123456789"}] want="AUTHENTIC-CONTENT-12345678"`；修复后同大小损坏缓存测试与下载哈希不符 fail-closed 测试通过。
- 关键决策与已否决方案：不再用 Content-Length/文件大小作为复用判据；本地缓存读取/哈希错误直接失败，不绕过校验继续调用上游。
- 下一步唯一动作：提交节点缓存修复及跨边界测试。

## 2026-11-05 完成验证与交付收尾

- 当前阶段：completed
- 本段结论：`make lint test` 退出码 0，`aru-go-cache` 属主为 `1000:1000`，全程构建与测试容器以 UID/GID 1000 运行。三个修复分别独立提交；主审分支 `card/aru-B1-fix3` 已推送。卡面 `--range b615..HEAD` scope 检查报告的是 PR 基线相对主干已有的文件；按本卡 executor commit 范围的 `--commit-range b615..HEAD` 复核为绿，8 个文件均在 Scope-Globs 内。
- 关键决策与已否决方案：未因继承的 PR 基线差异扩大本卡 Scope-Globs；没有创建 PR，也不声称存在 PR 触发的 CI 结果。
- 下一步唯一动作：提交本收尾记录、核实远端 tip 与干净工作区并写报告。

## 2026-11-05 PR #9 错误码格式适配

- 当前阶段：repairing
- 本段结论：按派发要求先 `git fetch origin`，再将 `origin/card/aru-B1-files` fast-forward 合入本分支（不 rebase）；主审 `callFailed` 回传 `CODE: message` 后，节点文件测试原有 7 处纯错误码全等断言已改为精确码或 `CODE:` 前缀判定，另将 1 处 PARTIAL 错误断言收紧为完整字符串相等。针对列出的 7 个测试与全量 `make lint test` 均通过，测试和构建使用 UID/GID 1000。
- 关键决策与已否决方案：只在测试中新增 `errorCodeMatches`，匹配 `got == code` 或 `strings.HasPrefix(got, code+":")`；不使用 `strings.Contains` 匹配错误码，不改生产代码。
- 下一步唯一动作：提交测试和本段进度，推送本分支并写报告。
