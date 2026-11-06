## 2026-11-06
- 当前阶段：implementing
- 本段结论：部署指南、README 与 systemd 模板完成；容器内部署冒烟、`make lint test` 通过。
- 关键决策与已否决方案：systemd 的监听地址和数据目录从必需 EnvironmentFile 显式读取，不设默认值；不加自动重启策略。
- 下一步唯一动作：跑 scope 检查并提交。
