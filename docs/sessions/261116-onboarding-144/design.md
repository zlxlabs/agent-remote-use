# DESIGN-note：设备接入重做（#144）—— `aru up` / `aru join`

> 本文取代 `docs/sessions/261111-mac-onboarding/design.md` 中「不添加安装命令 / 不自动 launchctl」两条非目标；
> 那两条是当时增量的范围决定，不是永久架构禁令（ADR 0001 同理）。

## 目标

一个开源用户在跑 Agent 的 Mac 上执行 `aru up`，在要被控制的 Windows / Mac 上执行一条安装命令并粘贴一行邀请串，
按提示点完系统授权，Agent 就能申请并调用这台设备——全程不读部署文档、不编辑配置文件、不搬运令牌、不需要 Tailscale（同一局域网时）。

成功度量：用户必须作出的**决定与系统授权次数**（不是命令条数）；每一步失败都有一句面向用户的原因和修法，不出现「去看日志」。

## 非目标

- 不买 Apple Developer ID、不做公证、不买 Windows Authenticode 证书（用户决定：开源极客阶段不付这类成本）。
- 不自营中继、不自研 NAT 穿透、首版不内嵌 tsnet；跨网且无组网的用户只给出 Tailscale 引导。
- 首版不做手敲短码 / PAKE；只做复制型邀请串。
- 首版不做多套 Agent 客户端配置写器：只写 Claude Code，且需预览确认；默认仍是 CLI + skill。
- 不做 GUI / 菜单栏 App。
- `join` 不做跨版本升级（三端同 Release 成组升级的约束不变）。
- 不改 24h Linux systemd 网关路径；`gateway` / `admin` 子命令保留。

## 为什么不是分区 / 删除 / 约定

- **分区**：控制端（网关 + 本机 Agent 凭据）与设备端（节点）职责已分开；`up` 只管控制端，`join` 只管设备端，二者只通过邀请串与网关 API 交互，不共享本地状态。
- **删除**：删掉用户可见的「网关部署」「管理员令牌」「设备注册」「令牌搬运」「占位符替换」「手核校验和」「单独下载上游」——这些是偶然复杂度，由程序完成；不删 `gateway` / `admin` 命令本身（Linux 常开与高级用户仍用）。
- **约定**：不可消除的人工动作（信任安装来源、确认设备加入及开放范围、点系统授权、跨网时登录 Tailscale）不能靠约定省掉，只能把它们集中到少数几个明确的确认点。

## 方案要点与已否决方案

- **要点**：
  1. **网络**：网关内置 TLS（网关自生成长期 TLS 身份，独立于 Mac 代码签名证书），客户端与节点固定 `SHA-256(SPKI)`；HTTP API、节点 WebSocket、文件上传下载全部走同一套 HTTPS/WSS 与 pin；pin 不匹配直接失败，绝不回退明文、绝不静默接受新证书。地址选择：两端实测可达的 Tailscale 地址优先 → 局域网候选地址（多个，目标机实测选择）→ 均不可达时给出 Tailscale 引导。不做 UPnP、不监听公网。
  2. **配对**：控制端 `aru pair`（`up` 首次自动调一次）生成邀请串：`协议版本 + Release 版本 + 候选地址 + SPKI 指纹 + pairing_id + ≥128 bit 一次性秘密`。目标机安装命令不带秘密；安装后的 `aru join` 交互读取邀请串（不进 argv / shell 历史 / 日志）。目标机先验 TLS pin，再发送秘密。TTL 10 分钟（只约束兑换，不约束后续 TCC），单次 enrollment；失败 5 次作废；错误响应不区分不存在/过期/已用。
  3. **确认在发证前**：网关收到兑换后建 pending enrollment；控制端显示设备名、平台、请求资源、目标 Agent 及「可看屏幕、控制键鼠、使用该用户登录态」的含义，用户确认后**同一事务**建设备、签发节点令牌、向本机 Agent 令牌追加精确 grant。exec / raw / 浏览器 profile 不随 desktop 默认开放。
  4. **重试恢复**：「单次」是单次 enrollment，不是单次请求；节点在兑换前生成随机会话密钥，响应丢失后凭 `pairing_id + 会话密钥` 取回同一结果，不能换元数据、不能建第二台设备。
  5. **自检先于兑换**：系统版本、架构（Windows ARM64 明确报未验证）、交互桌面会话（Windows Session 0 / Mac 非 Aqua 直接报错）、签名身份、已有安装归属——全部通过后才兑换邀请，不消耗 TTL。
  6. **设备端安装**：固定版本 + 校验和下载 agent-desktop；装常驻（Mac LaunchAgent / Windows 登录计划任务 / Linux systemd user）；Mac 由 LaunchAgent 启动的节点自己发起 TCC 请求、打开设置页、轮询并逐项显示状态，`join` 只展示进度；闭源 WebBridge / ego 只引导。半成品可判定：下载与签名检查先于替换，失败保留原可用安装。
  7. **Mac 签名（不付费路线）**：加固自签名——证书补 `basicConstraints=critical,CA:FALSE` 与 `keyUsage=critical,digitalSignature`；`Invalid Key Usage` 视为未就绪；信任步骤必须在 Aqua 会话执行（`join` 本身就在用户终端里跑，满足）。授权对象数量以探针 P1 结论为准。
  8. **验收**：目标机本地判定——交互会话、窗口列表、真实 AX 树非空、PNG 可解码且非单色；只输出通过/失败与数量，不回显画面。再从控制端用 echo + desktop 走一次申请、调用、归还。
  9. **`leave`**：网关可达时吊销节点令牌与 grant；不可达时报告「本地已移除，控制端仍待吊销」并给出控制端补偿命令。
  10. **Agent 侧**：CLI / MCP 共用的凭据解析读取 `~/.config/aru/`（新契约，当前只读 flag/env）；Claude Code 配置写入需预览确认，令牌不进 argv 与普通 JSON。
  11. **同用户前提**：控制端网关与本机 Agent 同一系统用户，明确声明「本机 Agent 视为受信」；原设计「不共用系统账户」降级为高级部署建议。
- **已否决**：
  - 强制 Tailscale：排除了最常见的同局域网用户。
  - 内嵌 tsnet（首版）：仍需 Tailscale 账号与登录，依赖重，收益不抵成本。
  - 自营中继：运营、带宽、滥用、信任成本，开源项目扛不起。
  - 短码 + 限速当 bearer：低熵、可被主动中间人实时转发；做短码必须上成熟 PAKE，首版不做。
  - 自造「DH + 短码哈希」协议：不自造密码协议。
  - Developer ID / 公证 / Authenticode：用户决定不付费。
  - 截图只报尺寸作为验收：黑屏也有尺寸。
  - 控制端确认放在设备装完之后：拒绝会留下不该存在的完整安装。

## 关键不变式

1. [实测] 网关当前只有明文 `http.Serve`：`gateway/gateway.go:214`；本方案后 pin 不匹配时 API、WS、上传、下载四路均拒绝且令牌未发出——由 P2 卡测试锁死（待建）。
2. [实测] 令牌资源白名单仅在创建时写入、无追加接口：`gateway/auth.go:28-53`、`gateway/routes_admin.go:240-284`；追加 grant 需新事务（M1 卡）。
3. [实测] `gateway init` 拒绝重复初始化（`gateway/gateway.go:187-211`），同名设备拒绝（`gateway/store.go:35-67`）；`up` / `join` 必须是幂等 reconciler，不能简单重放创建命令（M1 卡锁死）。
4. [实测] 现行自签证书缺 keyUsage / basicConstraints，macOS 27.2.1 上 `codesign` 报 `no identity found`：`docs/sessions/261116-mba-onboard/deploy-deltas.md` §1；`add-trusted-cert` 在 SSH 下失败：同文件 §2。
5. [实测] CLI 当前只读 flag/env：`client/ops.go:207-212`。

## 待验证前提

1. [推断] `aru-node` 与 `agent-desktop` 是否都必须各自授权辅助功能 / 屏幕录制（现行文档说都要，但「都授权能用」只证明充分）——验证入口：P1 探针四组合 × 两项权限，穿过 LaunchAgent 启动链。
2. [推断] 自签名身份稳定时，`aru-node` / `agent-desktop` 内容更新后 TCC 授权保持——P1 探针覆盖升级、重启、重新登录。
3. [推断] `curl` 下载的未签名 Mac 二进制不带 `com.apple.quarantine`，不触发 Gatekeeper；PowerShell `Invoke-WebRequest` 下载的 exe 不带 Mark-of-the-Web，不触发 SmartScreen——若成立，「不付费」路线在脚本安装下无 Gatekeeper/SmartScreen 拦截。验证入口：P1（Mac 部分）与 Windows 走查。
4. [推断] Go `coder/websocket` 拨号与文件传输客户端都能注入同一自定义 `tls.Config`（`VerifyPeerCertificate` 做 SPKI pin）——验证入口：P2。
5. [推断] 典型家用 / 办公局域网下 Mac 网关可被 Windows 直连（无客户端隔离），macOS 应用防火墙首次监听弹窗可接受——验证入口：M3 局域网走查。

## 增量顺序

- **M0（并行）**：
  - P1 Mac 授权探针（脚本 + 手工清单，需真人在 Mac 桌面点授权）。
  - P2 TLS + SPKI pin 全通道（网关 `--tls` 自生成身份；客户端 / 节点 `--gateway-pin`；默认行为不变；可合并的独立增量）。
- **M1**：无桌面垂直骨架——`up` → `pair` → 邀请串 `join` → 控制端确认 → 同事务发证 + 追加 grant → echo 调用；覆盖错误 pin、过期、拒绝、响应丢失重试、重复执行。依赖 P2 合并产物。
- **M2（并行，契约冻结后）**：Windows `join`（计划任务、DPAPI、SmartScreen 实测）；Mac `join`（加固自签名 + 节点内引导授权，依赖 P1 结论）；安装脚本 + Homebrew tap + 固定版本上游下载。
- **M3**：真实桌面验收、Claude Code 配置写器、`leave`、三平台新机走查记录。
- **以后**：短码 + PAKE、tsnet、更多客户端配置写器。

## 验收路径

1. 入口：控制端 Mac 终端 `aru up`；目标机终端一条安装命令 + `aru join`。
2. 步骤：Mac 上 `aru up` → 复制输出的安装命令与邀请串 → 目标机运行安装命令、粘贴邀请串 → 自检通过 → 控制端确认 → 目标机按提示点系统授权 → 目标机本地验收通过 → 控制端 Agent `aru lease acquire --device <名> --desktop` 截图成功并归还。
3. 预期：用户操作只有「运行命令、粘贴邀请串、控制端确认一次、点系统授权」；无 Tailscale 的同局域网两机跑通；故意改错指纹时四路通道均拒绝并给一句原因。
