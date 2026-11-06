## 2026-11-06
- 当前阶段：implementing
- 本段结论：部署指南、README 与 systemd 模板完成；容器内部署冒烟、`make lint test` 通过。
- 关键决策与已否决方案：systemd 的监听地址和数据目录从必需 EnvironmentFile 显式读取，不设默认值；不加自动重启策略。
- 下一步唯一动作：跑 scope 检查并提交。

## 2026-11-06 门禁修订
- 当前阶段：implementing
- 本段结论：合并了 PR #41 与 PR #40；按 release workflow 和 `make dist` 确认六个平台资产、校验文件及节点脚本名称。
- 关键决策与已否决方案：响应 major finding 添加 tailscaled 启动依赖和 5 秒失败重启；Windows ARM64 节点与上游 agent-desktop ARM64 支持均标为未验证。
- 下一步唯一动作：重跑验证、完成 finding 回执并提交。

## 2026-11-06 门禁修订验证
- 当前阶段：implementing
- 本段结论：`make lint test` 与 `make dist VERSION=0.1.0` 通过；六个资产校验和、版本输出及 systemd 单元静态校验通过。
- 关键决策与已否决方案：PR #40 已合入当前 main，Docker 链接目标存在；保持卡面路径不变。
- 下一步唯一动作：提交并推送本轮修复，完成报告回执。
