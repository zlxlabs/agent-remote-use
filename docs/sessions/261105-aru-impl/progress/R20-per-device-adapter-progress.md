# R20 按设备和资源查询适配器声明

## 2026-11-07 初始核查与红验

- 当前阶段：implementing
- 本段结论：工作树干净，基线为 `c395de6`。已整读 ego 设计原文副本源、权威设计的适配器章节与全部 `Success Criteria`，并将 ego 设计按字节复制到会话文档；节点 `abortable` 的 `browser:*` 不匹配缺陷由断言失败测试确认。
- 关键决策与已否决方案：无
- 下一步唯一动作：实现 hello 的资源到声明名映射，并让网关声明查询只走设备会话映射。

## 2026-11-07 per-device 声明路由落地

- 当前阶段：implementing
- 本段结论：节点 hello 上报由 `AdapterDecl.Name` 生成的资源映射；网关在握手验证后保留设备映射，工具、能力、超时、审计、文件字段及调用校验均经设备+资源声明查询。两台假节点同名浏览器资源的真实 `aru` CLI E2E 和 `make lint`、`make test`（race）通过。
- 关键决策与已否决方案：节点回收直接从资源对应 Invoker 读取声明，不再维护第二份 `Config.Decls`；设备离线时保留最后一次有效上报，重连再更新，未上报资源不全局回退。
- 下一步唯一动作：提交已验证实现，然后做 per-device 查询最小注入红验并恢复。

## 2026-11-07 最小注入红验与收尾

- 当前阶段：implementing
- 本段结论：将查询入口的一行设备索引临时固定为 `device-a` 后，真实 `aru` E2E 因 device-b 收到 test-adapter-a 工具而断言失败（exit 1）；只还原该行，最终 `make lint test` 通过。
- 关键决策与已否决方案：更正上一段：保留骨架既有 `Config.Decls`，由节点已挂载适配器的 `AdapterDecl` 派生并供 `abortable` 使用；没有新增第二份资源映射名单。
- 下一步唯一动作：运行 scope check，提交进度与报告并推送。
