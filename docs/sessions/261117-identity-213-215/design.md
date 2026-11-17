# DESIGN-note：在役设备换凭据迁移 + 租约持有凭证（#213 #215）

## 目标

- #213：已在役的设备可以用 `aru pair --replace <设备>` + `aru join` 迁移到 join 安装的常驻服务。设备名、已有授权和适配器配置全部保留。
- #215：多个 Agent 共用同一个令牌时，每个租约只有申请者自己能用。别人被拒时，能看到这个资源被谁占着、什么时候到期。

## 非目标

- 不做每会话或每派发一个独立 Agent 令牌，不和 delegate 做签发集成。
- 不新增 `admin device remove`；不支持设备改名。
- 不做隐式替换。网关不根据节点自报的设备名推断「这是同一台设备」。
- 持有者标签只用来排查，不参与鉴权。

## 为什么不是分区 / 删除 / 约定

- **分区**：#215 的根本做法本来是「每个 Agent 一个令牌」。但本机所有 Agent 都能读到同一个令牌文件，信任边界就是这个令牌，再细分令牌并不能多出真正的隔离，只会多出签发和回收的运维。真正要分开的是「租约」这一层：谁申请到的租约，只有谁能用。#213 的分区已经存在：设备名是身份，节点令牌是凭据。
- **删除**：#213 不能只删文档里的「迁移路径」。#81 的修复、join 引导的授权，只能经 join 安装的服务送到在役设备上，删了就等于这些修复永远到不了在役设备。#215 删掉的是租约号的持有含义：租约号退化为公开标识，持有凭证改为另发。
- **约定**：「同令牌下的 Agent 别动别人的租约」这种约定已经靠不住：`aru status` 和 BUSY 错误都会公开租约号，误用不需要任何恶意。「迁移前先手动删设备」没有对应命令，而且会丢授权。

## 方案要点与已否决方案

### #213：显式替换配对

- **要点**：
  1. `aru pair --replace <设备>`：管理员在建配对时声明要替换的设备，`pairings` 表新增 `replace_device` 列。redeem 上报的设备名必须等于 `replace_device`，否则报 BAD_REQUEST。普通配对遇到重名，仍然返回 CONFLICT。
  2. 批准前置条件，任何一条不满足都 fail fast（CONFLICT，并写明是哪一条）：设备存在；平台与现有设备一致；没有活跃或待回收的租约；没有在途调用；没有处于 quarantined 的资源。不做隐式回收，管理员先用 `admin lease revoke` / `admin device clear` 处理。批准时不插设备行，也不改授权。
  3. `collect` 在同一个事务里换证：签发新节点令牌，吊销设备当前令牌（按 `devices.node_token_id`，不只吊销配对自己签发的那张），更新 `devices.node_token_id`。事务提交后调用 `nodeTokenRevokedDisconnect` 断开旧连接。
  4. 授权按设备名保留，不自动增删。批准响应列出申报资源与现有授权的差异，只展示，不执行。
  5. 节点配置要能完整表达在役设备（卡 A2）。旧手工部署的启动方式是 `node run --gateway --device --data-dir [--allow-exec]`，适配器配置（如 `ego-profiles.json`）放在数据目录里。join 装的服务执行的是 `node run --config node.json`，而 `node.json` 没有 `allow_exec` 字段（`node/config_file.go:16-22`），所以用 join 装的节点永远开不了 exec 和 ego，这一点对新设备同样成立。修法：`node.json` 增加 `allow_exec` 字段；`aru join --allow-exec` 把它写进去，这是设备端的显式同意；`node run --config` 读取该字段，与命令行的显式参数冲突时报错。迁移时用 `--data-dir` 指向旧数据目录，适配器配置原地保留。替换模式下批准不改授权，所以 join 申报哪些资源不影响迁移。
- **已否决**：
  - 按名字隐式替换，包括 PR #220 的「从未连接即替换」：名字是节点自报的，按名字推断等于让自报者继承这台设备的全部授权。#220 的场景改走 `--replace` 即可覆盖。
  - 迁移时让用户用 `--device-name` 换名：已有授权全部失效。
  - 用 `admin device retoken` 加手工写 `node.json` 拼出迁移流程：绕开了 join 的自检和服务安装，正是 #81 修复到不了在役设备的原因。

### #215：租约持有凭证（lease handle）

- **要点**：
  1. 申请租约必须带 `holder` 标签，1–64 个可打印字符，例如会话名、派发号。缺失时报 BAD_REQUEST。
  2. 申请成功后，网关返回 `lease` 句柄 `<lease_id>.<secret>`，secret 为 128 位随机数。网关只存 secret 的哈希，新增 `leases.holder_key_hash` 和 `leases.holder_label` 两列。
  3. 所有以持有者身份操作租约的接口都必须出示句柄，校验条件为「令牌一致 + secret 哈希一致」。覆盖调用、exec、续租、延长、释放、文件上传和下载、取消调用、查询单个租约。只给裸租约号时报 UNAUTHORIZED，消息为 `lease handle required`。
  4. 租约号保持为公开标识：status、BUSY、审计、`admin lease revoke` 照旧使用。secret 不进日志、不进审计、不发给节点。
  5. BUSY 错误和 `aru status` 的被占资源行展示 `holder_label` 和到期时间，可见范围是对该资源有授权的令牌。管理员另外能看到令牌 ID。
  6. 客户端：`--lease` 和 MCP 的 lease 参数接受句柄，原样透传；`aru lease acquire` 新增必填参数 `--holder`；`skills/aru/SKILL.md` 同步更新。
  7. 迁移：升级前的活跃租约 `holder_key_hash` 为空，没有句柄可用，任何持有者操作都会被拒，只能等过期或由管理员回收。不做兼容放行。
- **已否决**：
  - 每会话一个独立令牌（codex 的建议）：令牌文件对本机所有 Agent 可读，多出来的隔离并不存在；签发和回收还要和 delegate 集成。
  - 令牌下加会话密钥，由环境变量注入（opus 的建议，上一轮对用户的推荐）：CLI 每次调用都是一个新进程，要靠启动方注入环境变量，所有 Agent 的启动器都得改；缺了变量要么全部失败，要么回退，回退是禁止的。持有凭证随租约签发，就不再依赖启动器。
  - 把租约号本身当密钥：租约号已经公开，在 `routes_status.go:70-75` 和 `lease/lease.go:213` 都能看到。
  - holder 标签设为可选：可选就会有人不填，排查时又回到原点。

## 关键不变式

1. [实测] 普通配对遇到重名仍然返回 CONFLICT，看 `gateway/store_pairing.go:495` 附近；卡 A1 的测试锁定。
2. [实测] 替换完成后，设备的旧节点令牌已吊销，旧连接已断开；卡 A1 测试断言旧令牌 hello 被拒、`tokens.revoked_at` 非空。
3. 替换前后，`token_resources` 中该设备的行逐字节不变；卡 A1 测试锁定。
4. 同一令牌下，不持有句柄的调用方对别人的租约做调用、续租、释放、文件操作、取消调用，全部被拒；卡 B 用表驱动测试覆盖每个入口。
5. secret 只出现在 acquire 的响应里：日志、审计、status、BUSY、发给节点的帧里都没有；卡 B 测试抓取这些输出并断言不含 secret。

## 待验证前提

1. [推断] 取消调用按用户粒度查找（`gateway/routes_call.go:42`、`findCallForIdentity`），卡 B 实现前先核对。
2. [推断] 旧手工部署的节点配置全在脚本环境变量里，需要到 duola 和 mba 上核对，作为卡 A2 的配置迁移输入。

## 验收路径

1. #215 入口：两个 shell 共用同一个 Agent 令牌。A 执行 `aru lease acquire --holder A ...` 拿到句柄；B 只拿裸租约号执行 `aru call`、`aru lease release`，被拒；B 申请同一资源，收到 BUSY，错误里带有 `holder=A` 和到期时间；A 用句柄调用并释放，成功。
2. #213 入口：生产环境里的 duola 迁移。管理员先确认 duola 没有活跃租约，执行 `aru pair --replace duola`，在 duola 上执行 `aru join`，批准；duola 重新上线，令牌授权不变；手动结束 `aru.exe`，一分钟内恢复在线且只有一个进程（这同时是 #81 的验收）。
