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
