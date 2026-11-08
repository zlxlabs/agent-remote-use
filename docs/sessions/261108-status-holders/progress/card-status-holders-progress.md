# card-status-holders 进度

## 2026-11-08 开工

- 当前阶段：implementing
- 本段结论：按卡实现 GET /v1/status 占用行与隔离原因持久化。持有者仅 admin 可见；隔离写入统一走 writeQuarantined，reason 必填。
- 关键决策与已否决方案：占用状态字面量用 `held`（资源层原先不输出占用行）；reason_missing 专指待回收/结果缺少 reclaim_reason 的两个分支，不填通用值。否决从日志拼隔离原因、否决改 lease.ResourceState。
- 下一步唯一动作：落地迁移、统一隔离写入、status 形状与测试。

## 2026-11-08 实现完成

- 当前阶段：implementing
- 本段结论：迁移 0302 给 resource_states 加 reason/since/lease_id/detail；隔离写入统一走 writeQuarantined；GET /v1/status 输出 held 占用行与隔离字段，holder_* 仅 admin 可见。gateway 与 e2e 相关测试已在本地 Docker 子集跑绿。
- 关键决策与已否决方案：held 字面量；reason 枚举 restart/revoke/reclaim_failed/reason_missing。reason_missing 对应缺少 reclaim_reason 的两处，不填通用值。否决扩展 lease.ResourceState。
- 下一步唯一动作：提交、开 draft PR、写报告。

## 2026-11-08 续修 e2e 断言与 UTF-8 截断

- 当前阶段：implementing
- 本段结论：旧 e2e 用相邻 JSON 键字节匹配和 `len(resources)==0` 判可用，status 增字段后假红。改为解码后按 resource/state 判断；detail 截断回退到合法 rune 边界。
- 关键决策与已否决方案：不改生产 JSON 键顺序。否决继续用子串匹配。
- 下一步唯一动作：make lint && make test 全量，推同一分支。
