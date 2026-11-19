# DESIGN-note：开放 issue 收口——把「等真机验收」变成可派发、可取证的产物（2026-11-19 分诊批）

## 目标

开放 issue 里大多数代码早已合入主干，卡在「发版 → 升级节点 → 有人碰巧去真机看一眼」。本批把每张单的关单判据改成**能触发原故障的证据**：平台无关的逻辑用真实进程 e2e 锁死；平台相关的行为用候选二进制在真机上主动取证；只有系统授权这类必须人点的步骤才留给人，并且一次集中做完。

## 非目标

- 不改调用语义（至多一次、不重试）。
- #85 开源清理（改写历史）：用户已确认暂不动。
- 外部 fork CI：按 gate 既定策略不做。

## 分诊结论（2026-11-19，主干 6567e8d，最新发版 rc.26）

| # | 处置 | 关单判据 |
|---|---|---|
| 273 | 已关 | 去抖由 `TestTransient25211DebounceAcrossStatusTicks` 锁死；真机「没再闪」只是没采到样，不作证据 |
| 218 | 已关（not planned） | 纯跟踪，触发条件留在单里 |
| 97 | 已关，剩余项转 #284 | — |
| 236 | 卡 B | 真实进程 e2e：持有者持桌面租约 → 节点重启 → restart 隔离 → 持有者 `aru lease clear-quarantine` 解除 → 桌面与 exec 可再借；合入即关。不再等设备偶发进隔离 |
| 131 | 卡 C | 「重录时补录 reconcile 删除路径与 `owner-process-reused` 形状」写进重录清单，合入即关，摘掉「阻塞:等上游重录」 |
| 266 | 卡 A | 候选二进制在 mba（自定义 `--data-dir` 安装）跑 `aru doctor` 读到实际 node.json；不必等发版 |
| 261 | 卡 A | doctor 的 `node-webbridge-loopback` 盘点所有生产节点（rc.27 升级前置闸）；WebBridge 按回环 `--addr` 启动后实际监听 socket 只在回环 |
| 284 | 卡 A 取证 → 卡 G 代码 | WebBridge 动作形状 / 版本、ego 版本与实际监听；卡 G 按录制补 schema |
| 265 | 人工步骤 H | 升级后 mba LaunchAgent 下人关/开屏幕录制，其余由主脑经 aru 自动判定（≤35 s permission_missing、desktop 拒、浏览器可借、恢复后可截图） |
| 190 | 人工步骤 H | 候选二进制在 duola 交互控制台走查 join 提示与粘贴回车；`Get-Clipboard \| aru join` 仍可用 |
| 144 | 卡 E（leave）、卡 F（旧 packaging 退役）、H（三平台新机走查） | 三项都完成才关 |

## 批次与依赖

- **批 1（并行，无产物依赖）**
  - 卡 B（#236 e2e，`cmd/aru/` 新测试文件）
  - 卡 C（#131 文档，`docs/agentdevice-manual-acceptance.md`）
  - 卡 E（#144 `aru leave`：网关可达时吊销节点令牌与 grant；不可达报告「本地已移除，控制端待吊销」并给补偿命令——既有设计 `docs/sessions/261116-onboarding-144/design.md` 第 9 条）
  - 卡 A（真机只读取证：候选二进制 doctor + WebBridge/ego 版本、形状、监听）。**同一台机器上的取证串行**——exec 必须与桌面资源同租约，取证期间该机桌面被占。
- **批 2**
  - 卡 G（WebBridge schema）消费卡 A 的录制产物。
  - 修生产 webbridge.json（若卡 A 发现缺回环 `--addr`）→ 发 rc.27 → 升级节点。**需用户授权**（生产部署）。
  - 卡 F（旧 packaging 退役）：旧件仍被 release 流程、测试契约和 Mac 重签使用，须先确认替代路径（`join` + install 脚本）在三平台走通，中英文部署文档一并更新——排在 H 的走查之后。
- **批 3（需人在场，一次集中）**：H = #265 授权切换 + #190 Windows 控制台 + #144 三平台新机走查。

## 关键不变式

1. 关单证据必须能在修复回退时变红：#236 e2e 去掉 holder clear 路径即红；#273 去抖测试去掉连续计数即红。
2. 真机取证只输出状态、版本、数量与监听地址类别（回环 / 非回环），不回显屏幕和页面内容，不碰用户已开的标签页。
3. rc.27 升级前，生产节点 doctor 的 `node-webbridge-loopback` 全部 pass，否则先修配置再升级。

## 待验证前提

1. [推断] 卡 A 可用「上传候选二进制到临时目录、只读运行 doctor」完成，不影响常驻节点——卡 A 报告证实。
2. [推断] WebBridge 守护进程确实遵守 `--addr`——卡 A 用实际监听表证实。
