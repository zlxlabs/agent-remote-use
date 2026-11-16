# DESIGN-note：agentdevice 扩到安卓（模拟器 + 真手机），资源改成对命名

依据：`docs/sessions/261116-agentdevice-adapter/design.md`（iOS 期设计，本文只写增量）、`docs/ref/agentdevice-integration-feasibility.md`（安卓列为第二优先）、mac-studio 只读探测（adb/sdkmanager/Java 已有；emulator、系统镜像、AVD 均无；64GB 内存、325GB 空闲）、agent-device 0.21.37 `help workflow`（设备选择：`--udid`/`--serial` 显式指定，`--platform` 只做过滤；模拟器默认启用无头测试输入法，真机需显式 `--test-ime`）。

## 目标

Agent 经 aru 租约在 Mac 节点上操作三类移动设备：iOS 模拟器、安卓模拟器、一台 USB 连接的安卓真手机；动作集与 iOS 期相同（open/snapshot/get/is/press/fill/type/scroll/back/wait/screenshot），回收语义不变（两视图后置核验，不确定即隔离）。

## 非目标

- iOS 真机、多台同类设备调度（每类一台）、Windows 宿主控安卓、云设备、install/卸载 App、deep link、录屏。
- 自动拉起或修复掉线的真手机（拔线、锁屏、取消授权一律表现为调用失败或回收隔离，由人处理）。

## 资源命名（改成对）

| 资源 | 设备 |
|---|---|
| `ios-sim` | 专用 iOS 模拟器（原 `agentdevice`） |
| `android-emu` | 专用安卓模拟器 |
| `android-phone` | USB 安卓真手机 |

适配器名仍是 `agentdevice`；资源名不带冒号（`lease.ValidateResource` 只给 `browser:`、`desktop:` 两族开放冒号形式，新增 `mobile:` 族要改租约层，不值得）；`agentdevice` 资源名删除，不保留别名。三个资源互不互斥（不同设备），各自一个租约会话 `aru-<leaseID>`。

## 方案要点

1. **配置**：`agentdevice.json` 改为 `bin`/`state_dir`/`claims_dir` + `targets` 数组，每项 `{resource, platform: ios|android, udid|serial, allowed_apps?}`；一份 daemon 与 claim store 服务全部 target（契约红线 4：固定路径无法分区）。旧单设备形状直接报错（fail fast，不做兼容读取），部署文档写迁移。
2. **设备选择**：iOS 固定 `--udid`，安卓固定 `--serial`，都加 `--platform` 过滤；节点注入，调用方不可覆盖（沿用不变式 4）。
3. **安卓 open**：只收包名（同反向域名正则），不开放 `--activity`/`--launch-args`。**真手机 target 必须配置 `allowed_apps` 白名单**，open 不在名单内即拒绝——手机上可能有支付、通讯类 App，白名单是运营者对 Agent 可触达范围的显式授权；模拟器不强制。
4. **文本输入**：模拟器沿用上游默认测试输入法；真手机是否加 `--test-ime`（会在手机上启用上游的测试输入法）由录制卡实测后定，默认不加。
5. **动作参数与 argv 形状**：仍以真机录制为唯一依据；安卓录制进 `adapter/agentdevice/testdata/0.21.37/android-emu/`、`android-phone/`，未录到的参数/形状不开放。
6. **安卓模拟器常驻**：新增用户级 LaunchAgent（如 `com.zlxlabs.aru-android-emu`）以无窗口模式运行专用 AVD，退出自动重启；节点不负责拉起模拟器，只在 Start 时不检查设备在线（设备不在线表现为调用失败）。
7. **真手机前提**：开发者选项 + USB 调试，首次在手机上点「允许 USB 调试」并勾选始终允许；建议开「充电时保持唤醒」、关锁屏或设长超时。屏幕内容不回显到报告与仓库；真手机录制不提交截图，文本字段脱敏。
8. **Start 版本闸不变**（整个节点下线语义不变，文档已写）。

## 已否决

- 每个平台一个独立适配器包：动作、回收、envelope 处理完全相同，只差设备选择参数，拆包是重复实现。
- 保留 `agentdevice` 作 iOS 别名：两套名字并存，令牌白名单与文档都要双写，仓库尚未对外发布，直接改名成本最低。
- 真手机不设 App 白名单：Agent 可打开手机上任意 App（含支付、聊天），超出「测试指定 App」的授权意图。

## 关键不变式（新增）

1. 资源→target 映射由节点配置决定，调用方传 `serial`/`udid`/`platform` 被拒 → 测试：断言假 CLI 实收 argv。
2. 真手机 open 非白名单包名 → 拒绝且假 CLI 零调用。
3. 回收按 resource 选 target，只核验该 target 的 `--serial`/`--udid` 两视图 → 测试：另一 target 残留不影响本 target 回收结论。
4. 旧单设备配置形状 → 节点启动报错。

## 待验证前提

1. [推断] 安卓上 `close`/`device status --stale` 的 claim 形状与 iOS 相同 → 录制卡确认。
2. [推断] Apple Silicon 上无窗口安卓模拟器在 LaunchAgent 下可稳定运行 → 录制卡与验收卡实测。
3. [推断] 真手机 `back`、`type` 不需要 `--test-ime` → 录制卡实测。

## 拆卡与顺序

| 卡 | 内容 | 依赖 | 需要你做 |
|---|---|---|---|
| A2 | mac-studio 装 emulator + arm64 镜像、建 AVD、手动起模拟器，录安卓模拟器形状；手机接好后补录真手机形状 | 无 | 接手机、开 USB 调试、点允许 |
| R | 改名 + 多 target 配置（iOS 行为不变），更新文档 | 无（与 A2 并行） | 无 |
| C2 | 安卓支持：`--serial`、真手机白名单、按录制开放参数；e2e 覆盖三资源 | A2、R 合并 | 无 |
| E2 | 模拟器常驻 LaunchAgent、部署文档、发 rc.13 成组升级、新令牌（三资源替换 `agentdevice`）、真机验收三资源 | C2 合并 | 告诉我真手机白名单放哪些 App |
