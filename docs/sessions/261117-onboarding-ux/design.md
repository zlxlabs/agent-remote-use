# DESIGN-note：新用户上手流程补齐（常驻网关、统一自检、人可读状态、审计查询）

## 目标

新用户在「Agent 跑在常开的 Mac，另有 Windows 和 MacBook Air」场景下按 README 走完一遍：网关关终端、重启后仍在；每一步卡住都有一条命令能说清卡在哪一层、下一步做什么；人能直接看懂设备和租约状态，能查到最近的调用记录。

来源：2026-11-17 会话评审（codex 与 opus 两家顾问独立评审，主脑核对代码），用户拍板「bug + 常驻 + doctor 全排；暂不做 UI，先做 status 表格与审计查询」。

## 非目标

- Web 控制台、菜单栏 App、实时画面、人工接管（设计文档「第一版不做」仍成立）。
- 一个邀请串多台设备复用（单次邀请、逐台批准不退化）。
- `aru pair --yes` 或任何自动批准。
- 网关 LaunchDaemon / 免登录开机启动（只做用户级常驻，需要自动登录这一约束写进文档）。
- 浏览器 profile、cua、exec、agentdevice 的一键配置。
- `aru up` 在 pair 前自动进入配对；`aru up --uninstall`（停止命令写进文档即可）。
- 控制端 `aru admin` 命令自动读取 `admin.token`（另议，不在本批）。

## 卡与依赖

| 卡 | 内容 | 依赖（具体产物） |
| --- | --- | --- |
| C1（在飞） | #190 Windows 终端检测 | 无 |
| C2（在飞） | #191 授权引导 argv | 无 |
| B2-a | `aru up --install` + plist 补 `--tls` + ADR 0002 + 本文件入库 | 无 |
| B2-b | `install.sh` 控制端角色 + pair 打印钉版本安装命令 | C1 合并 SHA（同改 `cmd/aru/pair.go`） |
| B3-a | 统一 `aru doctor`（含 `--device --test`） | 无（读 `permissions.json` 现有格式） |
| B3-b | pair 批准后等上线 | B2-b 合并 SHA（同改 `cmd/aru/pair.go`） |
| B3-c | `aru status` 表格 / `--watch` | 无 |
| B3-d | `GET /v1/admin/calls` + `aru admin audit list` | 无 |
| B3-e | README / deploy 中英文档收口 | 以上全部合并 SHA |

可立即并行：B2-a、B3-a、B3-c、B3-d。

## 为什么不是分区 / 删除 / 约定

- **分区**：控制端与节点角色已分区（`config.json` vs `node.json`），新命令按这条分区判角色，不另造角色配置。
- **删除**：首次闭环的「测试调用」不塞进 `aru pair`（批准时 Mac 授权多半还没点完，调用必然失败，会把「配对成功」误报成失败），挪到显式的 `aru doctor --device <名> --test`。
- **约定**：常驻网关复用 `aru up` 的数据目录和 `listen.json`，不新增配置文件；plist / unit 只写路径，不写令牌和 pin，与节点服务同约定。

## 方案要点与已否决方案

- **要点**：
  1. 第一批（已派）：#190 Windows 终端检测；#191 授权引导 argv。
  2. `aru up --install`（卡 B2-a）：在 `aru up` 现有准备流程之后，安装并启动用户级网关服务——macOS 写 `~/Library/LaunchAgents/com.zlxlabs.aru-gateway.plist` 并 `launchctl bootstrap gui/<uid>`；Linux 写 systemd user unit 并 `systemctl --user enable --now`；Windows 仍拒绝。服务命令固定为 `<aru 绝对路径> gateway run --tls --listen <listen.json 每一项> --data-dir <同一目录>`。已加载则替换（bootout 再 bootstrap / restart）。装完用带 pin 的 HTTPS 请求 `GET /v1/status` 等就绪（有上限的等待，超时报错退出 1，不重试安装）。同时修 `packaging/macos/com.zlxlabs.aru-gateway.plist` 补 `--tls`。新 ADR 0002 取代 ADR 0001 中「不加 gateway install / 不自动 launchctl」一条。
  3. 控制端安装角色 + pair 打印钉版本安装命令（卡 B2-b）：`install.sh` 读环境变量 `ARU_ROLE=control`（脚本现拒绝任何参数，用环境变量）时跳过 agent-desktop 下载与签名 setup，结尾提示 `aru up --install`；`aru pair` 在邀请串之前打印 Windows / macOS 两条安装命令，URL 钉到当前二进制版本的 release tag（`releases/download/v<ver>/…`，`ARU_RELEASE_URL` 同步钉住），dev 构建不打印。
  4. 统一 `aru doctor`（卡 B3-a）：顶层只读命令。有 `config.json` 跑控制端检查：网关服务是否加载、`listen.json` 地址是否仍在本机网卡上、带 pin 访问 `/v1/status` 是否成功、各设备在线与资源摘要。有 `node.json` 跑节点检查：节点服务是否加载、带 pin 访问网关是否可达、读取节点数据目录 `permissions.json`（不在终端重新探测 TCC）、macOS 睡眠/锁屏提示。每项输出 `ok / fail / warn` 与一条下一步命令；`--json` 输出结构化结果；任一 fail 退出 1。`--device <名> --test`（控制端）：申请该设备 `desktop:agent-desktop` 租约，调 `list-windows`，只打印窗口数量，归还；忙或不可用如实报告所到层级，不重试。保留 `aru node doctor` 不动。
  5. `aru pair` 批准后等设备上线（卡 B3-b）：批准后轮询 `/v1/status` 直到该设备 online 或到上限（打印「已批准 → 节点已连接」分层），超时提示到目标机跑 `aru doctor`；最后提示 `aru doctor --device <名> --test`。
  6. `aru status` 人可读（卡 B3-c）：stdout 是终端时输出表格（设备、状态、资源、持有者/租约剩余）；非终端或 `--json` 时输出与现在逐字节相同的 JSON（Agent 走管道，不受影响）；`--watch` 仅终端下每 2 秒刷新。
  7. 审计查询（卡 B3-d）：admin-only 只读 `GET /v1/admin/calls`（过滤 device、since、limit，默认 50，上限 500），CLI `aru admin audit list`；返回 call_id、lease_id、device、resource、tool、status、created_at、token 用户名、params_hash；不返回 params / result 原文。凭据解析与其它 `aru admin` 命令一致（`ARU_TOKEN` 为管理员令牌），本批不改 admin 凭据来源。
  8. 文档收口（卡 B3-e，最后）：README 中英、deploy 中英同步：五步改为新命令，删「自动授权引导在后续版本」「网关不提供 TLS」等过期句，补「用户级常驻需自动登录」「三台先装同一版本再配对」。
- **已否决**：
  - 可多次兑换的邀请：泄露后可反复用，诱导机械按 y，破坏单次契约。
  - Web 控制台 / 菜单栏 App：本画像用户在终端；菜单栏需签名公证。
  - pair 内自动测试调用：批准时 TCC 未就绪，误报失败。
  - LaunchDaemon 免登录：需 sudo 且网关以 root 运行，换来的只是少一个自动登录。

## 关键不变式

1. [实测] 常驻网关与 `aru up` 用同一 TLS 身份：`gateway run --tls` 与 `aru up` 都读 `<data-dir>/tls/`（opus 核对 `EnsureTLSIdentity`/`tlsListener`）；卡 B2-a 用测试锁：安装生成的服务命令含 `--tls` 且 `--listen`/`--data-dir` 与 `listen.json`、`aru up` 目录一致。
2. [实测] 单次邀请、人工批准、证书 pin、令牌只存哈希四条不退化：本批不改 `gateway/store_pairing.go` 兑换逻辑与 `client/invite.go` 校验。
3. 服务定义不含令牌、网关地址秘密与 pin：B2-a 测试断言生成的 plist/unit 字节。
4. `aru status` 非终端输出与改前逐字节一致：B3-c 测试锁。
5. 审计接口只给 admin、不返回 params/result 原文：B3-d 测试锁（agent 令牌 403；响应无 params 字段）。
6. doctor 只读、`--test` 必归还租约：B3-a 测试锁（echo 资源走完申请/调用/归还，失败路径也归还）。

## 待验证前提

1. [推断] macOS 应用防火墙首次监听是否弹窗；验证入口：真机走查。
2. [推断] 用户级 LaunchAgent 开机后监听地址未就绪时 bind 失败由 launchd KeepAlive 拉起即可恢复；验证入口：真机重启走查。
3. [推断] Mac TCC 授权对象数量（`aru-node` 与 `agent-desktop` 是否都要）；验证入口：#191 修后真机走查。

## 验收路径

1. 入口：README「真实部署」。
2. 步骤：Mac 控制端 `ARU_ROLE=control` 安装 → `aru up --install` → 重开终端 `aru doctor` 全 ok → `aru pair` 复制其打印的钉版本安装命令到 Windows → `aru join` → 批准后看到「节点已连接」→ `aru doctor --device win --test` 打印窗口数 → `aru status` 表格 → `aru admin audit list` 看到该测试调用。
3. 预期：每步无手工拼命令；控制端重启并登录后 `aru status` 设备仍 online。
