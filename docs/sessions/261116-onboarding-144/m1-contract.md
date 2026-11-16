# M1 接口契约：配对（pairing）、追加授权、`up` / `pair` / `join` 骨架

上位设计：`design.md`（同目录）。本文件锁定 M1 各卡共享的接口，执行器不得自行改动；需要改先提范围申请并说明理由。
依赖 M0-P2 已合入的 `internal/tlspin`（`PinnedHTTPClient`）、`gateway.EnsureTLSIdentity` / `TLSPin`、`gateway run --tls`、`--gateway-pin` / `ARU_GATEWAY_PIN`。

## 0. 不变式

1. 令牌只存哈希（含节点令牌、配对秘密、节点会话密钥）。
2. 配对秘密只在兑换（redeem）时出现一次；兑换后的后续请求只凭 `pairing_id + session_key`。
3. 设备创建、节点令牌签发、向 Agent 令牌追加资源授权，在 **approve 同一事务**里完成（节点令牌在 collect 时签发，见 §2.4）。
4. 「单次」= 单次 enrollment：一个 pairing 最多产生一台设备；collect 可重复调用以恢复丢失的响应。
5. 所有未认证配对端点的失败响应不区分「不存在 / 过期 / 已用 / 秘密错」。
6. 不自动重试、不 fallback；调用至多一次语义不变。

## 1. 数据（新迁移 `gateway/sql/0400_pairings.sql`）

表 `pairings`：

| 列 | 说明 |
|---|---|
| `id` TEXT PK | `p_` + 随机；进邀请串 |
| `secret_hash` TEXT | 秘密（≥128 bit 随机）的哈希；兑换后置空 |
| `grant_token_id` TEXT | approve 时要追加授权的 Agent 令牌 id（创建时必填） |
| `state` TEXT | `open` → `pending` → `approved` → `consumed`；或 `rejected` / `expired` / `failed` |
| `created_at`, `expires_at` | 兑换截止（默认 10 分钟） |
| `approve_deadline` | 兑换后批准截止（默认 30 分钟） |
| `failures` INTEGER | 秘密/会话密钥错误次数；达到 5 → `failed` |
| `session_key_hash` TEXT | 兑换时节点提供的会话密钥哈希 |
| `device_name`, `platform`, `offered_resources`(JSON) | 节点兑换时上报 |
| `approved_resources`(JSON) | approve 时管理员确认的资源 |
| `device` TEXT | approve 创建的设备名 |
| `node_token_id` TEXT | 最近一次 collect 签发的节点令牌 id |

## 2. HTTP 端点

### 2.1 `POST /v1/admin/pairings`（admin）
请求 `{"grant_token_id":"<agent 令牌 id>","ttl_seconds":600}` → 响应 `{"pairing_id","secret","expires_at"}`。`secret` 只在此响应出现一次。`grant_token_id` 必须是存在且未吊销的 agent 令牌，否则 `BAD_REQUEST`。

### 2.2 `GET /v1/admin/pairings`（admin）
列出 `pending` 与 `approved` 的配对（不含秘密），字段：`pairing_id, state, device_name, platform, offered_resources, expires_at, approve_deadline`。

### 2.3 `POST /v1/admin/pairings/approve` / `.../reject`（admin）
approve 请求 `{"pairing_id","resources":["desktop:agent-desktop", "echo"]}`；`resources` 必须是 `offered_resources` 子集，且不得含 `exec`（exec 走既有显式开启路径，M1 不经配对授予）。**同一事务**：建设备（名取 `device_name`；重名 → `CONFLICT`，不改名不覆盖）、对 `grant_token_id` 追加 `device:resource` 授权、state=`approved`。reject：state=`rejected`。

### 2.4 未认证配对端点（不带 Authorization；限速）
- `POST /v1/pair/redeem` `{"pairing_id","secret","session_key","device_name","platform","offered_resources":[...]}` → `{"state":"pending"}`。仅 `open` 且未过期可兑换；成功后 `secret_hash` 置空、存 `session_key_hash`。失败计数、统一错误 `PAIRING_REJECTED`（新错误码，消息不区分原因）。
- `POST /v1/pair/collect` `{"pairing_id","session_key"}` →
  - `pending`：`{"state":"pending"}`
  - `approved`：签发新节点令牌（若已有 `node_token_id` 先吊销旧的——恢复丢失响应），返回 `{"state":"approved","device","node_token"}`
  - 其他：`PAIRING_REJECTED`
- 节点首次以该令牌成功建立 WebSocket 时，配对 state=`consumed`；此后 collect 返回 `PAIRING_REJECTED`。
- 限速：每个 pairing 失败 5 次即 `failed`；`/v1/pair/*` 全局固定窗口限速（常量，执行器定值并写测试）。

### 2.5 `POST /v1/admin/tokens/grant`（admin）
`{"token_id","resources":["<device>:<resource>", ...]}` 对已有 agent 令牌追加精确授权；与 approve 共用同一 store 函数（第二消费者）。不接受通配符。

## 3. 邀请串（`client/invite.go`，`EncodeInvite` / `DecodeInvite`）

`aru1:` + base64url（无填充）的 JSON：
`{"v":1,"release":"<aru version>","addrs":["https://<ip>:<port>", ...],"pin":"sha256:<hex>","pairing_id":"p_…","secret":"…"}`。
解码校验：前缀、`v==1`、`addrs` 非空且全是 `https`、`pin` 合法（`tlspin` 格式）、`release` 与本机 `aru version` 不同 → 报错（成组升级约束）。

## 4. 本机配置（`client/config.go`）

`$XDG_CONFIG_HOME/aru/config.json`（缺省 `~/.config/aru/config.json`，目录 0700、文件 0600）：
`{"gateway":"https://…","gateway_pin":"sha256:…","token_file":"<路径>"}`；令牌本体在 `token_file`（0600），不写进 config.json。
优先级：命令行标志 > 环境变量（`ARU_GATEWAY` / `ARU_GATEWAY_PIN` / `ARU_TOKEN`）> config.json。CLI 与 MCP 共用同一解析（`client` 操作表）。

## 5. 命令

- `aru admin pairing create|list|approve|reject`、`aru admin token grant`：§2 端点的薄 CLI（操作表）。
- `aru pair`（控制端，`--data-dir` 缺省同 `up`）：从 `<data-dir>/admin.token` 取管理员身份、从 `listen.json` 与 TLS 身份取 `addrs` 和 `pin`、从 §4 配置取本机 agent 令牌 id 作 `grant_token_id`，建配对，打印邀请串；随后轮询 pending，交互确认（显示设备名、平台、请求资源、目标 Agent，及「可看屏幕、控制键鼠、使用该用户登录态」说明；非 TTY 时不自动批准，打印 `aru admin pairing approve` 命令）。
- `aru up`（控制端）：离线幂等 reconciler（不需要网关在跑）——数据目录无则 `gateway init`；TLS 身份无则生成；直接经 gateway store（与 `gateway init` 同路径，不走 HTTP）建本机 agent 令牌（已有则复用，令牌写 `token_file`）并写 §4 配置；候选地址 = Tailscale IPv4（`tailscale ip -4` 成功时）+ 私网 IPv4（RFC1918），**不含公网地址**，写入 `<data-dir>/listen.json`。`aru up --run` 在完成上述后前台执行 `gateway run --tls`，以多个 `--listen` 监听候选地址（`gateway run` 支持重复 `--listen`）。M1 中 `pair` 由用户在另一终端执行；M2 安装常驻服务后由 `up` 自动启动服务并调用 `pair`。
- `aru join`（设备端）：从 TTY/stdin 读邀请串（不接受 argv）→ 最小自检（M1：版本一致、数据目录可写）→ 按 `addrs` 顺序以 pin 尝试 `redeem`，首个 TLS 握手成功的地址为准 → 轮询 `collect` 至 approved/拒绝/截止 → 写 `<data-dir>/node.json`（`gateway, gateway_pin, device, token_file`，0600）→ 打印 `aru node run --config <data-dir>/node.json`。
- `aru node run --config <file>`：从 node.json 读取网关、pin、设备、令牌文件；与显式标志冲突时报错（不静默覆盖）。

默认网关数据目录：macOS `~/Library/Application Support/aru/gateway`；Linux `${XDG_DATA_HOME:-~/.local/share}/aru/gateway`；Windows 不作控制端（M1 不支持 `up` / `pair`，明确报错）。

## 6. 拆卡与依赖

- **M1a（网关与协议）**：§1、§2、§3（邀请串编解码）、§6、`aru admin pairing *` / `aru admin token grant`。依赖 P2 合并。
- **M1b（设备端）**：`aru join`、`aru node run --config`。消费 M1a 合并产物（端点、`DecodeInvite`、错误码）。
- **M1c（控制端）**：§4 配置解析、`aru up`、`aru pair`、`gateway run` 重复 `--listen`。消费 M1a 合并产物（admin 端点、`EncodeInvite`）。
- M1b 与 M1c 互不依赖，可并行；最后一张串行收尾卡做跨入口 e2e：`up` → `pair` → `join` → approve → `node run --config` → echo 调用（无 Tailscale；候选地址为测试环境的私网地址，测试可经环境变量注入候选地址列表以避免依赖宿主网卡）。

## 7. 新错误码（只加在 `proto/errors.go`）

`PAIRING_REJECTED`、`INVITE_INVALID`、`INVITE_VERSION_MISMATCH`。
