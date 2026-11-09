# w3b-scrub 开源前文档脱敏进度

## 第 1 段

- **当前阶段**：归因完成，开始脱敏
- **本段结论**：全量扫描 12 个文件（designs、ref×3、PR 模板、AGENTS、双语 README、CONTRIBUTING、SECURITY、CHANGELOG、deploy）。设计文档命中：设备名 14 行、飞书 7 行、gstack/个人路径/会话文件 18 行、裸 issue 号 12 处（#27/#35/#37/#70/#80，经 gh 查证全部是本仓 issue，改完整 URL）；kimi-webbridge 1 处、Kimi→Vercel 个人工具史 2 处。PR 模板顶部注释含内部裁决编号 #365/#357（gh 查证本仓无此 PR，属外部裁决记录，删除）。「tailnet」一词属产品术语描述（README/SECURITY 同样公开使用），非具体地址，无 ts.net 域名、无 100.x 地址、无令牌形态泄漏。AGENTS.md 无需脱敏（仅规约陈述）。docs/ref 三份：两份纯公开调研保留；agent-device-control-survey 末尾一处指向仓库外 scratch 产物的出处指针需处理；openai 报告干净。
- **关键决策与已否决方案**：决定 mac-studio→mac1、duola→win1（与文档既有架构图 Win1/Mac1 对齐）；「Reviewer Concerns」（R3-1~21）内容保留（发现与处置已是设计一部分），只删 gstack 工具标记注释；「What I noticed about how you think」对话分析段删除（两份审计均点名，非契约）；「The Assignment」段删除（任务已执行完毕并由实测记录承载）；GSTACK REVIEW REPORT 改写为泛化的 Review Summary。否决：改写 CC 缩写（主脑粗筛未列此类，CC 是公开工具工作量标注，改动面大且超卡面类别）。
- **下一步唯一动作**：批量 edit 设计文档（设备名、飞书、gstack、个人路径、issue URL、Kimi 引用）

## 第 2 段

- **当前阶段**：脱敏完成，收尾（提交、推送、draft PR、报告）
- **本段结论**：设计文档 40 处 edit 完成（设备名 14、飞书 7、issue 链接 12、gstack/个人路径/会话文件 7、The Assignment 与对话分析两段删除、头部元数据与 OFFICE_HOURS_PROBE_REFUSED 补漏 2）；PR 模板重写为英文注释（删 #365/#357、「主审」→ automated reviewer，五节标题不动）；docs/ref 仅 agent-device-control-survey 删一句仓库外产物指针，另两份保留。终扫：范围内 4 文件全类别 0 命中；非目标文件残余：deploy.md 的 kimi-webbridge 1 处 + issue #70 1 处、CHANGELOG.md 裸号 10 处（归对应卡）。diff 182 行 < 预算 250。
- **关键决策与已否决方案**：补漏把文档头部工具元数据（/office-hours、Branch/Repo/Mode）替换为「2026-11-05 起草，经多轮独立评审」；R3-11 等审查记录对 The Assignment 的引用悬空——审查记录是历史版本记录，可接受。否决：改写 CC 工作量标注缩写（非卡面类别）。
- **下一步唯一动作**：commit + push + 开 draft PR + 写 report.md
