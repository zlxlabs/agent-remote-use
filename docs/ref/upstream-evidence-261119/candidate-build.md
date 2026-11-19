# 候选版构建记录

- 版本：`0.1.0-rc.27-pre.1`
- 基线：`6567e8d4d0a44169750dee6471d3567071f3956b`
- 命令：`make dist VERSION=0.1.0-rc.27-pre.1`
- 结果：成功；`sha256sum -c` 对六个平台文件均报告 `OK`。
- 目标：linux/amd64、linux/arm64、darwin/amd64、darwin/arm64、windows/amd64、windows/arm64。
- 清理：构建后删除临时 `dist/`；未上传到生产节点。

本记录仅证明本地候选产物构建，不含真机验证结论。
