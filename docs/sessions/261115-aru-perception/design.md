# DESIGN-note：让 Agent 用 aru 时少记规矩——差异由运行时告知，静默坑改成响亮失败

## 目标

Agent 经 aru 使用上游 browser/computer use 时，不靠背一份大 SKILL.md 也能写对调用：`device_tools` 返回每个动作的说明与「在 ARU 下的差异」，被拒时报错告诉它怎么改；MCP 申请租约后不用每次手填租约；ego 写错 Space 名会立刻报错而不是悄悄串空间。

## 非目标

- 不改 MCP 固定工具集（仍是 13 个），不按租约动态暴露上游工具。
- 不自创统一动作，不改上游动作名与参数语义。
- 不把上游 Skill 原文搬进仓库，只在声明里写 ARU 差异。
- 不改租约、调用至多一次、文件通道等协议语义。

## 为什么不是分区 / 删除 / 约定

- **分区**：知识按「谁拥有」分区——动作说明归适配器声明（与白名单同文件），通用信封规则归 SKILL.md；这就是本方案。
- **删除**：能删的是 SKILL.md 里手抄的动作清单和参数细节（改由 `device_tools` 下发）；租约 / 至多一次 / 文件引用三件本质不可透明，删不掉。
- **约定**：现状就是约定（`skills/aru/SKILL.md:127` 要求 `taskSpace(aru.space)`），失效模式是 Agent 没读到时静默串空间、无任何报错（`adapter/ego/ego.go:346` 原样执行脚本）。约定兜不住静默失败，所以 ego 空间名改成运行时拒绝。

## 方案要点与已否决方案

- **要点**：
  1. 卡 A1：`proto.ActionDecl` 加 `Description`；六个适配器 decl 逐动作填写（含 ARU 下与上游的差异）；`gateway/routes_tools.go` 输出 `description`；WebBridge 空 schema 按仓内真实录制补全，查不到真实形状的保持空、description 写明。
  2. 卡 A2：拒绝类错误附修正提示——`gateway/call.go:95` unknown tool、desktop/cua 的 parameter not allowed、webbridge 未声明动作；消息指向 `device_tools` 并说明被拒原因。
  3. 卡 B：`aru mcp` 进程内记住最近一次 `lease_acquire` 成功的租约 ID，省略 lease 时自动填；全部归还后清除。优先级：显式参数 > 进程内记忆 > `ARU_LEASE` 环境变量。
  4. 卡 C：ego `run_script` 前置包装，使 `taskSpace(name)` 在 `name !== aru.space` 时抛错（fail fast，不静默改写）。
  5. 卡 D（A1、A2、B、C 合并后）：精简 `skills/aru/SKILL.md`，删掉已由运行时下发的动作清单，只留信封流程与静默失败项。
- **已否决**：
  - 按租约动态暴露上游工具：与「MCP 固定工具集」决策冲突，多数宿主不刷新工具列表，三个适配器都有 `click` 会重名。
  - 按适配器拆多个子 Skill：问题是重复与漂移，不是篇幅。
  - ego 静默把 Space 名改写为 `aru.space`：违反 fail fast。

## 关键不变式

1. [实测] 未声明动作默认拒绝不变（`gateway/call.go:95`）；A2 只改消息，不放宽判定，现有拒绝测试仍绿。
2. [实测] `device_tools` 输出来自适配器声明（`gateway/routes_tools.go:34-37`）；A1 测试断言 HTTP 响应里出现 decl 的 description。
3. [推断，卡 B 测试锁定] MCP 记住的租约不覆盖显式参数；全部归还后清空。
4. [推断，卡 C 测试锁定] `taskSpace(aru.space)` 正常，`taskSpace("fixed")` 抛错且错误到达调用方。

## 待验证前提

1. [推断] ego nodejs 运行时中 `taskSpace` 可被脚本前置的同名绑定遮蔽；验证入口：`adapter/ego/testdata/fake_js_host.py` 及录制文件，必要时真机经 aru 跑一条 `run_script`。不成立则卡 C 停下报告。
2. [推断] WebBridge 各动作真实参数形状在仓内有可引用录制；没有就不编造。

## 验收路径

1. 入口：`aru mcp`（真实 MCP stdio）与 `aru device tools`。
2. 步骤：MCP 内 `lease_acquire` echo 资源后不带 lease 调 `device_call`；`device_tools` 看 description；调未声明动作看提示；ego 用固定 Space 名调 `run_script` 看报错。
3. 预期：四点各有一条测试断言。
