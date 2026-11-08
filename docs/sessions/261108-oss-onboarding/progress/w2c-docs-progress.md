# w2c-docs 进度

## 2026-11-09 开工

- 当前阶段：implementing
- 本段结论：worktree 干净，HEAD 即卡面 Base `715585aa`。无交接单。按卡面 13 项先改发布附件、Windows `-AruExe`、安装器契约测试，再改 deploy/README/CONTRIBUTING/CHANGELOG。
- 关键决策与已否决方案：Release 附件清单在 deploy 开头按 `gh release create` 路径原文列出，命令里只用下载目录 basename。不给 Windows 安装器加 `$PSScriptRoot\aru.exe` 兼容别名。
- 下一步唯一动作：改 `release.yml`、`install-node.ps1`、`aru-gateway.service` 与契约测试。

## 2026-11-09 文档与契约测试

- 当前阶段：implementing
- 本段结论：13 项已落盘。`release.yml` 补上 `aru-signing.zsh` 与 `aru-gateway.service`；Windows 安装器必填 `-AruExe`；deploy 附件清单与 `gh release create` 逐字一致，命令只用下载目录文件名。契约测试锁住清单对齐、构造 `aru_0.1.0_windows_amd64.exe` 且不预放 `aru.exe`、README 不再写死 `GOOS=linux GOARCH=amd64`。
- 关键决策与已否决方案：附件清单用无语言 fence 承载 `release.yml` 路径原文，命令 fence（bash/sh/powershell）禁止 `packaging/`。安装器生成的 `run-node.ps1` 仍从安装目录读 `aru.exe`，测试只禁 Copy-Item 从 `$PSScriptRoot`。反代示例用 nginx 写出 `/v1/node/ws` 所需 Upgrade 头。ego 版本写未验证，不编造。
- 下一步唯一动作：提交、过 report 契约、push、开 draft PR。
