# g1-docs 进度

## 2026-11-11 设计与手册落盘

- 当前阶段：implementing
- 本段结论：按锁定决策改了设计表 macOS 行、同机段落和典型画像；新增 ADR 0001 与本会话 DESIGN-note。README / deploy 中英同步：两机短路径为典型入口，Linux systemd 仍为 24 小时推荐，合盖写丢租约，远程节点不用 `127.0.0.1`。
- 关键决策与已否决方案：前台 `gateway run` 即可跑通，不做安装命令、不做网关 LaunchAgent 模板。否决 Web 控制台、`aru gateway install`、一键回显 onboarding、令牌 `--out`、把同机借本机桌面当推荐默认。
- 下一步唯一动作：提交、过 report 契约、push、开 draft PR。
