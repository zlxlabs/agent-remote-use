# w1a-node-token 进度

## 2026-11-08 实现落地

- 当前阶段：implementing
- 本段结论：吊销节点令牌会关掉仍持有该令牌的 WebSocket；`aru admin device retoken --name` 换发同名设备节点令牌且不改 Agent 授权；同名 device add 与不存在设备的 retoken 都在同一事务内失败，不留孤儿令牌。
- 关键决策与已否决方案：断连按会话上的 tokenID 匹配，避免踢掉已轮换的新连接。不存在设备的 retoken 用 NOT_FOUND（卡面要求），与现有 device disable 的 NO_MATCH 分开。否决给节点侧加鉴权、否决新迁移。
- 下一步唯一动作：gofmt 与 gateway 测试编译，提交并开 draft PR。

## 2026-11-08 提交前

- 当前阶段：implementing
- 本段结论：吊销/轮换测试已用真实 HTTP 管理入口与真实 WebSocket 握手跑过；读端能收到关闭。假节点必须先挂读循环，否则 Close 握手会被未读的 lease_update 卡住。
- 关键决策与已否决方案：`wsSession.close` 不再握着会话锁等 Close 握手。不存在设备的 retoken 坚持卡面 NOT_FOUND。diff 可能略超 300 行目标、仍低于 450 硬顶。
- 下一步唯一动作：提交、推送、开 draft PR、写报告。
