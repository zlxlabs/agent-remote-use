# R19 MCP 工具对齐进度

## 2026-11-06 位置参数、文件与 device_tools

- 当前阶段：implementing
- 本段结论：MCP schema/coercion 已包含位置参数，`file_get` 具备小图片内联与其他文件安全落盘；`device_tools` 已接入操作表和按资源白名单授权的只读路由。针对位置参数、固定工具名单、超限图片与真实 stdio 响应的测试均通过，`make lint test` 通过。
- 关键决策与已否决方案：当前适配器声明没有单工具参数 schema；`device_tools` 从网关声明读取适配器级开放 JSON object schema，不在 client 重复定义。新增声明字段及适配器声明路径的 scope 批准 seq=1、2。
- 下一步唯一动作：提交本段已验证实现，再做最小注入断言红验并运行最终 `-count=1` 全量测试。

## 2026-11-06 红验与收尾复核

- 当前阶段：implementing
- 本段结论：最小注入只反转 `mcpInputSchema` 的位置参数条件，测试按预期以属性/required 断言失败，随后恢复原行；`make lint test` 与 `go test -race -count=1 ./...` 均通过，scope 检查通过。
- 关键决策与已否决方案：仅改判据所依赖的一个条件并恢复该行；没有使用 stash、绕过守卫或修改测试断言。
- 下一步唯一动作：写入最终报告并核对工作区干净。

## 2026-11-06 device_tools 字段级 schema 修正

- 当前阶段：implementing
- 本段结论：`AdapterDecl.Schema` 已迁移为逐动作 `ActionDecl.InputSchema`；desktop、exec、echo 绑定测试和桌面字段 stdio e2e 通过，webbridge 只声明可由现有代码/测试证实的 `navigate.url` 与 `upload.files`。
- 关键决策与已否决方案：desktop 当前 `tools` 表实际列出 11 个动作（任务说明写 12）；按实际表做等集绑定，不虚构动作。无证据的 webbridge 参数保持空 properties 和 `additionalProperties:true`。
- 下一步唯一动作：提交已通过实现后进行 schema 绑定最小注入红验并运行 `-count=1` 全量测试。
