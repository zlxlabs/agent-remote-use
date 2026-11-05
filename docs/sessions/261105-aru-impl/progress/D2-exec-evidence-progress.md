# D2-exec-evidence 进度

## 2026-11-06 收口 exec 适配器与能力分级（墙钟停手前的完整脉络）

- 当前阶段：implementing（代码全部完成并全绿；scope check 有两处 glob 写法缺口待批 seq11）
- 本段结论：exec 适配器（参数数组不走 shell、工作目录为租约目录、POSIX 进程组/Windows Job Object、stdout/stderr 前 1 MiB+溢出文件回传）、raw/exec 能力双重校验（网关令牌闸 CAPABILITY_DENIED + 节点 --allow-exec 闸）、--secret-arg（审计 HMAC 打码）、aru call result|cancel、aru evidence tar 导出、MCP device_exec 立即返回 call_id + 60 秒续期循环均已落地。`make lint`（gofmt/vet/三平台交叉编译/decl 分层检查）与 `make test`（CGO_ENABLED=1 go test -race ./...）退出码 0；五个红验全部转红为断言失败后还原。
- 关键决策与已否决方案：
  1. exec 作为独立资源「exec」，authorize 阶段校验同租约持有 desktop（反例语义「必须持有桌面租约」），不与 desktop 适配器共用 invoker 键——否决了改 Invoker 接口签名传 leaseID（会动全部适配器与并行线测试）。
  2. exec 无声明输入字段，argv 占位符替换放在 stage_authorize.go（Scope-Globs 内）复用 fetchInputFile，不做字面路径拒绝（设计明文）；溢出文件走 Output 声明由 finish 回传。
  3. 审计打码只影响 calls.params 落库与指纹，WS 下发用原 params；--secret-arg 真值仅经 WS 到节点。
  4. cancel 用条件更新（仅 RUNNING 可取消）+ 伪造终态消息唤醒等待者 + WSCallCancel 推送节点 kill 进程树；节点上报经 updateCallByDispatch 不覆盖已终态。
  5. 大结果存储失败：≤16 MiB 随 PARTIAL 内联（calls 行不落 >64 KiB 的 PARTIAL 结果，只留原因）；>16 MiB 报结果未保留（PR #8 data_loss 收口）。
  6. 保留期锚定租约结束 + 7 天（PR #8 收口）；device_status 会话判定源报错统一 DEVICE_UNAVAILABLE 已由主线实现，本卡补验未改。
  7. 修复三个跨接缝真 bug（均有 e2e 实证）：CLI exec body 把 argv 平铺顶层而网关契约要求嵌在 params；wait=false 的 RUNNING 调用行被 updateCallByDispatch 视为已定永不落结果；file put --executable 判 "true" 而 RunCLI bool 写 "1" 从未生效（附 node/file.go 保留执行位）。
  8. 在途 scope 申请共 11 段（seq1–10 已批；seq11 因墙钟未等到）：seq1 node 收口、seq2 gateway cancel/超时、seq3 保留期、seq4 令牌能力列、seq5 CLI/proto、seq6 audit 密钥、seq7 ops_admin、seq8 测试文件层、seq9 store_file、seq10 ops_file、seq11=gateway/evidence.go+node/file.go 的 glob 写法缺口（fnmatch 不命中 `evidence_*.go`/`file_*.go`）。
- 下一步唯一动作：等 seq11 批准（scope-wait dlg-20261105-185457-bbd907 --seq 11）后重跑 card_scope_check 至绿，然后 push 分支 card/aru-D2-exec 并交报告；报告在 $DELEGATE_REPORT_PATH。

## 2026-11-06 修复轮：合入主干并接上 WebBridge 能力校验

- 当前阶段：fix-round（merge + 能力校验接缝）
- 本段结论：`git merge origin/main`（fc54533，含 PR #11 WebBridge 与 #12 设备选择器）解两处冲突：node.go 保留 D2 的 `--allow-exec`/cancel/大结果语义并改经 #11 的 `attachRegisteredAdapters`+`declarationsOf` 生命周期挂载（exec 注册进 attacher 表，签名改 `(*Node) error`）；protocol.go 同时保留 `WSCallCancel`（D2）与 `WSResourceLost`（#11）。迁移 0120 与 0300 并存，号段未改。`capabilityOf` 补上 `declarationResourceMatches`：`evaluate` 在 browser:* 模板下按动作命中，无 raw 能力令牌穿过真实入口调用返回 CAPABILITY_DENIED（新测试 + 最小注入红验：模板命中改回精确匹配即转红 status=503 want=400）。`make lint test` 退出码 0；无单文件超 800 行（最大 node.go 540 行）。
- 关键决策与已否决方案：exec 适配器接生命周期用 attacher 注册表而非保留 New 内直挂——否则 attachRegisteredAdapters 与 attachExec 双入口会在以后新增适配器时行为分叉；browser:* 模板命中复用 #11 的 declarationResourceMatches（gateway.go 已有），不另写一套前缀匹配。
- 下一步唯一动作：commit 本段与 capability 测试，跑报告收尾（不开 PR，主脑开）。
