# DESIGN-note：设备/资源可用状态如实反映「此刻借出去调用能否成功」（2026-11-18 issue 分诊批）

## 目标

Agent 看到设备或资源「可用」时，借出去调用就能成功：屏幕录制被关、上游守护进程绑到非回环地址时，在申请租约前就被拒；macOS 偶发一次 -25211 不再让整台设备闪断；doctor 能找到用自定义 `--data-dir` 装的节点。

## 非目标

- 不改调用语义：调用与回收仍按当次结果判定，不加重试、不自动重发。
- 不做三平台通用的「进程 → 监听 socket」表。
- 不为 desktop 资源拆能力子集租约（截图与辅助功能同属 `ui`，`adapter/desktop/decl/decl.go:18`）。
- desktop:cua 的 TCC 判定不在本批。
- 外部贡献者 fork CI：gate 已定策略「单人维护期外部 fork 不自动跑门禁」，重开条件见 zlxlabs/gate#248 关单评论，本批不动。

## 为什么不是分区 / 删除 / 约定

- **分区**：已经按资源分区——网关 `deviceAllowsResource`（`gateway/device_status.go:57`）在 DesktopOnly 时只挡 desktop:agent-desktop，浏览器与 desktop:cua 不受株连；本批新增的判定全部落在这条已有分区上（桌面走 DesktopOnly，WebBridge/ego 走资源就绪通道 `collectReadiness`），不新增设备级故障。
- **删除**：不可证的东西不宣称——「上游只听回环」现在被删成文档里的「部署自行确认」（PR #258）；本批把它做成可证的检查，证不了（取不到绑定地址）就 fail closed 报资源不可用。
- **约定**：-25211 瞬时性无法靠约定消除（上游 TCC 缓存刷新时序），只能在探活层去抖。

## 方案要点与已否决方案

- **要点**：
  1. #265：节点授权观察已周期性得出 `screen_recording` 状态（`node/permission_guide.go:187` refreshPermissionState）。把「必授权项未全部 granted」喂进 desktop 探活：确认未授权 → DesktopHealth 返回 PERMISSION_MISSING，设备 `permission_missing` + DesktopOnly，desktop:agent-desktop 不可借（用户拍板：整个 desktop 资源不借出）。重新授权后恢复。
  2. #273：仅对 status 探活中 `surface_read` + `-25211`：若上一次探活成功，首次出现不降级，连续第 2 次（约 10 秒，2 个 5 秒心跳）才降级；授权观察给出的明确 denied 立即生效；调用路径不去抖。
  3. #261：WebBridge、ego 这两个有监听端口的上游，按其启动参数/配置端点核对绑定 host 必须是回环；节点自己拉起的进程发现外绑即判该资源 not ready（走资源就绪通道，不是设备级），原因可读。agent-desktop 是 CLI 不监听，cua/agent-device 按核实结果决定是否适用并在报告中写明。Probe.ListenAddrs 若无生产赋值者则删除，不留死代码。
  4. #266：node 包导出「从已安装服务定义解析 `--config` 绝对路径」的函数（三平台服务定义形状由 `node/service.go` 生成，字节已锁），doctor 先用显式 `--config`，否则用已装服务定义，最后才回落默认目录——这是查找顺序，不是错误兜底；解析失败 fail fast。
  5. #97 余项：网关 liveness 端点；README「耗时」承诺收窄为实际存储字段；CONTRIBUTING 测试矩阵（单独纯文档 PR，顺带验 #222 docs-only 短路）。
- **已否决**：
  - 屏幕录制未授权只标能力缺失、AX 操作照借：租约无法选能力子集，借出去截图必败（用户否决）。
  - -25211 按时间窗口去抖：心跳本就 5 秒定周期，连续次数更简单可测。
  - 三平台 OS 监听表：实现与维护成本高，且只能事后发现；先用配置/启动参数这一可信契约。
  - 审计新增 duration 列：要迁移 schema，收益低；改为收窄文档。

## 关键不变式

1. [实测] 桌面探活失败只挡 desktop:agent-desktop：`gateway/device_status.go:57` deviceAllowsResource；卡1 新增测试锁「screen_recording denied → desktop 拒、browser 可借」。
2. [实测] 资源级未就绪走 `collectReadiness`（`node/device_status.go:249`），不升级设备级状态；卡3 测试锁「WebBridge 外绑 → 该资源 not ready、设备仍 online」。
3. [推断→卡1 验证] 明确 denied 立即降级，-25211 单次不降级、连续 2 次降级；卡1 用可注入 tick（`StatusTicks`）锁死，不用 sleep。
4. [实测] doctor 不再只看 `node.DefaultNodeDataDir()`（`cmd/aru/doctor.go:234`）；卡2 测试锁「服务定义里 `--config` 指向自定义目录 → doctor 读到该 node.json」。

## 待验证前提

1. [推断] 授权观察在 ready 后 30 秒轮询一次（`permissionGuideReadyPollInterval`），所以关掉屏幕录制后最长约 30 秒才反映到状态——卡1 真机验收确认可接受。
2. [推断] WebBridge/ego 的绑定地址可以从节点配置或启动参数可靠取到——卡3 先核实并在报告中给出 file:line。

## 验收路径

1. 入口：真机 mba（LaunchAgent 常驻，SSH 结果不算）上 `aru status` 与 `aru lease acquire --device mba --resource desktop`。
2. 步骤：关掉屏幕录制 → 等 ≤35 秒 → status/申请；重新打开 → 再看。WebBridge 改绑非回环地址 → status 资源 not ready → 改回恢复。自定义 `--data-dir` 安装的节点上跑 `aru doctor`。
3. 预期：关录屏时 desktop 申请被拒、浏览器可借；打开后恢复；外绑时该资源不可借；doctor 读到实际 node.json。
