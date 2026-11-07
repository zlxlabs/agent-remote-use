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
