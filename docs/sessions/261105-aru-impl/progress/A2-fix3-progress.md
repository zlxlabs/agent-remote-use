# A2-fix3 进度

## 主干合并
- 当前阶段：repairing
- 本段结论：从基线 `65178f09a7e459d09b32558f13469faec1a07ede` 合并 `origin/main` `2a9a5629796c190f4bd598e5b52243c5eb554ab7`，四个冲突均保留 PR #8 文件功能与 A2 调用/回收语义；合并后 `make test` 通过。
- 关键决策与已否决方案：`sqliteDSN` 保留主干单份定义；迁移号 `0100`、`0101`、`0201` 均保留；PR #8 与 A2 重复的节点 `leaseDir` 只留文件通道定义。scope request seq=1 批准 `gateway/routes_call.go`、seq=2 批准 `node/reclaim_*.go`。
- 下一步唯一动作：先写三条 minor 的失败测试并确认断言转红。
