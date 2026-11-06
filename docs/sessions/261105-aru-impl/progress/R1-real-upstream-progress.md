# R1 真机首轮缺陷进度

## 2026-11-06 上游窗口输出

- 当前阶段：implementing
- 本段结论：`parseWindowIDs` 现在按真实 `list-windows` 契约读取 `data`，假上游窗口样本同步到 `agent-desktop` 1.0.2 形状，相关错误路径与适配器测试通过。
- 关键决策与已否决方案：不兼容保留旧 `windows` 键；缺少 `data` 或字段形状错误仍 fail fast。
- 下一步唯一动作：给 agent-desktop 子进程的 macOS 启动命令增加可注入平台的断言测试。
