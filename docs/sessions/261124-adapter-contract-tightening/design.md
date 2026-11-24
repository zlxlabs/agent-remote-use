# 适配器契约收紧：阶段 0 与阶段 1 对齐单

- 卡：阶段 0a — 清理声明显式化
- 基线：`a5fcc4be42025245a4d09ce7a7257303d43a18dc`
- 状态：implementing

## 目标

先收紧节点内部适配器契约，避免「没有清理方法」被静默解释为「清洁已证明」，并为后续相邻问题提供共同边界。阶段 0 与阶段 1 共五张卡，分别是：

| 阶段 | 卡片 | 边界 |
|---|---|---|
| 0a | 清理声明显式化（本卡） | 新增窄接口 `NoSessionCleanup`；生产挂载的适配器须实现 `SessionCleaner` 或提供非空免清理理由；注册和回收均 fail closed。`desktop` 与 `echo` 明确声明无会话清理。 |
| 0b | `DesktopOnly` 语义收口 | 单独核对并固定 `DesktopOnly` 的设备/资源作用范围和验收，不更改 agent-desktop「无自动清理、异常结束隔离」决策，也不重做本卡清理接口。 |
| 1a | ego 调用信封 | 单独收口 ego 的节点内部调用信封与参数传递边界；不改适配器清理契约，也不修改网关协议字段。 |
| 1b | `webbridge_lost` 处理 | 单独收口浏览器守护进程丢失事件如何影响会话和回收判定；不混入清理接口或 hello 声明摘要变更。 |
| 1c | hello 声明摘要 | 单独核对 hello 中适配器声明摘要与节点实际挂载资源的一致性；不改变 HTTP/WebSocket 消息字段，不引入动态插件声明。 |

阶段顺序先解决误判清洁的安全底线，再处理行为与声明摘要；每卡只触及其边界，不把相邻修正捆绑成一次跨层改造。

## 非目标

- 不改变 `docs/designs/agent-remote-use.md` 中 agent-desktop 无自动清理的既有决策：非正常结束仍按设计隔离桌面。
- 不把 `SessionCleaner` 并入大 `Invoker` 接口；不改 `DesktopOnly`、ego 调用信封、`webbridge_lost` 或 hello 声明摘要（分别留给后续卡）。
- 不改网关、协议、租约状态机或命令入口；不引入运行时插件、下载执行代码或由节点动态上传安全声明的能力。
- 不新增清理步骤，不把免清理理由等同于一次实际清理调用；不加重试、fallback 或兼容性旁路。

## 为什么不是分区 / 删除 / 约定

- **分区：** 当前是同一节点进程内的内置适配器集合，已有 `adapterAttacher` 注册和窄接口边界足以表达能力；这不是运行时插件系统问题。为单一契约新建包、注册中心或生命周期包装层不会产生第二个消费者，只增加跨包状态和初始化顺序。
- **删除：** 不能删除 `SessionCleaner`，WebBridge、ego、exec 等确有需要执行清理的资源依赖它；也不能把 desktop 的无自动清理决策删掉或伪装成清理成功。保留窄清理接口，并用独立窄接口声明明确的免清理原因。
- **约定：** 仅靠文档要求适配器作者声明不够，漏实现仍可能让 `newVerdictAcc` 默认值把资源放回可用。注册期验证防止生产挂载缺契约，回收期再检查实际 `Invoker`，确保缺失或运行时资源不匹配都会产生错误并形成 `CleanUnknown`，而非依赖代码审查约定。

## 方案要点与已否决方案

### 选定方案

- `node.NoSessionCleanup` 定义 `NoSessionCleanupReason() string`；仅 `strings.TrimSpace` 后非空的理由构成有效声明。
- `SessionCleaner` 与 `NoSessionCleanup` 互斥择一满足即可；具备 `SessionCleaner` 时按原有清理调用执行。`desktop` 声明「无会话清理，异常结束按设计隔离」，`echo` 声明「无状态」。
- `node.New` 挂载 `EnableEcho` 和注册表内实际新增的生产适配器后验证契约；未满足即启动失败。运行时 `cleanupResource` 对所有资源统一 fail closed；`clearResource` 同样拒绝找不到的 invoker。缺 invoker 或缺声明均返回显式内部错误。
- 清理错误经现有逐资源回收判定成为 `CleanUnknown` 和失败资源；网关按既有判定将该资源置于 `quarantined`。本卡不改变其余回收顺序和健康检查语义。

### 已否决方案

- **Bun/npm 插件：** 引入脚本运行时、包管理和额外供应链，使节点信任边界从内置适配器扩展到下载/安装/执行链，不是内部窄契约所需。
- **Go `plugin`：** 依赖平台与构建工具链/ABI 匹配，难以满足本项目 Windows、macOS、Linux 的单文件交叉构建；其动态装载复杂度与当前需求不成比例。
- **节点动态上传安全声明：** 由待执行代码或节点侧可变文件声明自身具备清理能力，无法形成可信的 fail-closed 契约，可能把未清洁资源谎报为可复用；本方案只信任随节点构建并经注册校验的适配器实现。
- **把清理方法塞进 `Invoker` 或把无清理视为默认：** 前者扩大所有调用器接口，后者正是本卡要消除的静默 `CleanProven` 路径；均不采用。

## 关键不变式

1. 每个生产挂载的适配器在节点启动时必须满足 `SessionCleaner` 或带非空理由的 `NoSessionCleanup`；缺失契约不能成功启动。
2. 回收或 clear 时缺失 invoker、缺少两种声明或清理调用失败，不能保留默认 `CleanProven`；该资源必须是 `CleanUnknown`、失败资源并进入隔离。
3. `NoSessionCleanup` 是显式「没有会话清理步骤」声明，不执行清理副作用；有 `SessionCleaner` 的资源仍只调用现有清理方法一次。
4. agent-desktop 的未清洁和异常隔离设计保持不变；0b、1a、1b、1c 不借本卡修改其行为或协议。
5. 不因这五卡引入动态代码装载、自动重试、fallback 或未经验证的声明来源。

## 验收路径

- 注册测试覆盖缺失声明、空白理由、有效清理器、有效非空免清理理由，并验证生产挂载缺契约时 `New` 返回错误。
- 回收测试覆盖找不到 invoker 与未声明清理策略，两者都断言显式错误最终反映为 `CleanUnknown` / 隔离；desktop、echo 的非空显式声明可正常回收。
- 在节点接口层验证 `NoSessionCleanup` 与 `SessionCleaner` 的合同，不改跨进程消息，因此无序列化边界测试。
- 本卡验收命令：`make lint && make test`；提交范围另由 `card_scope_check.py` 核验。后续四卡各自验收其列明边界，不将本卡的绿灯视为后续行为已完成。
