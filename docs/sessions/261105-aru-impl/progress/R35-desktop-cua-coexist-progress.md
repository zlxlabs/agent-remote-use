# R35 desktop 与 desktop:cua 并存互斥

## 2026-11-07 开工

- 当前阶段：implementing
- 本段结论：基线 `a09deda`，工作树干净。先扩 lease 校验/互斥表驱动（失败测试），再改挂载、授权、令牌与 e2e。
- 关键决策与已否决方案：cua 不再占用 `desktop`；健康按资源独立，不把 cua 版本检查写入设备级 `DesktopHealth`（否则 DesktopOnly 会误伤另一后端）。不升 ProtocolVersion：无 cua.json 的旧节点仍兼容；有 cua.json 的旧节点 hello 会被新网关按声明资源不匹配拒绝，属启用路径而非全员不兼容。
- 下一步唯一动作：写 lease 失败测试并跑红。
