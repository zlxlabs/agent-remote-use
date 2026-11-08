# R49-readme-oss 进度存档

## 2026-11-08 段 1：材料整读 + 快速试用实跑 + 两份 README 初稿

- **当前阶段**：implementing，README.md（英文）与 README.zh-CN.md（中文）已按卡面十节结构写完并落盘。
- **本段结论**：整读了旧 README、docs/deploy.md 全文、设计文档 Problem/Premises/信任模型/租约/调用语义/适配器/能力分级/不在第一版/Success Criteria；用 Docker `golang:1.25` 构建 linux/amd64 二进制，在本 worktree 实跑 gateway init/run → admin device add/token create → node run `--enable-echo` → lease acquire → call echo → release 全链路成功（exit 0），快速试用节的每条命令都有实跑依据。给读者用的冷启动构建命令（干净 Docker 卷、模块重新下载）也在 $HOME 下的独立副本上验证过冷构建成功。
- **关键决策与已否决方案**：① 快速试用可以全链路跑通，无需省略该节（`aru node run --enable-echo` 就是为此存在，e2e_test.go 同款用法）；② status 的 `resources` 字段只列异常态资源（gateway/store.go「无行即可授」），README 只表述为「dev1 显示 online」不展示该字段，避免误导；③ 适配器表在卡面五行之外加了内置 `echo` 一行（快速试用依赖它，README 自洽需要）；④ 上游依赖表许可证列只有 cua-driver 写 MIT（docs/ref 调研记录过其公开许可），agent-desktop/WebBridge/ego 核实不了公开许可证原文，按卡面写 see upstream；⑤ 轴表 Diff-Lines-Target 150 / Hard 400 与「两份十节 README」的产物规模矛盾，判为代码卡默认值误植，在 report 里申报超额而不砍内容。
- **下一步唯一动作**：跑 acceptance grep 与 `make lint test`，然后写 report.md 收尾。
