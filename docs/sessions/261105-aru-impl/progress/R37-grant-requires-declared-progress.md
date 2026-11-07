# R37-grant-declared 进度存档

## 第一段
- **当前阶段**：implementing——现场核查完毕，开始写失败测试。
- **本段结论**：基线 1ef679b 干净，worktree card/r37-grant-declared。本机全量 `-race -count=1` 两次全绿；首次 make test 一次不可复现 FAIL 记入报告。已发 ws.go 在途 scope 申请（seq=1：声明发布需先于 online 写库，消除「online 可见、声明未发布」空窗）。
- **关键决策与已否决方案**：谓词实现为 `grantAllowsResource`（声明检查 + 复用 `deviceAllowsResource`），否决「把声明检查并进 deviceAllowsResource」——renew/release 不是授予路径，卡面非目标，并入会株连归还清理。队列路径未声明→DEVICE_UNAVAILABLE fail fast（对齐 desktopOnly 先例），offline→BUSY 保持可等待。
- **下一步唯一动作**：写 gateway/lease_grant_declared_test.go 四个红测试（直接申请、extend、排队+重连、cua/并存形状）。

## 第二段
- **当前阶段**：implementing——谓词实现完成，gateway 包全绿。
- **本段结论**：`grantAllowsResource`（声明检查+状态闸）落在 gateway/device_status.go；acquire/extend/queue 出队三路径共用。新增四个真实入口红测试（lease_grant_declared_test.go）全绿；25 个借虚构资源的老夹具已修（harness.declareResources 或 dialDeclaredNode 真实 hello 帧）。gateway `-race` 全绿。
- **关键决策与已否决方案**：老测试修夹具用 declareResources（声明形状过 validateResourceAdapters 校验）而非真实连接——互斥/回收矩阵测试不需要节点进程，真实 hello 帧保留给授予路径新测试与改资源集的用例。
- **下一步唯一动作**：修 cmd/aru e2e 夹具（--desktop-bin / webbridge.json），改 gateway/ws.go 发布顺序（scope seq=1），红验注入。

## 第三段
- **当前阶段**：implementing——ws.go 发布顺序已改（scope seq=1 批准），cmd/aru 夹具已改，待跑 cmd/aru e2e。
- **本段结论**：scope-wait seq=1 批准 gateway/ws.go；声明发布提前到 setDeviceStatus 之前，online 可见即声明可见。cmd/aru 修复：exec/mcp/lease_e2e/lease_selector/file 的节点加 --desktop-bin 假桌面或 webbridge.json（fake_webbridge，同 webbridge_e2e 模式，进程组 kill 清理）。
- **关键决策与已否决方案**：假桌面 bin 应答 list-windows 返回一条合成窗口（防 health 空列表判不健康）；否决 lease_e2e 用 ego 声明 browser——slot 形状与测试申请的 browser:work 不符。
- **下一步唯一动作**：跑 cmd/aru 全量 e2e，修剩余红。

## 第四段
- **当前阶段**：收尾——全量验证绿，scope 检查通过，写报告。
- **本段结论**：红验注入（谓词判据行改恒假，替换计数 1）后四个新测试全红，已还原。make lint 退出码 0、make test（-race）全绿。card_scope_check 对 1ef679b..HEAD 通过：25 个变更文件，其中 8 个路径经 scope decision #1-#8 批准。diff 452+/31-，超 hard=300，已在 report「与卡面的偏差」显式提出（卡面第 4 条夹具修复的覆盖面与预算矛盾）。
- **关键决策与已否决方案**：无（收尾段）。
- **下一步唯一动作**：写 report.md 并过 delegate_report_contract check。

## 第五段
- **当前阶段**：主脑反馈第 1 轮——修与已合并 PR #71 的交互红。
- **本段结论**：merge origin/main（fd508c7，无冲突）后本地复现 TestCallIdentitySurvivesRestartAndDeclarationChange 红（desktop 未声明被谓词拒）；scope seq=1 批准后按本卡夹具惯例给 call_replay_test.go 的节点 Adapters 加 nopInvoker 占 desktop 声明位，测试绿。
- **关键决策与已否决方案**：否决 declareResources 写 map——该测试用真实节点连接，hello 会整表替换声明，补 map 条目与节点声明脱节；用 nopInvoker 让 hello 真实上报 desktop。
- **下一步唯一动作**：合并后全量 make lint test（-count=1）绿后推送并写报告。
