# R15-release-artifacts 进度

## 2026-11-06 版本命令可测

- 当前阶段：implementing
- 本段结论：先新增真实 CLI 版本测试，基线红为 `unknown command: version` 与期望输出不符；加入 `aru version` 后默认 dev 和 `-ldflags` 注入的实际二进制输出均通过。
- 关键决策与已否决方案：协议版本直接读取 `proto.ProtocolVersion`；版本默认值为 `dev`，由 `main.version` 接受链接器注入；不增加其他版本配置。
- 下一步唯一动作：实现 Docker `dist` 产物与 tag Release 工作流。

## 2026-11-06 六平台发布资产

- 当前阶段：implementing
- 本段结论：`make dist VERSION=0.1.0` 生成六个平台二进制和 `SHA256SUMS`，逐项校验通过，Linux 产物输出 `aru 0.1.0 protocol 2`；tag 工作流构建并发布二进制、校验和及三个节点脚本，prerelease tag 带 `--prerelease`。
- 关键决策与已否决方案：版本通过环境变量传给 Docker，SemVer 校验后生成文件名，避免把 tag 值直接拼进 shell 脚本；`.gitignore` 原已忽略 `/dist/`，不重复改动。
- 下一步唯一动作：做生产输出最小红验并完成全量收尾验证。
