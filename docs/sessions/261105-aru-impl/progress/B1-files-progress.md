# B1-files 进度

## 2026-11-05 开工

- 当前阶段：implementing
- 本段结论：worktree 干净、基线 `cbbae34` 与卡面一致。整读设计「### 文件通道」「调用」「访问控制」「失败路径」与 Success Criteria（反例 3、10、23、25）。五处骨架扩展（proto/protocol.go、gateway/gateway.go、gateway/call.go、node/node.go、cmd/aru/main.go）经 scope-request seq=1 批准；client/client.go（positional 参数 + Stream 方法）另发申请。
- 关键决策与已否决方案：文件字段声明放进 ActionDecl（FileFields 字段），否决 side-table registry——WebBridge 线要用同一声明位；PARTIAL 走 stage 返回的 partialError 类型，否决给 callEnv 加字段——pipeline.go 因此不必改。
- 下一步唯一动作：写 proto/file.go、迁移 0201、gateway/store_file.go 并首提。

## 2026-11-05 网关侧文件通道可测

- 当前阶段：implementing
- 本段结论：上传/下载/节点拉取/产物回传/大结果五条路由、引用预检、限额（预检+同锁复查）、过期清理全部落地，gateway 测试 12 项全绿（含跨 User、过期、存储满 507、反例 10 文件名）。echo 适配器声明 path/out_path 文件字段并实现读入写出。
- 关键决策与已否决方案：STORAGE_FULL 映射 HTTP 507；否决 413——507 Insufficient Storage 语义精确且不与请求体大小混淆。大结果展开要求合法 JSON（RawMessage 契约），纯文本结果由上游 JSON 化。
- 下一步唯一动作：commit 后写节点侧拉取/回传（node/file.go + prepare/finish）。

## 2026-11-05 节点侧流水线接通

- 当前阶段：implementing
- 本段结论：prepare 拉取/替换/复核、finish 回传/PARTIAL、大结果 >64KiB 走 HTTP 上传全部接通，全仓测试绿。修正两个语义问题：输出字段改为 Agent 显式传空值才填入（不传=不要产物），否则不涉及文件的旧调用被强加 out_path 变 PARTIAL；*os.File 上传需显式 Content-Length（transport 会走 chunked 被网关拒绝）。
- 关键决策与已否决方案：否决「无条件填输出字段」——会把 echo {"message":...} 这类无文件调用搞成 PARTIAL；输出字段语义定为「传空=请求产物，非空=INVALID_FILE_REF，不传=无产物」。
- 下一步唯一动作：commit 后写 node/file_test.go（哈希不符、反例 25 回收竞争、只拉一次、超时、PARTIAL）。

## 2026-11-05 红验与测试缺口

- 当前阶段：implementing
- 本段结论：e2e 全链路（64MB 文件、上传/占位符/产物/反例 23 在线断言）与 `make lint test` 全绿。红验发现 TestFetchCancelOnRelease 没锁 chunk 级中止（禁用后 prepare 末尾复核兜底、测试仍绿），补 TestFetchAbortMidDownload 直接锁定「拉取中止本身」并对它完成红验转红：`fetch completed even though lease was released mid-download`（断言对比型）。
- 关键决策与已否决方案：反例 25 的测试分两层——pipeline 级锁不变式（上游不启动 + LEASE_EXPIRED），fetch 级锁中止行为；否决只留 pipeline 级。
- 下一步唯一动作：提交本段、跑 scope check、写 report.md。

## 2026-11-05 恢复轮：合并主干多资源模型

- 当前阶段：implementing（恢复轮，只做合并适配与报告）
- 本段结论：merge origin/main（多资源租约、agent-desktop、设备状态、aru mcp）完成。四处核查：①files 表自带 device/resource 列不依赖已删除的 leases.resource，checkFileRefs 走 files 行归属 + fileResourceGranted（多资源租约上传的文件降级设备级白名单；产物/结果由节点带 env.Resource 回传且网关 heldResource 校验租约确实持有）；②prepare 复核仍与回收同一把锁（主干 lease_recover 推 lease_update release → 节点 applyLease 在 n.mu 删 map → lookupLease 复核），拉取在调用 goroutine 内计入在途；③mcp 枚举测试绿，file.put/file.get 映射 file_put/file_get 已在主干固定表；④call.go 调用即续期与 expandResultFile 并存。make lint test 退出码 0。
- 关键决策与已否决方案：产物/结果回传新增 resource query 参数并校验租约持有（比旧单资源模型更精确）；否决 file put 加 --resource 参数——多资源上传留空资源列降级设备级校验，语义折衷已记录待主脑裁决。
- 下一步唯一动作：scope check、写 report.md。

## 2026-11-05 修复轮：SQLITE_BUSY

- 当前阶段：fixing（PR #8 CI run 42045026503 gate / quality 红修）
- 本段结论：pragma 移进 sql.Open 连接串（_pragma=busy_timeout(5000)/journal_mode(WAL)/foreign_keys(ON) + _txlock=immediate，路径经 file URI 编码，空格与 Windows 盘符安全），删除 db.Exec pragma。新增 4 测试：DSN 性质、4 连接逐条 pragma 断言、真实 HTTP 并发申请/归还无 500、空格路径端到端。红验改回 db.Exec 后 TestSQLitePragmasOnEveryConnection 3/3 转红（conn 1 busy_timeout=0 want 5000）；gateway 包 -race -count=20 通过、0 次 SQLITE_BUSY。
- 关键决策与已否决方案：foreign_keys 同属每连接 pragma 一并移入连接串（同根因遗漏）；否决 SetMaxOpenConns(1)（卡面约束：持有结果集再查询会死锁）与重试/串行队列（至多一次调用语义）。
- 下一步唯一动作：scope check、push、写报告。
