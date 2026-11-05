# A2-fix3 进度

## 主干合并
- 当前阶段：repairing
- 本段结论：从基线 `65178f09a7e459d09b32558f13469faec1a07ede` 合并 `origin/main` `2a9a5629796c190f4bd598e5b52243c5eb554ab7`，四个冲突均保留 PR #8 文件功能与 A2 调用/回收语义；合并后 `make test` 通过。
- 关键决策与已否决方案：`sqliteDSN` 保留主干单份定义；迁移号 `0100`、`0101`、`0201` 均保留；PR #8 与 A2 重复的节点 `leaseDir` 只留文件通道定义。scope request seq=1 批准 `gateway/routes_call.go`、seq=2 批准 `node/reclaim_*.go`。
- 下一步唯一动作：先写三条 minor 的失败测试并确认断言转红。

## 服务端与客户端调用超时上限
- 当前阶段：repairing
- 本段结论：定义 `proto.MaxCallTimeout` 为 30 分钟；超过上限的 `ARU_CALL_TIMEOUT` 走非法配置启动失败路径，客户端 HTTP 超时为 30 分钟加 30 秒。客户端与网关针对新增判据的定向测试通过。
- 关键决策与已否决方案：不在网关超上限时静默截断或回退；客户端为最大服务端调用时长留 30 秒返回余量。
- 下一步唯一动作：实现缺失回收原因时隔离并锁定重连与回收结果两条路径。
