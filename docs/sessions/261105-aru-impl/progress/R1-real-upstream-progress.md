# R1 真机首轮缺陷进度

## 2026-11-06 上游窗口输出

- 当前阶段：implementing
- 本段结论：`parseWindowIDs` 现在按真实 `list-windows` 契约读取 `data`，假上游窗口样本同步到 `agent-desktop` 1.0.2 形状，相关错误路径与适配器测试通过。
- 关键决策与已否决方案：不兼容保留旧 `windows` 键；缺少 `data` 或字段形状错误仍 fail fast。
- 下一步唯一动作：给 agent-desktop 子进程的 macOS 启动命令增加可注入平台的断言测试。

## 2026-11-06 macOS 子进程启动层

- 当前阶段：implementing
- 本段结论：darwin 节点现在经 `/bin/zsh -c 'exec "$0" "$@"'` 启动上游；平台可注入测试覆盖 darwin、Windows、Linux，并核对含空格路径的完整 argv。
- 关键决策与已否决方案：脚本常量固定，二进制路径与参数只作为位置参数传递；非 macOS 保持直接执行。
- 下一步唯一动作：改为支持 `--token` 优先、`ARU_TOKEN` 补充的节点令牌来源。
