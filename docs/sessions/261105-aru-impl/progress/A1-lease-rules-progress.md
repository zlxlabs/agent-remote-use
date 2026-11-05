# A1-lease-rules 进度

## 2026-11-05 开工

- 当前阶段：implementing
- 本段结论：worktree 干净、基线 `cbbae34`。已整读设计「### 租约」「状态分两层」「Success Criteria」。纯 lease 包重写为多资源模型（互斥矩阵、全拿或全不拿、Renew/ReleaseResource/MarkExpired/Recover 纯函数），`go test -race ./lease/` 通过。
- 关键决策与已否决方案：锁定的规则全部落在 lease 包纯函数，网关只做装填；待回收租约保留资源清单继续参与互斥（离线归还后旧进程仍在跑，清理完成前资源不能放出去）。否决在网关里散写互斥逻辑。scope 外必需改动已走 scope-request：gateway.go（心跳/恢复挂 Open，seq=1）、client/ops.go（--desktop 裸 bool 旗标，seq=2）、gateway/ws.go（pushLeaseTo 回填多资源 LeaseWire，seq=3）、gateway_test.go（两个用例在 offline 设备上 acquire 期待 200，与锁定决策「离线立即 DEVICE_UNAVAILABLE」冲突，seq=4）。
- 下一步唯一动作：proto LeaseWire 多资源化 + 迁移 0100 + store.go 装填。

## 2026-11-05 网关接线完成

- 当前阶段：implementing
- 本段结论：迁移 0100（lease_resources 表 + 活跃唯一索引 + resource_states + gateway_state，DROP 旧列）、store 装填、路由五端点（acquire 带排队、renew、extend、release 支持部分归还、get）、队列 FIFO+pump、心跳+停机顺延+过期清扫、call 调用即续期+资源隶属校验、ws 推送多资源 wire、node authorize 资源列表、CLI --desktop/--browser/--wait。scope 申请 seq1-4 全部批准。`go vet ./...`、`go build ./...`、全量 `go test ./...` 退出码 0。
- 关键决策与已否决方案：待回收租约保留资源占用（互斥延续到清理完成）；离线部分归还返回 DEVICE_UNAVAILABLE（无法确认资源侧清理点，整租离线归还才允许）；队列 pump 严格 FIFO（队首不能授就不看后面，天然实现防饿死）；网关内部错误送达排队等待者而不是吞成继续等。否决在 leases 表留 legacy resource 列（SQLite 3.53 支持 DROP COLUMN，直接删干净）。
- 下一步唯一动作：网关侧租约规则测试（互斥/排队/防饿死/离线续期/重启顺延/反例 26）。

## 2026-11-05 规则测试与 e2e 全绿

- 当前阶段：implementing
- 本段结论：网关侧 11 个测试（选择器 NO_MATCH/offline、互斥矩阵 HTTP、反例 26 隔离延续、排队+防饿死、反例 9 不排队、续期/过期/调用即续期、离线续期拒绝+离线归还待回收、部分归还、重启顺延接线、清扫标记）与 cmd/aru 5 个真实 CLI e2e（互斥+排队+防饿死、多资源+部分归还、过期、离线、重启顺延）全部通过；make lint 等价检查（gofmt/vet/三平台交叉编译/decl 分层）退出码 0。全量 `go test -race ./...` 退出码 0。
- 关键决策与已否决方案：e2e 抓到重启窗口陈旧 online 状态——SIGKILL 不写 offline，重启后网关继承旧状态让「离线续期拒绝」失效；修法是 recoverLeases 启动对账时把 online 归位 offline（设计：断连和重启对账以网关记录为准），节点重连由 hello 恢复。e2e 重启用同一监听地址（生产网关地址固定）。修复 heartbeatInterval 包变量的数据竞争（goroutine 内读改为主线程同步读局部副本）。红验前先提交全部真修复。
- 下一步唯一动作：对互斥矩阵/顺延公式/防饿死/离线续期四处做红验并贴输出。

## 2026-11-05 红验与收尾

- 当前阶段：done（待主审）
- 本段结论：红验三处：互斥矩阵（TestLeaseMutexMatrixHTTP 断言红 status=200 want=409）、顺延 60 秒下限（TestRecover 红 min remaining=10s want 1m0s）、防饿死（注入生效但 TestLeaseQueueAndFairness 仍 PASS——该测试断言被互斥矩阵结构性覆盖，FairnessBlocked 当前授予触发面下不可区分，保留并在注释与报告写明，供拆卡裁决）。全量 `go test -race ./...` 与 lint 等价检查退出码 0；scope 检查绿（18 文件全匹配）。
- 关键决策与已否决方案：红验教训——第二次注入后忘还原，恒假注入在工作区存活被 git diff 复查发现（未进提交）；hello 触发的 pump 经推导为不可达已撤（队列条目只能在设备在线且资源被占时入队，所有可授性变化都有 release/enqueue 触发）；设备启动时陈旧 online 归位 offline。
- 下一步唯一动作：无——写报告交主审。

## 2026-11-05 修复轮：防饿死场景与主干合并

- 当前阶段：done（待复核）
- 本段结论：按主脑裁决重写防饿死测试为可达场景（X 持 browser:work，Y --wait 排队桌面，Z 申请空闲且不冲突的 browser:personal 不插队），lease 层表驱动 + HTTP 入口 + 真实 CLI e2e 三层覆盖。红验判定恒假后三处全部转红（gateway：status=200 want=409 且 body 是 Z 拿到的 browser:personal；lease：browser must not jump；e2e：expected BUSY got success），实现本身覆盖场景，无需改判定。合并 origin/main（16 提交，M1-mcp + C1-desktop）零冲突，全量 lint+test 绿，MCP 枚举测试确认 lease.renew/lease.extend 落固定工具表。
- 关键决策与已否决方案：e2e 首版有竞态——Z 的请求可能在 Y 入队前到达（批量跑 0.2s 即败的假红），修法是入队时打 lease queued 日志（队列深度可观测本身是运维需要）+ e2e 输出监视器等日志再发 Z 请求；否决 sleep 等待。旧 e2e/HTTP 测试里「桌面被持时浏览器被拒」的断言注释改回互斥语义，防再次误导。
- 下一步唯一动作：写报告、推分支。
