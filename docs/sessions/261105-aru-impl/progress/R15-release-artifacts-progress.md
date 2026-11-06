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

## 2026-11-06 文档与最终验证

- 当前阶段：verifying
- 本段结论：按 scope 批准 seq 1 更新 `AGENTS.md` 的新增命令说明；`make lint test` 与 `go test -race -count=1 ./...` 均通过，version 最小注入红验呈现明确期望/实际输出差异。
- 关键决策与已否决方案：不发布真实 Release、不打 tag；本地 `actionlint` 不认识仓库自定义 `ci` runner 标签，保留卡面指定标签并仅对该诊断忽略后检查通过。
- 下一步唯一动作：提交文档与进度记录，然后运行 scope 和报告契约检查。

## 2026-11-06 收尾完成

- 当前阶段：complete
- 本段结论：最终树通过 scope 检查和报告契约检查；提交已推送且远端 ref 核对一致，工作区干净。
- 关键决策与已否决方案：按非目标不打 tag、不创建 Release；未创建 PR，由主脑按验收流程处理。
- 下一步唯一动作：交由主脑复核并决定后续 PR/合并。
