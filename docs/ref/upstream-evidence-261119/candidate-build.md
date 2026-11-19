# 候选版构建记录

- 版本：`0.1.0-rc.27-pre.1`（`aru version` 在节点上实测输出 `aru 0.1.0-rc.27-pre.1 protocol 4`）
- 基线：`6567e8d4d0a44169750dee6471d3567071f3956b`
- 命令：`make dist VERSION=0.1.0-rc.27-pre.1`，成功，六个平台文件。
- 取证用到的产物：darwin/arm64（三台 macOS 节点均为 arm64）、windows/amd64（两台 Windows 节点，`PROCESSOR_ARCHITECTURE=AMD64`）。
- 上传方式：`aru file put`（租约内文件通道）；运行方式：`aru exec` 以 `aru-file:<id>` 作 argv[0]。
- 清理：本地 `dist/` 取证后删除、不入库；节点侧文件在租约归还时由节点回收（见 report.md 现场还原）。
