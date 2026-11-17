# 生产网关迁移到内置 TLS：代码现状调研与迁移手册草案（#238）

只读调研，基线 `544020dc7ac605ee2a62eacbd16b4ceb2837a945`。每条结论带文件:行证据；地址、令牌一律用占位符。

## 1. 开启 TLS

**开关是 `aru gateway run --tls`（布尔 flag），没有环境变量。**

- flag 定义：`cmd/aru/main.go:234`；传入 `gateway.Run(listens, dataDir, storageLimit, tlsEnabled)`：`cmd/aru/main.go:239` → `gateway/gateway.go:234`。
- `gateway.Run` 内对**每个** `--listen` 地址做 `tlsListener` 包装并打启动日志 `tls pin=<pin>`：`gateway/gateway.go:258-268`。
- `aru up` 两条路径恒为 TLS：前台 `--run` 调 `gateway.Run(..., true)`（`cmd/aru/up.go:170-172`）；服务安装固定生成 `gateway run --tls` 参数（`cmd/aru/up_install.go:60-66` `gatewayServiceArgs`）。

**TLS 身份的生成位置与时机：**

- 首次以 `--tls` 启动时由 `gateway.EnsureTLSIdentity` 生成：`gateway/tls_identity.go:28-47`。落在 `<data-dir>/tls/`：`gateway-key.pem`（0600）+ `gateway-cert.pem`（0644），目录 0700（`gateway/tls_identity.go:23,29-32`）；ECDSA P-256 自签，10 年有效期，SAN 仅 localhost/127.0.0.1（pin 模式不校验主机名，`gateway/tls_identity.go:62-72`）。
- 已有身份直接复用，重启 pin 不变；证书在而私钥读不了（半损）直接失败，不静默重建——重建会换 pin 使全部客户端失效（`gateway/tls_identity.go:34-42`）。
- **`gateway init` 不生成身份**（只写 admin.token，`gateway/gateway.go:206-230`）；`gateway tls-pin` 是只读查询，身份不存在时报错并提示先跑 `gateway run --tls`（`gateway/tls_identity.go:98-112`，`cmd/aru/main.go:243-259`）。

**`listen.json` 只由 `aru up` 体系生成：**

- `gateway.ReconcileLocal`（`gateway/bootstrap_local.go:21-55`）依次：开库（幂等 migrate）→ 校验/生成 admin.token → 生成 TLS 身份 → 生成 local agent token（`agent.token`）→ 写 `listen.json`（`bootstrap_local.go:49,129-136`）。`gateway run` 本身不读写 `listen.json`。
- listen/addrs 来自本机候选 IPv4 探测 + `--port`（默认 8443，`cmd/aru/up.go:25-26,53,85-89`；addrs 恒为 `https://` 前缀）；可用 `ARU_UP_CANDIDATE_IPS` 显式指定候选（`cmd/aru/up.go:25,227-247`）。

**对已有数据库的数据目录开启 TLS 是否安全：安全。**

- `EnsureTLSIdentity` 只在 `tls/` 子目录新增文件，不触碰 `aru.db`；设备、令牌、审计都在库里（`gateway/gateway.go:158`，`gateway/tls_identity.go:28-47`）。
- `gateway.Run` → `Open` 只跑幂等迁移（`gateway/gateway.go:143-155`）。
- 若经 `aru up` 补齐 reconcile 状态：`ensureLocalAdminToken` 先校验已有 admin.token 与 tokens 表的活动 admin 一致，不一致直接失败不重置（`gateway/bootstrap_local.go:58-80`）；local agent token 是**新增**一条 agent 令牌（`bootstrap_local.go:90-113`），不影响现有令牌。二次 up 幂等有 e2e 锁死（`cmd/aru/up_pair_e2e_test.go:196-209`：二次 up 后 listen.json/config.json/token 文件/pin/token 数全部逐字节不变）。

**systemd system unit（`User=aru`，数据目录 `/var/lib/aru`）需要改的参数：**

- 现状模板 `packaging/linux/aru-gateway.service:21`：`ExecStart=/usr/local/bin/aru gateway run --listen ${ARU_LISTEN} --data-dir ${ARU_DATA_DIR}`，无 `--tls`。
- 迁移改两处：`/etc/aru/gateway.env` 里 `ARU_LISTEN=<GATEWAY-IP>:<PORT>` 换成 TLS 监听地址；unit 文件 ExecStart 追加 `--tls`。目标形态与 `gatewayServiceArgs` 产物一致：`gateway run --tls --listen <addr> [--listen <addr>...] --data-dir <dir>`（`cmd/aru/up_install.go:60-66`）。
- 无需改安全指令：TLS 身份在 `/var/lib/aru/tls/` 下，unit 已有 `StateDirectory=aru`、`UMask=0077`、`ReadWritePaths=/var/lib/aru`（`packaging/linux/aru-gateway.service:14-25`）。防火墙放行新端口即可。

## 2. 双监听（HTTP + HTTPS 同时）

**当前不能。** `gateway.Run` 的 `tlsEnabled` 是单个 bool，作用于 `--listen` 列表的全部地址（`gateway/gateway.go:258-268` 对每个 listener 统一转 TLS）；`--tls` 是进程级开关（`cmd/aru/main.go:234`），同一进程要么全 TLS 要么全 HTTP。

**最小改动估算（本卡只读，未改代码）：** 给监听地址引入逐地址 TLS 标记，两种等价形状——a) 地址带 scheme 前缀（`https://<addr>` 转 TLS，裸地址走 HTTP）；b) 新增可重复的 `--listen-tls` flag 与 `--listen` 分列。改动点：

- `gateway.Run` 监听循环按标记分支：约 10-15 行（`gateway/gateway.go:254-268`，listeners 已是逐个创建、逐个 `http.Serve` 的结构，`gateway/gateway.go:278-296`，无需动服务循环）；
- `cmd/aru/main.go` flag 接线：约 5 行；
- `cmd/aru/up_install.go` `gatewayServiceArgs` 如需透传：约 5 行；
- e2e（双监听 + 两侧各自 pin/无 pin 通道校验）：约 40-60 行。

合计纯代码约 20-25 行，含测试约 70-95 行。

**零代码替代（迁移手册采用）：** 迁移窗口内网关只听 TLS，节点逐台改参数重启；节点断连自动重连但地址已变、连旧地址只会持续失败，需设备端改参后重启才恢复（`node/node.go:181-197` 重连循环不换地址）。双进程共库（一个 `--tls`、一个 HTTP，同一 dataDir）技术上 SQLite WAL 支持，但两进程各自跑心跳/清扫/告警扫描（`gateway/gateway.go:180-182` `recoverLeases/startHeartbeat/startSweeper`），告警与清扫重复执行，只可作应急，不写进手册。

## 3. `aru pair` 的管理员路径

**pair 的输入（`cmd/aru/pair.go:44-129`）：**

1. `--data-dir`（`pair.go:46`；缺省 `defaultGatewayDataDir()`：`${XDG_DATA_HOME:-~/.local/share}/aru/gateway`，darwin 为 `~/Library/Application Support/aru/gateway`，`cmd/aru/up.go:196-213`）。
2. **必须已有 config.json**：读 `controlConfigPath()`（XDG_CONFIG_HOME 优先，否则 `~/.config/aru/config.json`，`cmd/aru/up.go:215-227`）；不存在直接报 `run 'aru up' before 'aru pair'`（`pair.go:64-75`）。config.json 提供网关 https URL、pin、agent 令牌文件路径（`cmd/aru/up.go:27-32`）。
3. 读 `<data-dir>/listen.json` 作邀请地址来源（`pair.go:78`；形状校验 listen/addrs 等长非空，`cmd/aru/up.go:374-386`）。
4. 读 `<data-dir>/admin.token` 作管理员令牌（`pair.go:83-86`），经 `LocalAgentTokenID` 校验 config.json 指向的 agent 令牌（`pair.go:88-98`）。
5. `POST /v1/admin/pairings` 建邀请（TTL 600 秒，`pair.go:99-107`；路由 `gateway/routes_pair.go:23`，存储 `gateway/store_pairing.go:206-247`）→ `EncodeInvite` 打包 addrs+pin+pairing_id+secret（`pair.go:115-118`；邀请 addrs 必须 https、pin 必填，`client/invite.go:67-77`）→ 轮询等设备 redeem → 批准（`pair.go:130-200`）。

**数据目录属 `aru` 用户时的运行方式：`sudo -u aru aru pair --data-dir /var/lib/aru`。**

- admin.token 与 dataDir 都是 0600/0700 属 `aru`（`gateway/bootstrap_local.go:74` `writePrivateFile`；deploy 流程 `docs/deploy.md` gateway 段 `install -d -o aru`），管理员本人账号读不了，必须以 aru 身份跑。
- `aru` 用户 shell 是 `/usr/sbin/nologin`（`docs/deploy.md` useradd 行），但 `sudo -u aru <命令>` 直接执行二进制不经登录 shell，无阻碍。
- HOME 归属：`sudo -u aru` 下 HOME 指向目标用户 home（本部署是 `/var/lib/aru`，deploy 的 useradd `--home-dir /var/lib/aru`），config.json 会落在 `/var/lib/aru/.config/aru/config.json`；为避免歧义建议显式 `sudo -u aru env HOME=/var/lib/aru aru ...`。
- pair 要求网关**在线**（建邀请是对运行中网关的 API 调用，`pair.go:99-107`）；stdin 用于批准确认，非 TTY 时打印手工批准命令后退出（`pair.go:158-162`，命令含 `ARU_GATEWAY/ARU_GATEWAY_PIN/ARU_TOKEN` 三个 env，`pair.go:268-276`）。
- **生产现状缺口**：手工部署只跑过 `gateway init`，没有 config.json 与 listen.json。迁移时先以 aru 身份跑一次 `aru up --data-dir /var/lib/aru`（幂等，见问题 1）补齐；多网卡主机用 `ARU_UP_CANDIDATE_IPS=<IP>` + `--port <PORT>` 控制写入 listen.json 的地址集（`cmd/aru/up.go:53,227-247`；公网候选被过滤，e2e 断言 `cmd/aru/up_pair_e2e_test.go:190-192`）。

## 4. 现有节点改造

**路径 A：手工节点（flag/env 启动）直接改参数——无需重新 pair，推荐。**

- 参数（`cmd/aru/main.go:296-306`）：`--gateway`（网关 URL）、`--token`（env `ARU_TOKEN`）、`--gateway-pin`（env `ARU_GATEWAY_PIN`，格式 `sha256:<64 hex>`，`main.go:306`）。
- pin 非空时 URL 必须 https：`node.New` 构造期经 `tlspin.PinnedHTTPClient` 校验，报 `GATEWAY_PIN_REQUIRES_HTTPS`，零请求发出（`node/node.go:109`，`internal/tlspin/tlspin.go:76-90`；e2e `cmd/aru/tls_pin_e2e_test.go` TestE2ETLSPinRequiresHTTPSNoRequest）。
- pin 校验失败是配置性错误：节点直接退出，不进重连循环（`node/node.go:186-190`）；WS 与 HTTP 共用同一 pinned transport（`node/node.go:33-37,109-111`，WS 经 `toWS` 转 wss，`node/node.go:202,573`）。
- **设备端动作**：改启动参数/env（`ARU_GATEWAY=https://<GATEWAY-IP>:<PORT>` + 新增 `ARU_GATEWAY_PIN=<PIN>`）并重启节点进程。Mac LaunchAgent 改 plist 的 `ARU_GATEWAY` 并新增 `ARU_GATEWAY_PIN` 键；Windows 改 `run-node.ps1`/重跑 `install-node.ps1`（加 pin 参数位）。节点令牌、设备名、资源授权全部不变；网关侧无需任何操作。
- pin 获取：网关主机 `sudo -u aru aru gateway tls-pin --data-dir /var/lib/aru`（`cmd/aru/main.go:243-259`），或网关启动日志 `tls pin=` 行（`gateway/gateway.go:268`）。

**路径 B：`pair --replace` + `join --replace`（#213 / PR #229）——适用于 node.json/--config 模式节点，或想顺带轮换凭据。**

- 管理员：`aru pair --replace <device>`（`cmd/aru/pair.go:47` → `replace_device`，`gateway/routes_pair.go:31-38` → `createPairingWithReplace` 校验设备存在，`gateway/store_pairing.go:220-226`）。
- 设备端：`aru join` 粘贴新邀请，**复用旧数据目录**并 `--device-name <旧设备名>`（deploy.md "Migrate an existing manually deployed device" 第 3 步）；redeem → 批准（replace 模式 resources 必须为空、保持现有授权，`gateway/store_pairing_replace.go:48-51`）→ collect 时签发新 node token、撤销旧 token 并断开旧 WebSocket（`gateway/store_pairing.go:434-456`，`gateway/routes_pair.go:105-107` `nodeTokenRevokedDisconnect`，撤销语义 `gateway/auth.go:241`）→ join 重写 node.json（gateway/gateway_pin 必填，`node/config_file.go:40-47,96-100`）并重装常驻服务（`node/join.go:88-141`）。
- 两种方式设备端差异：路径 A 只改参数重启（几秒）；路径 B 要完整跑一次 join（redeem+等待批准+服务重装），且旧凭据被轮换。对手工 flag/env 节点走路径 B 反而引入不必要的凭据轮换与配对流程。

## 5. Agent 客户端（CLI 与 `aru mcp`）

- CLI 与 MCP 共用 `client.resolveConn`，优先级 **flag > env > config.json**（`client/config.go:119-165`，文件头注释 `config.go:1-3`）：
  - flag：`--gateway-pin`（`client/ops.go:96-101` `envParams`，对所有 op 生效）；
  - env：`ARU_GATEWAY_PIN`（`client/config.go:127-129`；`ARU_GATEWAY`/`ARU_TOKEN` 同段）；
  - config.json：`gateway_pin` 键（`client/config.go:151-152`；`client.ConfigFile` `config.go:27-32`；读盘时全量校验 0600 权限，`config.go:63-71`）。
- 显式给出 `--gateway` + `--token` 时 config.json 整体不参与（懒加载，`config.go:130-132`）——回滚期临时切回 HTTP 用这条通道。
- `aru mcp install` 注册项不含任何凭据/env（`cmd/aru/mcp_install.go:3-7`），`aru mcp` 运行时经 resolveConn 从 config.json 解析——控制端跑过 `aru up` 后 MCP 侧无需改动。
- pin 取值来源（三处，任选其一）：
  1. 网关主机 `aru gateway tls-pin --data-dir /var/lib/aru`（`cmd/aru/main.go:243-259`）；
  2. 网关启动日志 `tls pin=` 行（`gateway/gateway.go:268`）；
  3. 控制端 config.json 的 `gateway_pin`（`aru up` 写入，`cmd/aru/up.go:160-165`）。
- deploy.md 的 agent.env（"Local agent onboarding" 段）需增加 `ARU_GATEWAY_PIN=<PIN>` 一行；MCP stdio 的 env JSON 同理（deploy.md 对应示例）。

## 6. 迁移手册草案

占位符：`<GATEWAY-IP>`（网关地址）、`<PORT>`（新 TLS 端口，如 8443）、`<OLD-PORT>`（现 HTTP 端口，如 8080）、`<PIN>`（`sha256:` 指纹）、`<DATA-DIR>`（`/var/lib/aru`）。

**标 ⏸ 的步骤需要网关停机；标 🔧 的步骤需要设备端人工操作。**

### 准备（不停机）

1. 确认网关版本含 TLS 支持（`aru version`；`gateway tls-pin` 子命令存在）。三端同版本是既有约束（deploy.md 升级段）。
2. 确认无活动租约、无隔离资源（`aru status`、`aru admin device list`；deploy.md 迁移段同款前置）。
3. ⏸ 停网关并完整备份 `<DATA-DIR>`（SQLite WAL 停服后整目录拷贝，缺 `-wal`/`-shm` 不算备份——deploy.md 回滚段）。可顺带完成版本升级。做完本步先重启回 HTTP，恢复服务，等待维护窗口：备份本身可提前做，重启只有几秒。
4. 以 aru 身份补齐 up 状态（幂等，不重建库）：

   ```bash
   sudo -u aru env HOME=/var/lib/aru \
     ARU_UP_CANDIDATE_IPS=<GATEWAY-IP> \
     /usr/local/bin/aru up --data-dir /var/lib/aru --port <PORT>
   ```

   产物：`<DATA-DIR>/listen.json`（addrs 为 `https://<GATEWAY-IP>:<PORT>`）、`/var/lib/aru/.config/aru/config.json`（gateway、gateway_pin、token_file）、`<DATA-DIR>/agent.token`、`<DATA-DIR>/tls/`（身份）。已有 admin.token 会被校验而非重置。
5. 记录 pin：`sudo -u aru /usr/local/bin/aru gateway tls-pin --data-dir /var/lib/aru` → `<PIN>`。

### 切换（⏸ 网关停机窗口）

6. ⏸ 改 `/etc/aru/gateway.env`：`ARU_LISTEN=<GATEWAY-IP>:<PORT>`；改 unit 文件 ExecStart 加 `--tls`（对齐 `packaging/linux/aru-gateway.service:21`）；防火墙放行 `<PORT>`。`sudo systemctl daemon-reload && sudo systemctl restart aru-gateway.service`。
7. 验证网关：服务日志出现 `tls pin=<PIN>` 且与第 5 步一致；管理端 `ARU_GATEWAY=https://<GATEWAY-IP>:<PORT> ARU_GATEWAY_PIN=<PIN> ARU_TOKEN=<ADMIN> aru status` 返回正常。此时所有设备 offline（旧地址已死），属预期。

### 逐台迁移（网关不停机；每台 🔧）

8. 🔧 手工节点（flag/env 启动）：改 `ARU_GATEWAY=https://<GATEWAY-IP>:<PORT>`、新增 `ARU_GATEWAY_PIN=<PIN>`，重启节点（Mac plist + `launchctl`；Windows 重跑 install 脚本或改 `run-node.ps1`）。验证 `aru node doctor`。
9. 🔧 node.json 节点（join 安装）：小改——编辑 `<node-data-dir>/node.json` 的 `gateway` 与 `gateway_pin` 两键（文件 0600，`node/config_file.go:96-100` 校验必填）后重启节点服务；或走轮换——控制端 `aru pair --replace <device>`，设备端 `aru join` 复用旧数据目录 + `--device-name <旧名>`，控制端批准（授权不变，旧节点令牌自动撤销）。
10. Agent 客户端（无停机）：agent.env / MCP env 的 `ARU_GATEWAY` 改 https 并增加 `ARU_GATEWAY_PIN=<PIN>`；控制端本机走 config.json，无需改。
11. 每台迁移完做闭环验证：控制端 `aru doctor --device <device> --test`；`aru status` 确认 online。

### 回滚

- 全部或部分设备回 HTTP：⏸ unit 去掉 `--tls`、`ARU_LISTEN=<GATEWAY-IP>:<OLD-PORT>`，重启网关；🔧 各设备把 `ARU_GATEWAY` 改回 `http://<GATEWAY-IP>:<OLD-PORT>`、去掉 `ARU_GATEWAY_PIN`，重启节点。TLS 身份与 pin 留在数据目录无副作用（不用即可，下次切换复用）。
- 回滚期管理端命令：显式传 `--gateway http://... --token`，不要读 config.json（config.json 的 https+pin 与 HTTP 网关组合会在客户端构造期报 `GATEWAY_PIN_REQUIRES_HTTPS`，`internal/tlspin/tlspin.go:88-90`；resolveConn 懒加载让显式参数整体绕开 config.json，`client/config.go:130-132`）。
- 回滚后如需再次 `aru up`：其 addrs 恒为 https（`cmd/aru/up.go:88`）且会校验 config.json 的 gateway 在候选地址集内、pin 与身份一致（`cmd/aru/up.go:106-121`），与纯 HTTP 网关不兼容——回滚状态下不要跑 `aru up`，管理端用显式参数即可。

### 停机与人工操作汇总

- 网关停机：仅第 3、6 步（秒级重启；第 3 步可拆到维护窗口外）。期间全体设备 offline、在途租约随过期清扫，务必先做第 2 步确认。
- 设备端人工：第 8/9 步逐台执行（改参数 + 重启节点服务）；无 Mac 隐私授权重授问题（二进制与签名不变）。

## 7. 设计文档改写建议（`docs/designs/agent-remote-use.md:324`，Open Questions 8）

原文：

> 8. **开源时的 TLS：** 默认绑 tailnet IP，靠 WireGuard 加密。无 Tailscale 的用户需要反向代理，文档说明即可，还是内置？

建议改写为已决策条目（移出 Open Questions 或标记已解决）：

> 8. **开源时的 TLS（已决策，#238 落地）：** 已内置，不依赖 Tailscale，无需反向代理。网关以 `--tls` 在数据目录 `<tls>/` 生成并长期复用自签 ECDSA P-256 身份；pin 为证书 SPKI 的 SHA-256（`aru gateway tls-pin` 查询，重启不变），客户端与节点以 `--gateway-pin` / `ARU_GATEWAY_PIN` 固定指纹，pin 即信任锚，不校验系统 CA 与主机名。默认部署路径（`aru up`）恒为 pinned HTTPS；手工部署的纯 HTTP 仅限私有 overlay，迁移见 TLS 迁移手册。反向代理降级为可选项（仅当需要域名与统一证书时）。

## 调研中确认的边界（不影响结论）

- `gateway run` 不校验 listen 地址与 listen.json 的一致性；两处来源（systemd env 与 up 的 listen.json）需迁移时人工保持同步（第 4、6 步）。
- `aru up` 的 config.json 属主与权限有硬校验（0600/0700，`cmd/aru/up.go:246-267`、`client/config.go:63-71`）；一律经 `sudo -u aru` 生成与使用，避免 root 弄乱属主。
- 邀请串 TTL 600 秒（`cmd/aru/pair.go:106`），迁移窗口内逐台 pair 需现场完成 redeem。
