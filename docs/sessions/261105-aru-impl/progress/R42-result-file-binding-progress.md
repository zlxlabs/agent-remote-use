# R42-result-file-binding 进度

## 段 1：开工与测试设计

- **当前阶段**：先写失败测试。
- **本段结论**：已复核主干 cedee3c 的现场（分诊基线 1ef679b 之上多了 PR #71 的调用身份 HMAC，行号有漂移但结构未变）。设计定案：给 files 表加 `call_id` 列（迁移 0202，节点经 `/v1/node/results?call_id=` 上传时写入），引用生效条件是「kind=result 且 call_id 绑定本调用行且 user 一致」，删除按 User 的近似判断；一个投影函数 `projectCallResponse` 生成调用响应，首次响应、重复提交、call result 全走它；顶层新增 `result_file`（不展开时给文件 ID）与 `result_error`（`too_large` / `NOT_FOUND` / `INTERNAL`，均不新增 proto 错误码）。
- **关键决策与已否决方案**：否决「用文件名 `result-<callID>` 解析绑定」——Name 是给人看的字段，解析字符串当身份太脆；加显式列语义清楚、可查询。否决「彻底删掉 UserID 比较」：同 callID 可被不同 token 在同设备使用（PK 是 token_id+call_id），UserID 是绑定校验的一部分（节点上传时按 call_id+device 定位的调用行归属），不是旧「同 User 即展开」的近似判断。
- **下一步唯一动作**：写 `gateway/result_file_expand_test.go` 新契约测试并在 base 上跑红。

## 段 2：实现完成，gateway 包全绿

- **当前阶段**：实现完成，全量验证中。
- **本段结论**：红验输出（base 上，断言失败类型）：`TestForgedResultFileRefNotExpanded` 报 `POST /v1/calls status=500 want=200 body={"error":"INTERNAL","message":"open .../files/f_...: no such file or directory"}`（伪造引用按 User 判断触发读已删文件）；`TestOversizeResultFileTooLarge` 报 `first response must carry top-level result_file and too_large, got result_file="" result_error=""`；`TestMissingResultFileKeepsStatus` 报 `status=500 want=200`。实现后四个新测试 + 两个改写旧测试 + gateway 全量包（43s）全绿。实现落点：迁移 0202（files.call_id）、store_file/store 的 SQL 扩列、routes_file 上传写绑定、file.go `expandCallResult`（绑定判定 + 顶层字段）、call.go `projectCallResponse` 唯一投影 + callResponse 两字段、routes_call 两处入口改投、finishCall 保留 PARTIAL 不落库例外经 inline 传递。
- **关键决策与已否决方案**：否决「首次响应绕过投影直接返回内存结果」——三入口一致性是本卡核心不变式，首次响应也必须走同一投影；PARTIAL 不落库例外用 inline 参数表达，不另开第二投影入口。发现并修复一处自己 edit 误删 `dispatchCall` 里 getLease 错误处理的事故（commit 前已还原，diff 复核确认）。
- **下一步唯一动作**：全量 `make lint test`，然后提交报告。

## 段 3：scope 处置与收尾验证

- **当前阶段**：收尾。
- **本段结论**：scope 自检抓出两个越界文件——`gateway/store.go` 的 listFilesByLease 扩列非必要（evidence 不消费 call_id），已还原（935fb95）；`gateway/routes_call.go` 是 call result / cancel 入口接唯一投影的必然接线（卡面 Scope-Globs 漏列、与目标第 2 条矛盾），走 scope-request seq=1 获批。收尾验证：`make lint` 绿；`go test -race -count=1 ./...` 12 包全绿；手工 E2E（真实 aru 二进制：gateway init/run + node run --enable-echo + CLI）断言 `aru call` 首次响应 == `aru call result` == 70000 字节回显，calls 行存 `{"result_file":"f_..."}` 引用，files 行 `kind=result, call_id=c_e2e_big, size=70039`；无 aru 进程残留。
- **关键决策与已否决方案**：E2E 用手工真实二进制而非新增 cmd/aru 测试文件（后者在 Scope-Globs 外，不值得为一轮验收扩 scope）；gateway/store.go 扩列撤销而非申请——第二个消费者说不出就不写。
- **下一步唯一动作**：写 report.md 并推送 card/r42-result-file。
