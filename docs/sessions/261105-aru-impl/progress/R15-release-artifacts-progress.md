# R15-release-artifacts 进度

## 2026-11-06 版本命令可测

- 当前阶段：implementing
- 本段结论：先新增真实 CLI 版本测试，基线红为 `unknown command: version` 与期望输出不符；加入 `aru version` 后默认 dev 和 `-ldflags` 注入的实际二进制输出均通过。
- 关键决策与已否决方案：协议版本直接读取 `proto.ProtocolVersion`；版本默认值为 `dev`，由 `main.version` 接受链接器注入；不增加其他版本配置。
- 下一步唯一动作：实现 Docker `dist` 产物与 tag Release 工作流。
