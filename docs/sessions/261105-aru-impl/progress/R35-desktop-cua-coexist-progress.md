# R35 desktop 与 desktop:cua 并存互斥

## 2026-11-07 开工

- 当前阶段：implementing
- 本段结论：基线 `a09deda`，工作树干净。先扩 lease 校验/互斥表驱动（失败测试），再改挂载、授权、令牌与 e2e。
- 关键决策与已否决方案：cua 不再占用 `desktop`；健康按资源独立，不把 cua 版本检查写入设备级 `DesktopHealth`（否则 DesktopOnly 会误伤另一后端）。不升 ProtocolVersion：无 cua.json 的旧节点仍兼容；有 cua.json 的旧节点 hello 会被新网关按声明资源不匹配拒绝，属启用路径而非全员不兼容。
- 下一步唯一动作：写 lease 失败测试并跑红。

## 2026-11-07 挂载与授权

- 当前阶段：implementing
- 本段结论：cua 挂 `desktop:cua`、不再占 `desktop`；exec 认任一桌面类；DesktopOnly 不株连 `desktop:cua`；令牌按首个冒号切分 `mac-studio:desktop:cua`。`go test -race -count=1 ./lease/ ./adapter/cua/ ./node/ ./gateway/` 已绿。
- 关键决策与已否决方案：不新增 named Health 接口（匿名 `Health() error` 断言）；不升 ProtocolVersion；cua 版本检查不进设备级 DesktopHealth。否决过「cua 失败仍占 desktop」的旧耦合。
- 下一步唯一动作：跑 cmd/aru cua e2e 与并存互斥 e2e。

## 2026-11-07 并存 e2e 归还 draining

- 当前阶段：implementing
- 本段结论：`TestCuaDesktopCoexistE2E` 曾在 `desktop:cua` 归还后立刻再借，撞上 draining→BUSY。exec 改到互斥之前，随后 `waitAvailableAgain` 再借 `desktop`。红验：`IsDesktop` 去掉后端分支 → `want BUSY, got BAD_REQUEST`；`n.inv[resource]` 改回 `desktop` → `desktop:cua invoker missing`。均已还原。
- 关键决策与已否决方案：无
- 下一步唯一动作：全量 `make lint test`，写报告并 push。

## 2026-11-07 收尾

- 当前阶段：implementing
- 本段结论：`make lint` 退出码 0；`make test` 全包 ok（cmd/aru 62.842s）。scope check 22 个文件均匹配。不升 ProtocolVersion。
- 关键决策与已否决方案：无
- 下一步唯一动作：写 report.md 并 push 分支。
