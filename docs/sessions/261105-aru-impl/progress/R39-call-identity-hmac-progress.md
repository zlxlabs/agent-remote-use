# R39 调用身份脱离审计打码（HMAC）进度

## 段 1：红测试先行（基线 1ef679b）

- 当前阶段：implementing（红测试已落盘并验证在基线上转红，尚未改生产代码）
- 本段结论：新增 `gateway/call_replay_test.go` 两个测试，均在基线以断言失败转红：
  `TestCallIdentitySurvivesRestartAndDeclarationChange` 红于 `POST /v1/calls status=409 want=200 body={"error":"CALL_ID_CONFLICT","message":"same call_id with different request"}`（#50 本体：同库重启后相同请求误报冲突）；
  `TestLegacyFingerprintRowReplayConflicts` 红于 `conflict message "same call_id with different request" does not match legacy=true`。
- 关键决策与已否决方案：身份公式定为 `v2:` + HMAC-SHA256（持久审计密钥，长度分隔 lease/resource/tool/原始 params），密钥复用 `gateway_state.audit_key`（`ensureAuditKey` 已持久化，无新配置项）；否决无密钥哈希（secrets/script 低熵可离线猜测）与持久化设备声明映射（制造第二份可陈旧事实源）。
- 下一步唯一动作：改 `gateway/call.go`（callFingerprint 带密钥、replayCall 删除 auditParams、旧行 `legacy fingerprint` 冲突），`gateway/file_test.go:556` 的编译性连带已走范围申请（seq=1，首轮 scope-wait 600s 超时，继续等待裁决后同步该行）。
