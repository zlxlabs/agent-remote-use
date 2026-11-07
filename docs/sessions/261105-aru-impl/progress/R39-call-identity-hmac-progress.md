# R39 调用身份脱离审计打码（HMAC）进度

## 段 1：红测试先行（基线 1ef679b）

- 当前阶段：implementing（红测试已落盘并验证在基线上转红，尚未改生产代码）
- 本段结论：新增 `gateway/call_replay_test.go` 两个测试，均在基线以断言失败转红：
  `TestCallIdentitySurvivesRestartAndDeclarationChange` 红于 `POST /v1/calls status=409 want=200 body={"error":"CALL_ID_CONFLICT","message":"same call_id with different request"}`（#50 本体：同库重启后相同请求误报冲突）；
  `TestLegacyFingerprintRowReplayConflicts` 红于 `conflict message "same call_id with different request" does not match legacy=true`。
- 关键决策与已否决方案：身份公式定为 `v2:` + HMAC-SHA256（持久审计密钥，长度分隔 lease/resource/tool/原始 params），密钥复用 `gateway_state.audit_key`（`ensureAuditKey` 已持久化，无新配置项）；否决无密钥哈希（secrets/script 低熵可离线猜测）与持久化设备声明映射（制造第二份可陈旧事实源）。
- 下一步唯一动作：改 `gateway/call.go`（callFingerprint 带密钥、replayCall 删除 auditParams、旧行 `legacy fingerprint` 冲突），`gateway/file_test.go:556` 的编译性连带已走范围申请（seq=1，首轮 scope-wait 600s 超时，继续等待裁决后同步该行）。

## 段 2：实现落地，全量绿（范围申请 seq=1 获批）

- 当前阶段：implementing（实现完成，`make lint` 退出码 0、`make test -race` 全绿，待提交验收）
- 本段结论：`gateway/call.go` 请求身份改为 `v2:` 前缀 + HMAC-SHA256（复用 `gateway_state.audit_key` 持久密钥，无新配置）over 长度分隔 lease/resource/tool/原始 params；`replayCall` 删除 auditParams 依赖，旧行报 `legacy fingerprint, use call result`。仓外副本（`/home/zlx/.cache/aru-r39-verify`）先验证 gateway+cmd/aru 全绿；scope-wait 第三次等待获批 seq=1（gateway/file_test.go）后，在本仓落盘该行并全量验证：新测试 `-count=1` 通过，`./gateway` `ok ... 41.394s`、`./cmd/aru` `ok ... 65.202s`。
- 关键决策与已否决方案：未获批前不在仓内落盘 file_test.go——用仓外副本做绿验（沙箱 /tmp 与 docker 宿主不共享，副本改放 /home/zlx/.cache）；旧版行夹具按真实 finish 路径构造（insertCall 不写 result 列，终态经 updateCallUnlessCanceled 落库），首版失真在副本绿验时暴露并修正。
- 下一步唯一动作：提交实现与进度，跑 card_scope_check 与报告契约预检，写 report.md。
