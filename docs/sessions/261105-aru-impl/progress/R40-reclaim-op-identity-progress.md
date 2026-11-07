# R40 回收操作带身份进度

## 段 1：开工，确认跨连接时序仍可构造

- 当前阶段：implementing
- 本段结论：当前主干 `applyReclaimResult` 仍只按 device/resource/state=draining 写状态，在飞登记值仍是租约 ID、注销按资源删除；`readLoop` 把 `reclaim_result` 丢给 goroutine。断线重连清在飞并发起新一轮后，迟到的旧回执仍能改写新一轮 draining / 在飞记录。准备用真实 WS 帧捕获 A 的回执、换连接下发 B、再同步应用 A 来锁死这条时序。
- 关键决策与已否决方案：否决重载 `DispatchID`（节点 `runReclaim` 已用它承载 abortedDispatchID）；操作身份用专用字段 `ReclaimID`。不把身份持久化到数据库。范围申请 seq=1：四份直接构造 `reclaim_result` 且不回显身份的夹具。
- 下一步唯一动作：先给 `proto.WSMessage` 加 `ReclaimID`，节点原样回显，再写失败测试。

## 段 2：身份落地，迟到旧回执丢弃
- 当前阶段：implementing
- 本段结论：`ReclaimID` 含连接代+随机号；不符丢弃并打日志；注销 CAS。seq=1 已批。
- 关键决策与已否决方案：否决重载 DispatchID；不改 ProtocolVersion。
- 下一步唯一动作：提交并写报告。

## 段 3：审查反馈，升协议 4
- 当前阶段：implementing
- 本段结论：空身份丢弃会让先升级网关的窗口里资源永久 draining，不是 fail-loud。ProtocolVersion 升到 4，混用在 hello 被 VERSION_MISMATCH 拒绝。
- 关键决策与已否决方案：否决继续靠空 ReclaimID 丢弃当兼容；升级窗口必须显式 version_mismatch。范围申请 seq=1：deploy.md 与 gateway.go 注释。
- 下一步唯一动作：等范围批准后改注释和部署文档，合并 origin/main，跑 make lint test。

## 段 4：合并主干并验证
- 当前阶段：implementing
- 本段结论：seq=1 获批后改了 gateway.go 注释和 deploy.md；已 merge origin/main。`make lint` 退出码 0；`go test -race -count=1 ./...` 全包 ok（cmd/aru 63.733s，gateway 42.301s）。
- 关键决策与已否决方案：无。
- 下一步唯一动作：写报告并 push。
