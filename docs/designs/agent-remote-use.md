# Design: agent-remote-use，让多个 Agent 安全共用多台真实设备的薄网关

2026-11-05 起草，经多轮独立评审（见 Reviewer Concerns 与 Review Summary）；Status: APPROVED
本文件是设计的权威版本。

## Problem Statement

主要在 Linux 上开发的软件，需要在 Windows、Mac 上做真实验证，以后还有手机。现有的 computer use 和 browser use 工具出于安全考虑只听 127.0.0.1，只有本机 Agent 能用。用户有多台设备（Windows 虚拟机、多台 Mac），有多个 Agent 分布在 tailnet 内不同机器上，将来还有团队的多个 User。

今天的绕行方式已经暴露了问题：WebBridge 守护进程绑在 tailnet IP 上，无认证，tailnet 内任何设备都能驱动 mac1 上已登录的 Chrome，也没有占用控制。

第一个要跑通的场景（用户原话）：「computer + browser 验证闭环。这两个都是高频场景」。

目标：自用优先，验证好用后开源。初期不做重。

## What Makes This Cool

Agent 写完代码，自己借一台真实的 Windows 或 Mac，装上包，操作桌面应用和浏览器，把截图和操作记录带回来，再把设备还掉。「在 Windows 上验过了」从一句口头话变成一份能核查的证据。

## Constraints

- 规模：约 2 台 Windows、2 台 Mac、4 个 Agent，少量 User。
- 网络：全部在 Tailscale 内。
- 上游工具不改、不替换：同一设备可并存两套桌面工具——agent-desktop 提供 `desktop`，cua-driver（`call` 短进程连预启动的本机守护进程）在节点数据目录有 `cua.json` 时额外提供 `desktop:cua`；二者互斥（同一时刻只有一个持有者能拿到这台设备的桌面），也与浏览器互斥。没有 `cua.json` 时只有 agent-desktop。浏览器仍为 WebBridge（本地 HTTP `/command`）。
- 必须能接不支持 MCP 的 Agent 工具（如 PI），所以 Agent 入口不能只有 MCP。
- 要能开源：不能依赖作者的私有环境，安装要简单。

## Premises

1. **节点住在已登录用户的桌面会话里，不是系统服务。** agent-desktop 文档写明 Windows 不支持 Session 0、锁屏桌面和其他用户会话；macOS 权限归启动它的 App 所有。设备要保持自动登录、不锁屏；节点把「已锁屏」「权限缺失」上报为设备不可用，Agent 立刻收到明确错误，不挂起等待。
2. **只转发不够，要有文件通道。** 上游工具只认本机路径。已踩过的坑：WebBridge `upload` 传开发机路径时返回 `success:true, fileCount:1`，页面实际拿到 0 字节文件。远程执行命令是默认关闭的高风险能力，按设备和令牌开启，否则闭环在装包一步就断。
3. **可插拔做在透传层，不自创统一动作。** 工具调用原样转发，网关只管认证、租约、文件映射和审计，并保存最少的适配器元数据。接入新工具只写一个适配器。
4. **租约规则（用户修订）：** 浏览器 profile 每个一个持有者，不同 profile 可以并行（用户已确认）；桌面租约独占整个会话，且和其他持有者的浏览器租约互斥。同一持有者可以同时拿桌面和浏览器租约。
5. **Tailscale 只解决网络，不解决身份。** 每个 Agent 一个令牌，令牌归属 User；节点主动连网关；上游工具继续只听 127.0.0.1。

## Cross-Model Perspective

Codex（gpt-6-astra，只读沙箱）冷读要点：

- 最酷的版本：验证现场可以交接，另一个 Agent 或人接手时不用重新搭环境、传文件、复现问题。
- 最接近的现成项目是 Simlock，但剩下的一半最难：桌面可用性、适配、字节级文件闭环、租约强制执行。
- 周末原型：Linux Agent 到一台 Mac，一个桌面应用加一个浏览器上传页；WebBridge 移到 Mac 本机；验收含三个反例。
- 最可能错的前提是原前提 4（资源可分别租用）：桌面 Agent 可能抢焦点、动文件框和剪贴板。用户据此修订了前提 4。

采纳：先打通一条链路；上传成功看字节；租约过期后节点拒绝旧持有者；证据记录里含足够字段。暂不采纳：第一版做现场交接；在 Simlock 上直接扩展。

## Approaches Considered

- **B，MCP 原生控制面（OIDC、策略引擎、控制台、录屏）：** 否决。用户初期不想做重，设备不到十台，大部分能力用不上。
- **C，扩展 Simlock：** 否决。需要每台设备装 Node 22，独占是约定式的，手机擦除逻辑要绕开。保留为设计参考和未来手机接入选项。

## Recommended Approach

**路线 A，薄网关：一个中心化网关，加每台设备一个节点，加每台 Agent 机器一个客户端。三者是同一个 Go 程序的三种运行模式，每个平台一个单文件。**

```
 Agent 1    Agent 2    Agent 3    Agent 4     aru 客户端（CLI 或本地 stdio MCP）
    └──────────┴────┬─────┴──────────┘
                    ▼ Tailscale
        ┌───────────────────────┐
        │   aru 网关（1 个）      │  常开机器（推荐 Linux），SQLite
        └───────────────────────┘
          ▲      ▲      ▲      ▲    节点主动建立长连接
       ┌──┴─┐ ┌──┴─┐ ┌──┴─┐ ┌──┴─┐
       │Win1│ │Win2│ │Mac1│ │Mac2│  aru 节点（用户桌面会话）
       └────┘ └────┘ └────┘ └────┘
          节点调用本机 agent-desktop、WebBridge（只听 127.0.0.1）
```

一台电脑不必装 aru。典型路径是 Mac 上的 Agent 去远控 Windows 或另一台 Mac。

`aru` 是暂定名。

### 网关的职责

认证、租约、转发、文件、审计五件事。除此之外，网关只为这五件事保存最少的适配器元数据（动作到能力的映射、哪些参数是文件、哪些参数可入审计），不解释工具语义。

- **认证：** 令牌只存哈希，创建时显示一次，可吊销。分三类：`agent`（归属一个 User，带资源白名单和能力列表）、`node`（绑定一台设备）、`admin`。
- **转发：** 网关和节点之间是 WebSocket 长连接，断线自动重连。WebSocket 只走控制消息和小结果，单条消息上限 16 MiB；文件和超限结果走单独的 HTTP 流式请求，用节点令牌鉴权，不占用心跳和调用的通道。
- **日志：** 网关和节点都写结构化日志，每行带 `call_id`、`lease_id`、`device`，用同一 ID 串起跨机排障。参数不进日志，规则和审计相同。
- **审计：** 记录时间、User、Agent、设备、租约、资源、工具名、结果、耗时。适配器逐工具声明哪些参数可明文记录（如 URL、元素引用）；其余参数只存网关密钥的 HMAC，因为快照和输入文本可能含隐私或密码。`exec` 的 argv 明文记录，调用方用 `--secret-arg` 标记的参数只记 HMAC。

### 信任模型（第一版）

- 边界是「哪个令牌能碰哪台设备」。令牌白名单精确到资源，如 `mac1:desktop`、`mac1:browser:work`。
- **桌面资源等于整台设备。** 节点和所有 profile 跑在同一个系统用户下，持有桌面的令牌能打开终端，读取所有 profile 的登录态和节点令牌。所以桌面白名单只发给可信任接触这台机器全部登录账号的 Agent。`exec` 和 `raw` 开关是接口约束，不是隔离手段。
- 纯浏览器令牌的白名单防误操作，不防恶意 Agent，只发给可信 Agent。不带 `raw` 能力时，它的工具调用只能指向被授权的 profile。WebBridge 适配器的 `navigate` 只放行 `http` 和 `https`，并拒绝回环、链路本地地址（`INVALID_URL`），但页面自身的重定向和脚本请求不经过这道检查，仍可能访问本机服务。浏览器 profile 带着登录态，`close_session` 不会清除登录。
- 设备本机进程直接调 127.0.0.1 能绕过租约和审计，这是已接受风险。网关只保证跨机访问都经过它。

### 租约

**持有者**是一次申请产生的租约，归属发起申请的 Agent 令牌。同一令牌的两次申请算两个持有者，同一 User 的不同 Agent 也算不同持有者。

**一次申请产生一个租约，含一台设备上的一个或多个资源。** 每次调用都带租约 ID 和资源名。支持部分归还。证据按租约导出。

```
aru lease acquire --device mac1 --desktop --browser work --ttl 15m
aru lease acquire --platform windows --tag vm --desktop --wait 10m
```

- 设备选择器：设备名、平台或标签。一次申请只限一台设备，跨设备就申请多个租约。无匹配返回 `NO_MATCH`，全忙返回 `BUSY`。

互斥规则形同读写锁：

| 请求 | 与其他持有者的关系 |
|---|---|
| 桌面 | 会话内只能有这一个持有者，和任何浏览器租约互斥 |
| 浏览器 profile A | 和 profile B 可并行，和桌面租约互斥，同一 profile 只有一个持有者 |

- **全拿或全不拿：** 一次申请的多个资源原子获取。
- **防死锁：** 已持有租约的令牌请求，追加资源（`aru lease extend --add`）只能立即成功或失败，不能排队。同一令牌开新租约申请时也不排队。
- **排队：** 默认不排队，立即返回 `BUSY`。CLI 用 `--wait` 保持长连接排队，上限 30 分钟，连接断开立即出队。一个等待请求只占一个队列条目，带全局到达序号和入队时冻结的候选设备集合（选择器 + 令牌授权 + 节点已上报资源；新设备或标签变化不自动扩大）。候选临时离线保留等待恢复；全部候选被删除或禁用时明确失败。任一候选状态变化都在同一把锁内重试该请求，只授予一次并一次性出队。候选有交集时按到达顺序：较早请求未满足时，后到的冲突请求不插队（桌面等待挡住其候选设备上后到的浏览器申请）；无关设备照常并行。匹配的设备全部 `offline`、`disabled` 或资源全部 `quarantined` 时，不进队列，立即返回 `DEVICE_UNAVAILABLE` 和原因。MCP 的排队等待上限 45 秒（客户端把更长的 `wait` 截到 45 秒），避免超过客户端工具超时，到时返回 `BUSY`。MCP 工具调用统一遵守 45 秒返回预算：`device_call` 以非阻塞方式发起，到预算仍未完成时返回 RUNNING 状态，由 Agent 用 `call result` 续查，调用只发起一次。
- **续期：** TTL 默认 15 分钟。硬上限 4 小时是租约总寿命，含网关停机顺延，到达后走过期回收。不用后台进程：每次工具调用都算续期，长时间等待时 CLI 用 `aru lease renew`（写进 skill 说明）。租约 ID 由 `acquire` 打印，Agent 自己保存，或放进 `ARU_LEASE` 环境变量。`aru mcp` 进程在最近 30 分钟有工具调用时每 60 秒续期自己申请的租约，正常退出时归还，崩溃则等 TTL。租约过期后的续期和调用返回 `LEASE_EXPIRED`。
- **在途调用：** 调用执行期间租约不过期，但不超过硬上限。拉取输入文件算在途调用的一部分。节点启动上游和进入回收用同一把锁互斥：启动上游前在锁内复核租约，回收开始后取消还在拉取的文件，这些调用不再启动上游，返回 `LEASE_EXPIRED`。

**节点怎么校验：** 所有调用都经网关转发，网关先校验一次。网关同时把租约表推给节点（租约 ID、资源、令牌、剩余秒数），节点用自己的单调时钟倒计时，避开时钟偏差，再校验一次。

**回收只由网关下令。** 节点的倒计时只用来拒绝调用，节点绝不自行杀进程或删目录。断连时不会有新调用进来，现场原样保留。在跑的 `exec` 继续运行到自己的超时。

**断连和重启对账：** 以网关记录为准。

- **设备离线时网关拒绝续期**，返回 `DEVICE_UNAVAILABLE`，租约在网关侧继续计时。到期的租约标记为待回收，节点连回后执行回收。离线时主动归还和强制回收同样立即成功并标记待回收，回收方式按发起动作记录。节点连接未断、设备暂不可用（如 `locked`）时归还同样立即成功并标记待回收；设备恢复 `online` 后网关立即推进回收，不需要节点重连（issue [#80](https://github.com/zlxlabs/agent-remote-use/issues/80)）。
- **网关停机不计入 TTL。** 网关运行时每 5 秒向 SQLite 写一次存活时间戳，启动时用「到期时间减最后存活时间」得到原剩余时长，误差不超过 5 秒。把每个未过期租约的到期时间设为「当前时间加原剩余时长」，但不少于 60 秒。这 60 秒是留给持有者和节点重连、续期的窗口。待回收的租约不参与恢复。所以短暂重启且持有者仍在时，租约不会丢失；长时间停机后被放弃的租约按过期回收。
- 节点每次启动生成启动 ID，连接时上报，网关发现与记录不符时，把这台设备上的活跃租约判为丢失，走非正常回收。租约目录在节点数据目录的 `leases/<id>/` 下，进程组信息落盘在同目录的 `lease.json`，含 PID 和进程启动时间。节点重启后两者都匹配才终止；无法确认归属时不杀进程，资源进入 `quarantined`。
- 节点重启等情况造成批量隔离时，用 `aru admin device clear --all` 恢复。

**持有期间设备不可用：** 租约继续计时，不暂停。调用返回 `DEVICE_UNAVAILABLE`，持有者自己决定等待或归还。

**回收顺序：** 拒绝新调用，等在途调用最多 30 秒，超时终止进程树（Windows Job Object，Unix 进程组），跑适配器清理，删除租约目录，健康检查，放回可用。

等待 30 秒后仍有 HTTP 上游调用未结束时，如果这些调用都是适配器声明为可中止的动作（目前只有实测过的 `evaluate`、`wait`），先执行 `close_session`，再等 5 秒；调用全部返回则继续回收，证据记录被中止的调用，已发到外部服务器的请求无法撤回。其他动作，或 5 秒后仍未返回，都无法确认已停止，资源进入 `quarantined`，不放回可用。HTTP 返回不等于后台操作停止，所以可中止列表只收实测过「回收后不再产生副作用」的动作。

**清洁未证明，资源进入 `quarantined`，不放回可用。** 清洁已证明但工具未就绪时进入 `tool_unavailable`，不隔离、不需管理员处理。例外是健康检查因设备级原因失败（如锁屏）：资源停在 `draining`，设备恢复后节点自动重跑健康检查。

**清理的最低保证：** 节点给每个租约建一个目录，最后一个资源回收时删除，这样下一持有者读不到上一持有者留在租约目录内的文件；部分归还不删目录。终止该租约 `exec` 启动的、仍在进程组或 Job 内的进程；WebBridge 执行 `close_session`。脱离进程组的进程、写到租约目录外的文件、安装的软件和打开的应用，节点不回滚。

- 持有者主动归还且回收各步成功：资源恢复可用。
- 租约过期且回收各步成功：桌面和浏览器资源都自动恢复可用，证据标记上一租约非正常结束。
- 节点重启或管理员强制回收时，桌面资源即使各步成功也进入 `quarantined`，不会自愈：管理员确认后恢复，或由原持有者出示租约句柄执行 `clear-quarantine` 解除（`restart` 及历史 `expired` 隔离；管理员强制回收 `revoke` 仍只能由管理员解除）。浏览器资源在各步成功后恢复。桌面资源隔离期间，整台设备不授予新租约（桌面与所有资源互斥）。
- 证据记录上一租约是否正常结束。需要干净环境时，由使用者自己回滚虚拟机快照。
- 健康检查内容：适配器探活、会话未锁屏、权限齐全。

**状态分两层：**

| 层 | 状态 | 影响范围 |
|---|---|---|
| 设备 | `online`、`offline`（15 秒无心跳）、`locked`、`permission_missing`、`disabled`、`version_mismatch` | 整台设备所有资源 |
| 资源 | `available`、`leased`、`draining`、`quarantined`、`tool_unavailable` | 只影响这个资源 |

`disabled` 用于人正在用这台机器。隔离只作用于出问题的资源，不打断同设备其他 profile。互斥关系在清理完成前继续有效：桌面处于 `draining` 或 `quarantined` 时，旧进程可能还在操作整个会话，不授予新的浏览器租约；浏览器处于这两种状态时，不授予桌面租约。其他 profile 的现有租约不受影响，浏览器之间也不互相阻挡。这种情况下申请立即返回 `DEVICE_UNAVAILABLE` 和原因。

资源级 `tool_unavailable`：回收时清洁已证明但适配器 `Health()` 失败、节点周期就绪帧报告未就绪，或适配器 `Start()` 失败时写入；启动失败仅影响该生命周期绑定的资源，节点仍上线，资源调用返回带原因的 `TOOL_UNAVAILABLE`。启动失败原因在本次节点进程中固定，状态帧与回收判定持续报告未就绪；修好依赖后重启节点才重新执行 `Start()`。节点只对回收判定为未就绪的资源做周期探活，恢复后停止；`desktop:agent-desktop` 由设备级探活管辖，永远不以 not ready 进资源级就绪通道，只在设备恢复 online 后为解除回收判定的 `tool_unavailable` 报一次 ready。新的节点启动 ID 连上时，网关先条件删除该设备遗留的 `tool_unavailable` 行（不动 `quarantined` / `draining`），再把本次 hello 携带的初始未就绪资源写入状态，确保设备 online 可见时资源已被阻挡；工具若仍坏，下一次调用返回 `TOOL_UNAVAILABLE`，回收时重新判定。状态查询对 `tool_unavailable` 展示原因。就绪通道只在 `available` 与 `tool_unavailable` 之间切换，绝不覆盖或清除 `quarantined`、`draining`、`leased`。迟到的就绪帧不得覆盖较新的回收结果。`tool_unavailable` 只阻挡该资源本身，不进入互斥延续的隔离集合。

节点每 5 秒检测一次设备状态，并在每次调用前即时检查。各平台的锁屏检测方法列入实测。

### 调用语义

- **至多一次：** 每次调用带唯一 ID，绝不自动重发。网关先把「令牌加调用 ID」写入 SQLite 再下发，同一键重复提交不再执行，只返回已有状态；参数不同时拒绝（`CALL_ID_CONFLICT`）。去重记录和结果保留同样长。网关重启后靠这条记录识别已接收的调用。
- 断线时 Agent 立刻收到 `RESULT_UNKNOWN`，由 Agent 先观察设备状态再决定是否重做。
- `aru call result <id>` 和 `call_result` 返回四种状态：`RUNNING`、`SUCCEEDED`、`FAILED`、`RESULT_UNKNOWN`。`RESULT_UNKNOWN` 不是终态：节点重连并上报后，它会变成真实结果；节点缓存已过期或节点重启时，定为终态 `LOST`。
- 结果到达网关后由网关保存，保留到租约结束后 7 天，和证据导出窗口一致。超过 64 KiB 的结果存进文件存储，SQLite 只存文件 ID，例外：`PARTIAL` 且结果超过 64 KiB 时大结果不落库，行上只留原因（响应中原样带给等待方，`aru call result` 明确告知结果未保留）。引用 `result_file` 只在文件是节点为本次调用上传的结果文件时展开（上传时写入调用绑定）；展开结果超过 WS 单条上限 16 MiB 时不整读，调用响应保持真实终态，顶层另给 `result_file`（文件 ID）与 `result_error: too_large`；文件丢失或读失败时 `status` 同样保持行上终态，顶层给 `result_error`（`NOT_FOUND` / `INTERNAL`）——首次响应、重复提交、`aru call result` 三个入口用同一投影，内容一致。`aru call result` 和 `aru call cancel` 校验 User，也校验令牌对调用所在资源有白名单权限。节点的 5 分钟缓存只用于断连期间。结果为 `LOST` 的调用在证据中单独标注。
- 调用默认超时 60 秒，`exec` 默认 10 分钟、上限 30 分钟，超时终止进程树。文件拉取不计入调用超时，单独限时 10 分钟。
- **长调用：** MCP 的 `device_exec` 立即返回调用 ID，Agent 用 `call_result` 轮询，避免被客户端工具超时切断。CLI 的 `aru exec` 默认阻塞等待。客户端取消不影响远端进程，要终止用 `aru call cancel <id>` 或 MCP 的 `call_cancel`。

### 文件通道

**送文件到设备（输入）：**

1. `aru file put ./app.zip --lease <id>` 上传到网关临时存储，算出 SHA-256，返回随机且不可枚举的文件 ID。需要执行位时加 `--executable`。
2. 调用参数里写占位符 `aru-file:<id>`。**适配器声明的输入字段只接受占位符，字面路径直接拒绝（`INVALID_FILE_REF`）。** 这样错误路径不可能到达上游。
3. 节点把文件拉到 `<租约目录>/files/<id>/<原文件名>`、校验哈希，把占位符换成绝对路径。同一文件在同一租约内路径不变，只拉一次。文件名只取最后一段，网关和节点两侧都校验，含路径分隔符或目标平台非法字符时拒绝（`INVALID_FILE_NAME`），不做净化。

**从设备取回文件（输出）：**

1. 适配器声明的输出路径参数由节点填入租约目录下的路径，Agent 传入时拒绝。
2. 工具执行后，节点把返回值里声明的路径回传网关，换成文件 ID。工具写到租约目录外时，节点同样按返回路径回传。
3. `aru file get <id> --out <path>` 或 MCP 的 `file_get` 读取文件，MCP 对 5 MB 以内的图片内联返回，这样 Agent 能在操作过程中看到截图；其他文件由 `aru mcp` 落盘到本机并返回路径。

**访问控制：** 文件归属上传者的 User，租约产物归属租约所属 User。读取、引用和证据导出既校验 User，也校验令牌对相关资源有白名单权限，管理员除外。

**保留：** 上传的临时文件字节保留 24 小时；名称、大小和哈希保留至租约结束后 7 天，未结束的租约保留记录。租约产物保留至租约结束后 7 天，证据应在此期限内导出。审计记录保留 90 天。

**失败路径：**

- 文件过期、拉取失败、哈希不符、设备磁盘不足：调用不下发到上游，返回明确错误。
- 工具已成功但回传失败：返回 `PARTIAL`，保留工具结果并列出未送达的文件，绝不静默丢失。
- 网关存储超过上限：上传失败。工具已执行但结果存不下时返回 `PARTIAL`，不把调用记成失败。存储上限可配置，默认 20 GiB；网关每小时清理一次过期文件和结果。

### 适配器

每个适配器内置：怎么启动或连接、怎么调用、怎么探活、工具列表和 schema、动作到能力的映射、文件字段、可入审计的参数、属于哪种资源、怎么清理。**未在映射里声明的动作默认拒绝**，上游新增命令要更新适配器才可用。工具调用仍原样转发，这些元数据只决定放不放行、怎么换文件、怎么记录。设备上的 `browser:<profile>` 可以由 WebBridge 或 ego 承载；节点按设备资源上报实际适配器，网关按设备和资源查找对应声明。

| 适配器 | 调用方式 | 资源 | 文件字段 | 清理 |
|---|---|---|---|---|
| agent-desktop | 节点调用本机 CLI，每条命令一个 JSON 结果 | 桌面 | 输出：截图路径 | 无自动清理，靠上面的最低保证 |
| cua-driver | 节点直接 exec `<bin> call <tool> <JSON> [--socket <端点>]`，JSON 参数按白名单校验并重新序列化 | `desktop:cua`（桌面类，与 `desktop` 互斥） | 输出：`get_window_state` 的 `screenshot_file_path` | 归还时 `end_session` 清理会话，失败进隔离 |
| WebBridge | 节点调本机 `POST /command`，`session` 为「租约 ID 加 profile」 | 浏览器 profile | 输入：`upload.files`；输出：`screenshot.path`、`save_as_pdf.path` | `close_session` |
| ego | 每个 profile 启动独立实例；通过 `ego-browser --ego-server-name=aru-<profile> nodejs` 执行 `run_script` | 浏览器 profile | 输入：`files`；输出：`output` | `Browser.close`，并在必要时终止实例进程树 |
| exec | 节点直接启动进程，参数数组不走 shell，工作目录为租约目录 | 桌面（必须持有桌面租约） | argv 中的占位符（见下） | 终止进程树 |

**agent-desktop 适配器规则：**

- 直接启动真实程序，不经过 npm 的 `.cmd` 或 JS 脚本。Windows 是包目录下的 `bin/agent-desktop-win32-x64.exe`，macOS 是 `bin/agent-desktop`。经 `.cmd` 启动时，文本参数里的 `&`、`"` 会被 `cmd.exe` 再解析一遍。
- 参数同样按白名单放行。`--trace`、`--screenshot`、`--debug` 能写任意路径，不开放；`batch` 能包住任意动作，不声明。
- `--session` 由节点填为租约 ID，Agent 传入时拒绝，这样上一持有者的元素引用不会被下一持有者用到。

**WebBridge 适配器规则：** `attach_tab`、`list_browser_tabs` 第一版不声明。接管的标签页 `close_session` 不会关，会留下上一持有者的现场；同一 profile 新开标签页就有同样的登录态，闭环用不到接管。

**适配器的分层：** 声明数据（动作、能力、文件字段、审计规则）是纯数据，网关和节点都用；调用和清理的代码只有节点用，网关不依赖这部分代码。

`exec` 的 argv 规则：占位符换成绝对路径，含 argv[0]；其他参数原样传递，不做字面路径拒绝，因为无法区分路径和普通参数。stdout、stderr 各保留前 1 MB，超出部分存文件回传。

```
aru exec --lease L -- tar -xf aru-file:abc -C .
aru exec --lease L -- ./app/install.sh
```

**选 WebBridge 的理由：** 用户此前迁移过 computer use 工具，browser use 一直在用 WebBridge，所以它是首个浏览器适配器。适配器契约不带 WebBridge 特有语义。

**WebBridge 部署：** 守护进程从开发机移到每台设备本机，Windows 和 Mac 相同（其 skill 文档写有 Windows 用法，实际可用性列入实测），只听 127.0.0.1，文件和浏览器在同一台机器上。节点从 profile 的 `args` 中读取显式 `--addr` 作为可信绑定契约；地址缺失、无法解析或不是回环 IP 时，拒绝启动守护进程并把对应浏览器资源报告为 not ready。该检查不枚举操作系统监听 socket。

**profile 路由：** 节点配置声明 profile 和 WebBridge 地址的对应关系。实测确认一个守护进程只服务一个扩展，所以每个 profile 单开守护进程和端口，由节点负责拉起，并在每 5 秒的检测里确认守护进程和扩展都在：守护进程退出时节点重新拉起，期间资源为 `tool_unavailable`；Chrome 没开时同样报 `tool_unavailable`，节点不替用户启动 Chrome。守护进程退出时这个 profile 有活跃租约的话，旧 session 和标签页的对应关系已经丢失，`close_session` 清理不了：租约判为丢失，走非正常回收，资源进入 `quarantined`，重新探活成功也不算回收完成。

扩展的 `local_url` 由安装者设置。实测时是经 Chrome 调试端口写入的，普通用户能否在扩展界面改，要在第 6 步开工前核实。`aru node doctor` 核对每个端口连上的确实是配置里的 profile。

上游守护进程按 `Origin` 拦截网页发来的调用，外来站点、沙箱 iframe、本机其他端口的页面都开不了标签页（实测），所以网页不能绕过网关驱动浏览器。这是上游行为，升级后由手工清单复查。

### Agent 入口

`aru` 客户端提供命令行和本地 stdio MCP（`aru mcp`）。

MCP 用固定的一组工具，不依赖动态工具列表，能力和命令行对齐：`lease_acquire`、`lease_extend`、`lease_renew`、`lease_release`（可指定资源做部分归还）、`file_put`、`file_get`、`device_status`、`device_tools`（列出某适配器的工具和 schema）、`device_call`（参数含租约、资源、工具名、工具参数）、`device_exec`、`call_result`、`call_cancel`、`evidence_export`。schema 来自适配器内置数据。至少用一个真实 MCP 客户端验证。

命令行让 PI 这类不支持 MCP 的工具也能用，配一份 skill 说明。

### 管理

管理命令一律要 `admin` 令牌，网关本机也不例外。第一个令牌由 `aru gateway init` 生成，写入网关运行账户下权限 0600 的文件。不要让 Agent 和网关共用系统账户。

- `aru admin token create|revoke|list`
- `aru admin device add <name>`：注册设备并生成绑定它的节点令牌
- `aru admin device disable|enable|clear --name <name>|--all`：摘除、恢复、解除隔离。`clear` 重新执行失败的回收步骤和健康检查，全部通过才放回可用，失败时保持隔离并报告原因；离线设备跳过并列出。`clear --name <name>` 作用于这台设备上全部隔离中的资源。`disable` 后新申请和新调用返回 `DEVICE_UNAVAILABLE`，在途调用跑完，现有租约继续计时，和「持有期间设备不可用」的规则相同。
- `aru admin device remove --name <name>`：管理员补偿入口，与节点 `leave` 调用同一移除逻辑。
- `aru admin lease revoke <id>`：强制回收

### 设备退出

目标机执行 `aru leave [--config <node.json>]`，定位顺序为显式配置、已安装服务定义中的 `--config`、默认数据目录。网关可达时，节点令牌身份请求退出；网关在一个事务中拒绝仍有有效或待回收租约的设备（错误包含持有者标签），否则吊销节点令牌、删除所有 Agent 对该设备的资源授权、清除资源状态并删除设备行，提交后断开现有 WebSocket。设备行没有被租约、调用或文件审计表引用的外键，所以删除不破坏历史审计；删除资源状态避免同名重新加入继承旧状态。若网关连接失败，则本地卸载继续并提示管理员执行 `aru admin device remove --name <name>`；网关返回 `UNAUTHORIZED` 表示节点令牌已吊销或不再是当前令牌，视为控制端已移除并继续本地卸载，输出对应提示；其他明确拒绝（如有效租约 `CONFLICT` 或 TLS pin 不匹配）不触碰本地文件。卸载会停止并删除 LaunchAgent、计划任务或 systemd user unit，以及 node.json 和节点令牌文件；保留数据目录中的其他配置。重新配对同名设备会签发新令牌，旧 Agent grant 不恢复。

设备的 profile 和允许的能力写在节点配置文件里，连接时上报。

### 能力分级

| 能力 | 默认 | 例子 |
|---|---|---|
| `ui` | 开 | 快照、点击、填表、截图 |
| `raw` | 关 | WebBridge `evaluate`、`cdp` |
| `exec` | 关 | 在设备上执行命令 |

`raw` 和 `exec` 要求设备配置和令牌都允许。网关校验令牌，节点校验设备配置。

### 节点启动方式

- Windows：任务计划程序，用户登录时启动。
- macOS：LaunchAgent 在用户登录时启动节点，节点运行在已登录用户的桌面会话中。macOS 的 TCC 授权对象是 aru 本体，而不是其子进程 `agent-desktop`；aru 升级或重签名后，系统可能要求重新授权。
- Linux：使用 `exec` 适配器需内核 ≥ 5.3，且运行环境须允许 `pidfd_open`。系统不支持时，在启动子进程之前拒绝执行，不降级到按数字 PID 发送信号。

节点启动时自检，把缺失项报到设备状态。`aru node doctor` 给出修复步骤，并检查系统是否会自动休眠或锁屏。#261 增加了 WebBridge 配置契约检查：节点只接受 profile 参数中明确给出的回环 `--addr`，取不到绑定地址或发现外绑都会让该资源 not ready；它不是进程到 socket 的系统级检查。ego、agent-device、cua-driver 与 agent-desktop 的监听行为没有由此检查覆盖，部署仍需单独确认。macOS 上由节点进程实跑一次窗口列表和截图，失败报 `permission_missing`：这条启动链依赖 macOS 没有写入文档的行为，系统更新后可能失效，不能只看 `agent-desktop permissions` 的输出，也不能在 SSH 下判断。

节点连接时上报协议版本，和网关不一致时被拒绝，设备显示 `version_mismatch` 和双方版本，不带病运行。

节点升级第一版手动替换文件，再跑 `aru node doctor`。若 macOS 权限因替换而失效，文档写明重新授权步骤。

### 网关部署

网关是纯 Go 程序，SQLite 用纯 Go 驱动，不碰桌面，所以不绑定操作系统。推荐和可选方式如下。

| 部署方式 | 定位 | 说明 |
| --- | --- | --- |
| 常开 Linux + 单文件 + systemd | 24 小时常开的推荐方式 | 限制最少 |
| Docker（Linux 宿主） | 可选 | 见下面的 Docker 约束 |
| macOS 单文件 | 允许写用户级常驻或前台短路径手册 | 合盖挂起不会走启动时停机顺延，跨过到期的租约会丢。不提供安装命令。 |
| Windows 单文件 | 能跑，不写部署手册 | 要做成系统服务，自动更新重启较频繁 |

节点不适用上表。节点必须住在已登录用户的桌面会话里，不能进容器，也不能做成系统服务。

macOS 上网关可以前台跑 `gateway run`（短路径），也可以按用户级 LaunchAgent 常驻（模板另卡）；合盖只是冻结进程，不会执行启动时的停机顺延，墙钟跨过到期的租约按过期回收。24 小时常开仍只指向 Linux systemd。

网关和节点可以装在同一台机器上，各跑各的进程。在同一台 Mac 上借本机桌面允许，但不作为推荐默认：那台机器一旦重启、合盖或被 Agent 操作影响，网关和节点一起停，合盖丢租约的代价也落在这台机器上。

网关必须遵守这几条，从第一个增量开始：

- 监听地址和数据目录都由配置显式给出，不设默认值。忘了配置时启动失败，不会默认绑到 `0.0.0.0`。
- SQLite 和文件存储都放在数据目录下。数据目录必须是本地磁盘，不能用 NFS 这类网络盘，因为 SQLite 的 WAL 依赖本地文件锁。
- 路径处理用 `path/filepath`，文件落盘不依赖 Unix 专有行为。Windows 上打开中的文件不能被替换或删除，清理和替换逻辑要考虑到这一点。

Docker 约束：

- 只支持 Linux 宿主。Docker Desktop 在 macOS 和 Windows 上跑在虚拟机里，host 网络和文件挂载都不直接，这两个系统上直接跑单文件。
- 容器仍然只绑 tailnet IP：用 `network_mode: host` 共用宿主的 Tailscale，或用 `network_mode: service:<tailscale sidecar>` 共用 sidecar 的网络命名空间。不把端口映射到宿主的所有网卡。
- 数据目录挂本地卷，容量按文件存储上限（默认 20 GiB）加 SQLite 计算。
- 镜像和 compose 示例等主链路跑通后再加，不阻塞第一版。

### 证据

`aru evidence <lease> --out <dir>` 把记录和仍保留的产物字节一起打包到本地。上传字节到期后，清单保留名称、大小和哈希并标记 `content_missing`，客户端列出缺失的文件编号。升级前已清理且无法恢复记录的引用编号单列为 `file_records_missing`，不伪造哈希或大小。设备移除时冻结原持有令牌的完整资源授权；管理员和快照有权的原令牌可读取保留期内历史，同名新设备不继承旧历史。设备仍在时，单文件下载只校验文件所属资源，证据导出校验租约全部资源。升级前设备与已结束租约同秒创建时无法识别设备代际，该历史仅管理员可读。

- **系统记录：** 租约、设备信息、Agent 和 User、上一租约是否正常结束、操作列表、经 `file put` 上传的文件 SHA-256、哪次 `exec` 用了哪个文件、产物。
- **Agent 自报：** 提交号、构建说明，单独标注。

系统记录只证明文件到过设备并被命令引用，不证明界面上操作的就是这份构建。所以被测构建要带可见的唯一标识（如构建号），验证者比对操作时的截图或快照和上传哈希对应的构建。第一版不对记录签名，信任网关。

### 安装方式

支持安装需要提权的 `.msi` 与 `.pkg`。Windows 节点账户属于管理员组、节点仍以中完整性运行；部署时一次性设置 `ConsentPromptBehaviorAdmin=0`，Agent 通过 `exec` 使用 `Start-Process -Verb RunAs -Wait` 静默启动安装程序。Mac 节点账户属于 `admin` 组并配置 sudoers `NOPASSWD`，Agent 用 `sudo -n installer -pkg <pkg> -target /` 安装，不使用图形安装器。禁用 UAC 管理员同意提示和免密 sudo 都是以便利换安全，只用于自有设备。部署时仍需人工一次性授予辅助功能/屏幕录制权限，并设置 Windows UAC 策略或 Mac sudoers。

## 不在第一版

OIDC、Web 控制台、实时画面与人工接管、手机、网关高可用、虚拟机快照回滚、现场交接、细粒度策略引擎。手机以后用 agent-device 或 Simlock 做适配器接入；真 iPhone 候选为 Pinky（pre-alpha、以人在环审批为前提，暂不接入，触发条件见 issue #218）。网关单点可接受：网关挂时远程操作停止，设备现场保留，恢复后节点自动重连，停机时间不计入租约。

## Open Questions

1. **Mac（已有结论，见 E1，真实 Go 节点待复测）：** LaunchAgent 启动的程序能否稳定持有辅助功能和屏幕录制权限？程序升级后权限是否失效？文档说权限归启动的 App 所有，社区报告更新可能让授权失效。可能需要固定路径的签名包装 App。
2. **Windows：** 任务计划启动的节点能否在断开远程桌面后继续工作？社区报告断开后界面会被拆掉、截图全黑。需要实测虚拟机控制台会话与 RDP 两种情况。
3. **WebBridge 多 profile：** 已实测解决，见下方实测记录。
4. **agent-desktop headless 与 headed（部分有解，见内部 IM 桌面应用实测）：** 读取、导航、截图够用；该应用搜索框的文本输入 headless 和 headed 都失败。Windows 下 `type`、`right-click` 等 headless 被拒。用户决定以该应用验证后收口，文本输入遇到实际场景再处理。
5. **需要提权的安装（已解决）：** 支持 `.msi`、`.pkg`。Windows 节点账户加入管理员组但节点保持中完整性，部署时一次性设 `ConsentPromptBehaviorAdmin=0`，Agent 用 `Start-Process -Verb RunAs -Wait`；Mac 节点用户属于 `admin` 组并设置 sudoers `NOPASSWD`，Agent 用 `sudo -n installer -pkg <pkg> -target /`。系统授权和提权策略仍需部署时人工一次性配置，具体命令见部署文档。
6. **Windows 上的 WebBridge：** skill 文档有 Windows 用法，需实测守护进程和扩展能否在虚拟机上稳定工作。不可用时，Windows 成功标准的浏览器部分降级，并另选适配器。
7. **锁屏检测（已解决）：** 真机验证结论见「锁屏与在途输入（rc.8 / rc.9）」。WebBridge 的 `close_session` 已实测，结论见 E2。
8. **开源时的 TLS（已决策，#238）：** 已内置，不依赖 Tailscale，无需反向代理。网关以 `--tls` 在数据目录 `tls/` 下生成并长期复用自签 ECDSA P-256 身份；pin 为证书公钥的 SHA-256（`aru gateway tls-pin` 查询，重启不变），客户端与节点以 `--gateway-pin` / `ARU_GATEWAY_PIN` 固定指纹，pin 即信任锚，不校验系统 CA 与主机名。默认部署路径（`aru up`）恒为 pinned HTTPS；迁移期可用 `gateway run --listen-tls` 让 HTTP 与 HTTPS 并存。反向代理只在需要域名与统一证书时作为可选项。
9. **macOS 隐私授权弹窗：** 待测系统设置中的隐私开关（如辅助功能）能否由 `desktop:cua` 自动拨动；另待测 macOS 15+ 屏幕录制周期性重新确认弹窗能否用同样方式处置。只处理由当前任务触发的弹窗。
10. **UAC 挂起时的设备状态：** 后续改进应让设备状态给出明确原因，区分 UAC 安全桌面上的挂起与普通锁屏。

### 实测记录（2026-11-05，agent-desktop 1.0.2）

**Windows 10（win1，x64，会话状态 Disconnected）：**

| 启动方式 | 操作 | 结果 |
|---|---|---|
| SSH（Session 0） | `list-windows` | `ok:true`，列表为空，不报错 |
| 任务计划（Interactive，Session 1） | `list-windows`、`list-displays`、`list-apps` | 成功，看到 3 个窗口 |
| 同上 | `snapshot --window-id` | 成功，真实窗口返回约 350 KB |
| 同上 | `screenshot --window-id` | 成功，图片非全黑（采样黑点 49/2499），未核对画面是否最新 |
| 同上 | `screenshot --screen 0` | 失败，`INTERNAL`：`BitBlt failed for display capture` |
| 同上（记事本） | `set-value` | 成功，`get` 读回一致 |
| 同上（记事本） | `press ctrl+a` | 返回成功，未核对效果 |
| 同上（记事本） | `type` | 失败，`POLICY_DENIED` |
| 同上（记事本） | `type --headed` | 失败，`ACTION_FAILED`：窗口无法到前台 |

对设计的影响：

- 开放问题 2 部分有解：断开后节点仍可工作，但只有语义操作和窗口级截图可用，物理输入不可用。
- 节点不能把 Session 0 的空列表当成正常，`aru node doctor` 和启动自检要校验自己所在的会话是交互会话。
- agent-desktop 适配器截图走 `--window-id`，不用整屏。
- 工具结果上限要容纳 350 KB 以上的快照。
- 未测：连接状态下的物理输入、虚拟机控制台会话、Windows 上的 WebBridge。

**macOS 26.7.2（mac1，arm64）：**

| 条件 | `accessibility` | `list-windows` |
|---|---|---|
| 授权前，SSH 或 LaunchAgent | `denied` | `PERM_DENIED`，没有假成功 |
| 授权后，SSH | `denied` | 未测 |
| 授权后，LaunchAgent，1.0.2 | `granted` | 成功，57 个窗口 |
| 换成 1.0.1，LaunchAgent | `denied` | `PERM_DENIED` |
| 换回 1.0.2，LaunchAgent | `granted` | 成功，57 个窗口 |

授权写在实际运行的路径 `bin/agent-desktop` 上后，LaunchAgent 下 `screen_recording` 变为 `granted`，整屏截图成功（3.7 MB），同一目录下的 `agent-desktop-darwin-arm64` 授权不起作用。上游二进制是 ad-hoc 签名，没有开发者身份。

对设计的影响：

- 开放问题 1 部分有解：LaunchAgent 能持有辅助功能权限。升级 agent-desktop 后权限立刻失效，同一二进制换回后恢复。
- `agent-desktop` 升级要算一次人工操作：固定版本，升级后重新授权，`aru node doctor` 报告 `permission_missing`。
- launchd 直接启动编译程序时权限被拒，经 zsh 脚本启动才通过，见 Engineering Review「本轮核对的事实」和 E1。实测用的是 C 启动器，真实 Go 节点要复测。
- `aru node doctor` 要给出 `agent-desktop` 解析后的实际路径，授权指引不能写死文件名。
- 重启：授权记录在磁盘上，FileVault 关闭且已设自动登录，重启不需要人输密码。整条链路的自动恢复等真实节点做出来后验证。

**WebBridge（mac1，守护进程 2.0.32，profile 扩展分别为 2.0.22、2.0.32）：**

| 测试 | 结果 |
|---|---|
| 两个 profile 连同一守护进程 | 第二个被拒绝：`refused extension ... slot held by extension ...`，开发机日志同样如此 |
| 每个 profile 一个守护进程（独立 `HOME`，端口 10086、10087） | 两边同时连接成功 |
| 两边并行 30 次调用 | 0 次路由错误 |
| 10087 的 `list_browser_tabs` | 看得到自己的测试页，看不到另一 profile 的测试页 |
| 正确路径上传 1 MB 文件（2.0.22） | 页面收到的大小和 SHA-256 与原文件一致 |
| 不存在的路径上传（2.0.22） | `success:true, fileCount:1`，页面收到 0 字节文件 |
| 上传（2.0.32，新 profile） | 明确报错：Chrome 的扩展文件访问默认关闭 |
| 在途 `evaluate`、`wait` 期间 `close_session` | 约 30 毫秒内都返回 `Detached while handling command`，后续标记请求没有发出，另一 session 不受影响 |

对设计的影响：

- 开放问题 3 已解决：一个守护进程只有一个扩展名额，只能走「每个 profile 单开守护进程和端口」这一支。
- 节点为每个 profile 用独立 `HOME` 和 `USERPROFILE` 启动守护进程，地址写入扩展的 `local_url`。
- `aru node doctor` 要检查每个 profile 的扩展版本，以及「允许访问文件网址」是否打开。
- 不同 profile 的扩展版本可能不同：2.0.22 没有 `list_browser_tabs`。第一版不声明这个动作（见适配器规则），差异不影响主链路。
- 字面路径拒绝规则确有必要：错误路径在 2.0.22 上会假成功。
- `close_session` 在这一次试验里中止了标签页内的在途操作。工程审查已据此放宽规则：先中止，确认调用返回才放回可用（E2）。`upload`、`navigate` 的中止行为未测，不在可中止列表里，遇到时直接隔离。

**WebBridge（win1，Windows 10，守护进程和扩展 2.0.32，会话 Disconnected）：**

| 测试 | 结果 |
|---|---|
| 从 SSH 调本机 `/command`，扩展已连接 | 成功 |
| `navigate`、`evaluate`、`screenshot` | 成功，截图 62 KB |
| `snapshot` | 返回成功，但只有 178 字节，内容未核对 |
| `upload`，文件访问关闭 | 明确报错：Chrome 的扩展文件访问默认关闭 |
| `upload`，文件访问打开，正确路径 1 MB | 页面收到的大小和 SHA-256 一致 |
| `upload`，文件访问打开，不存在的路径 | `success:true, fileCount:1`，页面没有得到新内容 |
| 在途 `evaluate` 期间 `close_session` | 约 30 毫秒返回 `Detached while handling command`，标记请求未发出，第二次一致 |

**Windows 窗口截图是否实时（win1，记事本，会话 Disconnected）：** 同样文字连截 4 张，互相差异 0；`set-value` 换文字后差 390 个采样像素（每 2 像素取 1 点），所以窗口截图是实时的。之前一轮有 1 次截图失败，没有留下错误码，原因不明。只测了记事本，GPU 渲染的应用未测。

开放问题 6 基本解决：断开会话下 WebBridge 可用，要先打开扩展的文件访问开关。2.0.32 上错误路径同样假成功。`snapshot` 内容仍待核对。

**某内部 IM 桌面应用（mac1，Electron 应用，版本 7.14.0.60，经 zsh 脚本由 LaunchAgent 启动）：**

| 测试 | 结果 |
|---|---|
| `list-windows --app <应用显示名>` | 成功；按品牌英文名查都是 `APP_NOT_FOUND` |
| `snapshot -i`，默认 10 层 | 325 节点、120 引用 |
| `snapshot -i --max-depth 25` 或 50 | 512 节点、189 引用，耗时约 1 秒以内 |
| 10 层被截断时的 `complete` 字段 | 仍是 `true`，不能用来判断完整性 |
| 点隐藏的「日历」 | `ACTION_FAILED`：目标 `offscreen`（窗口太窄，40 个按钮里 18 个不可见） |
| 点可见的「云文档」再切回「消息」 | 成功，前台不变；切换时截图变化，切回后与初始完全一致，对照组差异 0 |
| 点搜索入口 | 成功，应用被切到前台 |
| 搜索框 `type`、`set-value` | `ACTION_FAILED`：`Post-action state does not match the requested change`，文字未进入界面 |
| 搜索框 `type --headed` | `ACTION_FAILED`：`Target window lost main-window status before physical input delivery`，文字未进入 |
| `clear`、`press escape --app <应用显示名>` | 成功，界面没有残留 |
| 第一步快照和截图 | 有 1 轮失败，错误内容没留下，之后多轮未复现 |

未测：聊天输入框（为避免误发消息）、剪贴板粘贴路径（会覆盖用户剪贴板）。搜索框是否属于独立窗口未确认。

对设计的影响：

- agent-desktop 适配器的快照默认带 `--max-depth 25`，Agent 可以调大。不能靠 `complete` 判断完整性。
- 上游的 `offscreen` 拒绝原样返回给 Agent，节点不改成物理点击。
- 「headless 不打扰用户」不是保证：应用自己可能抢前台。这台设备被租用时不要同时给人用，`disabled` 就是干这个的。
- 主链路的「操作桌面应用」目前只有点击类操作在真实 Electron 应用上走通。文本输入等遇到实际被测应用时再处理，不通时再决定是否开放剪贴板路径。
- 上游偶发失败按 `FAILED` 返回，由 Agent 决定是否重做，不自动重试。
- 文档和 skill 说明：`--app` 用系统显示名，先 `list-windows` 确认，不能按品牌名猜。

### 真机验证记录（2026-11-06，主干含 R1 至 R8）

用正式打包物部署：真实网关，mac1 经 LaunchAgent，win1 经任务计划，agent-desktop 1.0.2，WebBridge 守护进程 2.0.32。WebBridge 用独立端口、独立 profile 和 Chrome for Testing，没有碰已有的守护进程和浏览器。

| 场景 | 结果 |
|---|---|
| 桌面主链路（申请、列窗口、快照、截图、下载、归还），macOS、Windows | 通过，截图回传为文件 ID，下载是有效 PNG |
| 持租约时杀节点 | 租约判丢失，桌面停在 `quarantined`，由 `aru admin device clear` 解除，或由原持有者出示租约句柄执行 `clear-quarantine`（restart 或历史 expired 隔离） |
| 持租约时杀网关再启动 | 约 0.5 秒重连，租约和调用保留 |
| 网关重启后的节点 | 自动重连，无残留状态循环 |
| 四个 Agent 抢同一桌面 | 无 `--wait` 时一个成功、其余立即 `BUSY`；带 `--wait` 时按到达顺序轮流，最多一个持有者 |
| 已持有租约的令牌带 `--wait` | 立即 `BUSY`，不排队（防死锁，符合设计） |
| exec，Windows | 普通执行通过；超时和执行中归还都杀掉整棵进程树，含 `start /b` 脱离的子进程 |
| exec 不带桌面资源 | 拒绝，符合设计 |
| 桌面写操作，Windows 断开会话，测试自开记事本 | `set-value`、`get`、`clear` 生效；`--screenshot=x.html` 作为文本按字面写入，不被解析成选项 |
| 同上，`type`、`click`、`press` | 被上游以 `POLICY_DENIED`、`STALE_REF` 拒绝，错误如实返回，与断开会话无物理输入的结论一致 |
| WebBridge 主链路，Windows | `navigate`、`evaluate`、`screenshot`（下载为有效 PNG）通过 |
| WebBridge 上游失败 | `click` 不存在的元素报 `FAILED`，不再假成功 |
| WebBridge 归还、到期 | 本会话标签页被关闭 |
| 持有会话时杀 WebBridge 守护进程 | 3.5 秒内 `quarantined`，守护进程重启后不自动放回 |
| 扩展未连接时启动节点 | 节点上线，桌面可用，浏览器调用报 `TOOL_UNAVAILABLE`；扩展连上后无需重启节点即恢复 |

本轮修复的缺陷：

| 缺陷 | 后果 |
|---|---|
| 节点重启后自动重验把 `quarantined` 清掉 | 未经确认的桌面约 0.5 秒放回可用 |
| 归还和到期时网关先推 `release`，节点随后的回收拿不到资源列表 | 适配器清理被静默跳过，回收仍报成功，下一个 Agent 接到脏环境 |
| 上游 `ok:false` 是 HTTP 200，适配器只看状态码 | 失败报成 `SUCCEEDED` |
| 桌面写操作用 `--ref`、`--text`、`--value`，真实是位置参数 | 全部不可用 |
| WebBridge 请求用平铺字段，真实是 `action`、`args`、`session` | 全部不可用 |
| WebBridge 探测 `/health` 和 `extension`，真实是 `/status` 和 `extension_connected` | 无法上线 |
| 动作名 `type`、`press`，真实是 `fill`、`send_keys`，且缺 `snapshot` | 动作不可用，Agent 读不到页面 |
| 守护进程只隔离 `HOME`，Windows 按 `USERPROFILE` 取家目录 | 与现有实例的 pid 文件冲突，起不来 |
| 扩展未连接让节点启动失败 | 浏览器没开，整台设备离线 |
| 重连后旧 `statusLoop` 不退出 | 持续写已关闭连接并探测设备，每重连一次多一个循环 |
| 周期健康检查每轮截图，超时一律算缺权限 | Windows 断开会话反复掉线，空闲设备持续截屏 |
| `list-windows` 读 `windows` 字段，真实是 `data`；截图路径在 `data.path` | 设备上不了线，截图从未回传 |
| 软链路径和 `--session` 的 macOS 权限问题 | 见下 |
| 令牌在 `node run` 的 argv 里 | 同机进程可读 |

根因是一类：假上游照着错误的形状写，所以 CI 全绿，真实写操作和 WebBridge 却全部不可用。此后假上游都按真实形状改严格，遇到未声明选项或错误形状直接失败。新增上游或升级版本时，先录真实请求和响应，再写假上游。

对设计的影响：

- **macOS 权限（修正 E1）：** 实测授权绑定实际调用路径，软链不算，节点用 `EvalSymlinks` 解析真实路径。第三方进程调用时带 `--session` 确定性返回 `PERM_DENIED`，不带则成功，经 `/bin/zsh -c` 包一层也不解决。所以 macOS 不传 `--session`；桌面资源按设备独占，不依赖 session 隔离。Go 进程直接启动 `agent-desktop` 在 launchd 下可用，「Go 父进程必被拒」的判断不成立，LaunchAgent 启动 zsh 脚本的方案保留。
- **Windows 断开会话：** `Disconnected` 算交互会话。窗口截图每次约 4.9 秒，上游时限 5 秒且不可调，约六分之一返回 `TIMEOUT`。按至多一次语义原样返回，由 Agent 决定是否重做。周期健康检查因此不截图，深度探测只在 `aru node doctor`。
- **doctor：** `list-windows` 和截图通过不代表辅助功能可用，真判据是 `snapshot`。
- **锁屏检测：** Windows 用 `WTSSessionInfoEx` 的 `SessionFlags`。`Disconnected` 时标志恒为锁定，语义调用仍成功，所以只有 `Active` 且锁定才算锁屏。macOS 读 `ioreg -n Root -d1` 的 `IOConsoleLocked`，不用 cgo。真实锁定态的手工验证见 issue [#27](https://github.com/zlxlabs/agent-remote-use/issues/27)。
- **WebBridge profile：** 独立 `HOME` 之外还要独立 `USERPROFILE`。Chrome 156 正式版忽略 `--load-extension`，真机测试要用 Chrome for Testing 加载扩展副本，并把副本里的默认端口改掉，否则会抢占已有守护进程的连接。
- **未开放的上游动作：** `list_browser_tabs`、`attach_tab`、`cdp`、`network`、`close_tab` 能碰到本会话以外的标签页或绕过能力分级，第一版不声明。

未测：桌面写操作在连接状态的 Windows 上的表现、网络长时间中断。macOS 上的 WebBridge 和桌面写操作见「Mac 主链路验证」。

### Mac 主链路验证（2026-11-06，主干 9ddef94）

用系统自带的 TextEdit 和隔离的 Chrome for Testing，跑完成功标准的主链路，14 项全过：申请桌面、`exec`、浏览器资源，上传构建包并在设备上核对 SHA-256，解压，读到构建号，打开应用，快照看到构建号，写入含 `&`、`"`、中文的文本并逐字节读回，窗口截图下载，浏览器上传后页面读到的大小和 SHA-256 与本地一致，浏览器截图下载，导出含构建号和 SHA-256 的证据，归还后设备恢复干净。

同一轮验证的反例：`navigate` 到 `file://` 被拒（反例 13、16 的直接打开部分）；字面路径上传被拒（反例 3）；从 tailnet 另一台机器直连设备上游端口被拒（反例 7）。真实 `aru mcp` 经 stdio 走通申请、调用、归还。替换 aru 程序多次，不需要重新授权（反例 19）。

`admin device disable`、`enable` 已验证：心跳和网关重启后仍是 `disabled`；禁用期间续期被拒，租约保留；禁用期间节点离线再网关重启，启用后显示 `offline`，节点回来才变 `online`。

Mac 上桌面操作的结论（TextEdit，只代表这一个应用）：

| 操作 | 默认无头 | `headed`（会抢前台） |
|---|---|---|
| `set-value`、`get`、`type` | 可用 | `type` 可用 |
| `click` | `POLICY_DENIED`：目标不支持语义点击，且不允许物理回退 | 可用 |
| `press` | 不稳定：`cmd+a` 成功，`delete` 因无法确认窗口焦点报 `STALE_REF` | 可用 |

本轮修复的缺陷：

| 缺陷 | 后果 |
|---|---|
| `upload` 的 `files` 只接受字符串，真实上游要字符串数组 | 浏览器上传完全不可用，假上游接受字符串所以 CI 全绿 |
| doctor 固定探测第一个窗口 | 窗口不支持辅助功能时误报缺权限 |
| macOS 打包脚本不能开启 `exec` | 需要 `exec` 时用 `aru join --allow-exec` 安装托管节点，或用 `aru node run --allow-exec` 独立启动；Agent 令牌仍需声明 `exec` 能力 |
| 回收时一个资源清理失败就整租约隔离 | 违反「隔离只作用于出问题的资源」，协议版本因此升到 2 |

已知情况：

- **浏览器隔离时桌面仍不能申请（反例 26 的规则）：** 持有桌面和浏览器时用户关掉 Chrome，归还后只有浏览器被隔离，但桌面申请仍返回 `DEVICE_UNAVAILABLE`，要 `aru admin device clear`。
- **扩展休眠：** 守护进程重启时，如果扩展的后台进程已休眠且浏览器没有页面，扩展不会自动重连，浏览器调用报 `TOOL_UNAVAILABLE`，直到 Chrome 被唤醒。
- **一次未解释的 `permission_missing`：** 全新部署后节点首次启动报过一次且持续到重启，之后连续 5 次重启未复现，原因未查明。
- 整租约隔离后 `clear` 不删除租约目录，见 issue [#35](https://github.com/zlxlabs/agent-remote-use/issues/35)。

未测：2 台 Windows 加 2 台 Mac 的规模验收、同设备不同 profile 并行、Electron 等复杂应用、真实锁屏（issue [#27](https://github.com/zlxlabs/agent-remote-use/issues/27)）。

### Windows 主链路验证（2026-11-06，主干 593b2d2）

用 win1 的记事本和隔离的 Chrome for Testing，跑完和 Mac 相同的主链路，14 项全过，节点用正式的 `install-node.ps1` 安装，首次启动后明文令牌文件已删除，只留 DPAPI 加密文件。会话状态是 Disconnected，连接状态下的表现仍未覆盖。

- `exec` 启动的后台进程活到回收，回收后进程消失，租约目录删除。连续 8 次回收无隔离。
- `exec` 超时和执行中归还都杀掉整棵进程树，含 `start /b` 脱离的子进程，运行中 2 个进程，结束后 0 个。
- 浏览器上传的页面校验和 Mac 一致，文件字节完全相同，`file://` 导航和字面路径上传都被拒。
- 窗口截图是真实内容：996×497，319 种颜色，不是黑屏。

本轮修复的缺陷（PR [#37](https://github.com/zlxlabs/agent-remote-use/pull/37)）：

| 缺陷 | 后果 |
|---|---|
| 调用结束就关闭 Job 句柄，kill-on-close 杀掉全部后代 | Agent 启动的应用立刻消失，Windows 上走不通「装好后操作应用」 |
| 回收只看 `ActiveProcesses` | 它在进程释放工作目录前就归零，紧接着删除租约目录必失败，设备被隔离。探针实测：只等计数 10/10 失败，等进程句柄 0/10 失败，最长等约 6 毫秒 |

已知情况：

- **Windows 窗口截图贴着上游 5 秒上限：** 每次约 4.98 秒，6 次中 1 次超时，报 `INTERNAL: agent-desktop exit status 1`。这次在 Disconnected 会话测得，连接状态未测。aru 按至多一次语义不重试，由 Agent 决定是否重发，主链路脚本重发过一次。

### 锁屏与在途输入（rc.8 / rc.9）

2026-11-08 真机实测（Mac 经 LaunchAgent，Windows 经交互会话），记录见 issue [#27](https://github.com/zlxlabs/agent-remote-use/issues/27)、[#70](https://github.com/zlxlabs/agent-remote-use/issues/70)、[#80](https://github.com/zlxlabs/agent-remote-use/issues/80)。

**锁屏检测（issue [#27](https://github.com/zlxlabs/agent-remote-use/issues/27)）：** Mac 锁屏后 2 秒内 `locked`，解锁后 5 秒内 `online`；Windows 锁屏后 5 秒内 `locked`，解锁后 2 秒内 `online`。两台设备锁屏时调用立即返回 `DEVICE_UNAVAILABLE: screen locked`，不挂起。

**锁屏中归还（issue [#80](https://github.com/zlxlabs/agent-remote-use/issues/80)，rc.9）：** Mac 持桌面租约后锁屏，锁屏中整租约归还成功；解锁后设备恢复 `online`，第 1 次申请即成功（1 秒内），节点未重连。

**在途逐键输入时归还（issue [#70](https://github.com/zlxlabs/agent-remote-use/issues/70)，`desktop:cua` 前台 `type_text`）：**

| 场景 | 归还后资源 | 新租约授予 |
|---|---|---|
| Mac，81 字符 | `draining` | 在途输入调用返回后才授予 |
| Windows，353 字符 | `draining` | 同上 |

归还后资源保持 `draining`，直到在途调用返回才授给新租约；授予后文本长度稳定（Mac 81、Windows 353），无晚到输入。

**在途调用超过 60 秒的超时路径（issue [#70](https://github.com/zlxlabs/agent-remote-use/issues/70)）：** 资源进入 `quarantined`，调用结果 `RESULT_UNKNOWN`，但 cua 守护进程（cua-driver 预启动的本机守护进程）会继续把字打完。解除隔离前须先在设备上确认输入已结束。

**`delay_ms` 上限：** cua `type_text` 的 `delay_ms` 上限 200，只在逐键兜底路径生效；后台投递模式瞬间完成。

### 提权与系统授权弹窗（2026-11-10）

| 平台与条件 | 实测 | 结论 |
|---|---|---|
| Mac，`UserNotificationCenter` 显示隐私授权弹窗 | `desktop:cua` 通过 `list_windows` 指定进程 PID、`get_window_state` 读取 `elements`，对「允许」按钮执行 AXPress，两次均成功；原先阻塞的 `ls ~/Documents`、`ls ~/Downloads` 均返回 rc=0 | 该类弹窗可用 cua 处置，动作结果仍须回读确认；`agent-desktop` 的 `list-windows` 列不出此类窗口 |
| Mac，sudoers 配置免密 | `sudo -n true` 返回 0（免密已生效）；`sudo -n installer -pkg` 尚未用真实安装包实测 | `.pkg` 预期可无人值守安装，不需要图形安装器的安全密码框；首次真实安装时补测 |
| Windows，默认 UAC | 确认框在安全桌面，cua 窗口列表看不到、屏幕抓取失败；UAC 挂起期间网关把设备报为 `locked` | Agent 无法处置默认 UAC 提示，需设备上的人应答 |
| Windows，设置 `ConsentPromptBehaviorAdmin=0` | `Start-Process cmd -Verb RunAs` 返回 exit 0；`whoami /groups` 含高完整性 SID `S-1-16-12288`，`consent.exe` 计数为 0；ego `run_script` 输出 `ego-ok` | 管理员节点账户下可由 Agent 无人值守启动高完整性进程，同时节点本身保持非提权运行 |

系统设置中的隐私开关和 macOS 15+ 屏幕录制周期性重新确认尚未验证；UAC 挂起时设备状态给出明确原因列为后续改进。

## Success Criteria

主链路：Linux 上的 Agent 不靠人搬文件、切机器，完成一次真实验收：申请 Mac、上传不需提权的构建包、安装或解压、操作桌面应用、在浏览器上传已知文件、带回截图和证据、归还设备。

必须通过的反例：

1. 第二个 Agent 抢同一会话的桌面租约，被拒绝或排队。
2. 旧租约过期后的调用被节点拒绝。
3. 字面路径上传被节点拒绝（`INVALID_FILE_REF`）。正确上传由项目自带的回显上传页显示实际收到的大小和 SHA-256 来证明，不信 `fileCount`。
4. 设备锁屏时，Agent 10 秒内收到明确错误，不挂起。
5. 没有 `exec` 能力的令牌调用执行命令被拒绝（这只证明接口约束，不是隔离）。
6. 节点和网关断连期间续期被拒绝（`DEVICE_UNAVAILABLE`），租约到期：重连后旧持有者的调用被拒绝，设备走回收。网关重启则不产生隔离。
7. 从 tailnet 另一台机器直连设备上的上游工具端口失败。
8. 断线时在途调用返回 `RESULT_UNKNOWN`，不被重发。
9. 持有租约的令牌排队申请新资源被拒绝。
10. 文件名带 `../` 的上传被拒绝，不会写到租约目录外。
11. Agent 进程崩溃后租约过期，桌面回收成功并自动恢复可用，证据标记上一租约非正常结束。
12. 部分归还桌面后，同一租约的浏览器资源仍能读取租约目录里的文件。
13. 纯浏览器令牌 `navigate` 到 `file://` 或回环地址被拒绝。
14. 版本不一致的节点连接被拒绝，设备显示 `version_mismatch`。
15. 设备预装旧版本且新包安装失败时，证据中的构建标识和上传的构建不符，验证者判定不通过。
16. `navigate` 直接打开 `file://` 被拒绝；页面重定向到回环地址写入文档，作为已知边界，不算隔离保证。
17. 同一调用 ID 重复提交不产生第二次副作用，参数不同时返回 `CALL_ID_CONFLICT`。
18. 节点重启后，PID 被无关进程复用时不被误杀，资源进入 `quarantined`。
19. macOS 上真实 Go 节点由 LaunchAgent 启动后，窗口列表和截图都成功；替换 aru 程序后不需要重新授权。
20. 节点跑在 Windows Session 0 时，启动自检报设备不可用，不把空窗口列表当成正常。
21. Windows 上含 `&`、`"`、中文的文本经 `set-value` 到达应用时逐字节一致。
22. 回收时卡住的可中止调用经 `close_session` 返回后资源恢复可用，且回收后不再产生设备侧副作用（标记请求不到达）；不返回或动作不可中止时进入 `quarantined`。
23. 传输大文件期间节点不被判为 `offline`。
24. 有活跃标签页时杀掉 WebBridge 守护进程：租约判为丢失，资源进入 `quarantined`，不因重新探活成功而放回可用。
25. 调用在下载输入文件时开始回收：上游不被启动，调用返回 `LEASE_EXPIRED`。
26. 桌面处于 `quarantined` 时申请浏览器租约，立即返回 `DEVICE_UNAVAILABLE`；浏览器处于 `quarantined` 时申请桌面同样如此。

之后在 Windows 上跑通同一条链路，再用 2 台 Windows、2 台 Mac、4 个 Agent 并行跑一轮：两个 Agent 用同一台设备的不同 profile 能并行，桌面请求会等待。

## ego 真机验证

Mac 与 Windows 各一台，使用真实 `aru` CLI 经网关和节点分别完成 17 项验证，全部通过。验证覆盖：无 `exec` 能力的令牌被拒、`device_tools`、打开页面和快照、截图取回、上传文件、中文脚本、超时、超时只停止自己的心跳、另一 profile 继续运行、归还时回收在途脚本、归还后无实例进程、未被隔离，以及 `Browser.close` 后重启仍保留 Cookie。Windows 上 Job Object 覆盖全部子进程，归还后实例进程数为 0。

4 个简单页面批量处理约 0.8 秒，逐次调用约 1.3 秒；这不是实际任务性能对比，尚未与 WebBridge 比较真实任务速度。

## Distribution Plan

- GitHub Releases 发布 Windows、macOS、Linux 的 x64 与 arm64 单文件，由 GitHub Actions 构建，`CGO_ENABLED=0`，SQLite 用纯 Go 驱动，所以不需要交叉编译工具链。
- Docker 镜像和 compose 示例在主链路跑通后补充，见「网关部署」。
- 上游工具由使用者自行安装，`aru node doctor` 检查。
- Windows 未签名时 SmartScreen 可能拦截，文档说明。
- macOS：aru 不需要系统权限（E1），不需要签名。`agent-desktop` 升级后仍要人工重新授权。

## Next Steps

1. 建 git 仓库，把三份调研移到 `docs/ref/`（已完成）。
2. 实测已完成开放问题 1、2（部分）、3、6。真实应用（内部 IM 桌面应用）验证过，点击、读取、截图走通。用户决定就此收口：目前没有具体的被测应用，文本输入问题遇到实际场景再处理，不阻塞开工。锁屏检测（开放问题 7）在第 5 步前，`local_url` 设置方式在第 6 步前。
3. 网关加节点骨架：`aru gateway init`、令牌和设备管理命令、节点长连接、重连、调用转发、回显测试适配器、`aru status`。
4. 租约：规则、续期、回收、节点强制校验，过反例 1、2、6、8、9。
5. agent-desktop 适配器，加设备状态检测，过反例 4。
6. 文件通道，加 WebBridge 适配器，过反例 3、7、10。
7. `exec` 能力与证据导出，过反例 5，跑通 Mac 主链路。
8. Windows 主链路，然后四 Agent 并行。

## Reviewer Concerns

Disposition: CONCERNS_RECORDED

Stop: MAX_ITERATIONS

### R3-1 — feasibility (blocking)

**Problem**

> 「原剩余时长」在网关崩溃后算不出来。设计只说从 SQLite 恢复租约，没有写网关持久化什么。若 SQLite 里只存到期时间，剩余时长只能用「到期时间减当前时间」计算，这恰好把停机时长算进了 TTL，与「网关停机不计入 TTL」相反；崩溃时也来不及在退出前写入剩余时长。而「网关挂」正是这条规则要覆盖的主要情况（不在第一版一节的网关单点说明）。此外「每个租约」按字面也包括已标记待回收的租约，它们会被复活 60 秒。

**Remedy**

> 写明持久化方式，例如网关每隔几秒向 SQLite 写一次存活时间戳，启动时用「到期时间减最后存活时间」得到剩余时长，并说明这个时间戳的误差如何取舍。明确待回收的租约不参与恢复。

### R3-2 — completeness (blocking)

**Problem**

> 这是回归。这次改动删掉了「节点重连时上报本地租约表」，却保留了「节点进程重启导致本地表丢失：受影响租约判为丢失，走非正常回收」。现在没有任何机制让网关知道节点丢过表。网关对账以自己的记录为准，节点重启重连后网关照常推送租约表，节点就恢复校验，租约继续有效，丢失判定永远不会触发。这时持有者看到的现场可能已经不同（进程已不在），证据里也记成正常结束。同样没写的是：丢表后节点靠什么找到该租约的租约目录和进程组来执行回收。

**Remedy**

> 恢复一个检测信号：节点连接时上报进程启动 ID 或本地租约表，网关发现与记录不符时把受影响租约判为丢失。写明节点如何定位这些租约遗留的目录和进程，例如把目录和进程组信息落盘。

### R3-3 — completeness (blocking)

**Problem**

> `call_result` 从断线补救手段变成了 MCP 下 `device_exec` 的主路径，但它的行为没有定义。第一，没有写运行中返回什么，也没有写终态集合，Agent 无法判断继续轮询还是停止。第二，调用语义节只规定节点保留最近 5 分钟的结果，没有写网关是否保存已上报的结果。`exec` 默认 10 分钟，如果 Agent 在结束后超过 5 分钟才轮询（模型长思考很常见），安装结果可能取不回，而主链路的「安装或解压」正依赖这个结果。第三，异步模式下断线的语义未写：`RESULT_UNKNOWN` 是 `call_result` 的临时状态还是终态，重连上报后能否变成真实结果。

**Remedy**

> 定义 `call_result` 的状态集合（运行中、成功、失败、`RESULT_UNKNOWN`）及状态转换。规定结果到达网关后由网关保存，保留到租约结束后的某个明确期限，节点的 5 分钟缓存只用于断连期间。

### R3-4 — completeness (blocking)

**Problem**

> 原文件名由持令牌的一方提供，而路径模板直接拼接它，设计没有写任何校验。文件名含 `../`，或在 Windows 上含绝对路径和盘符，节点就可能把内容写到租约目录之外，比如用户启动项或 shell 配置。这对纯浏览器令牌是越权：同一轮改动刚声明资源级隔离对它成立，且 `exec` 默认关闭。Linux 上合法的文件名（含 `:` 或保留名 `CON`）在 Windows 上还会写入失败，而失败路径里没有这一项。

**Remedy**

> 规定文件名只取最后一段，在网关和节点两侧校验；含路径分隔符或目标平台非法字符时拒绝或净化，写明是哪一种，并写明返回的错误码。加一条反例：带 `../` 的文件名不能写到租约目录外。

### R3-5 — completeness (blocking)

**Problem**

> 这次改动让回收任一步失败都进入 `quarantined`，同时新增批量解除，但没有写 `clear` 做什么。如果它只改状态，因租约目录删除失败或进程终止失败而隔离的资源会被放回可用，上一持有者的文件和进程都还在，直接违反「下一持有者读不到上一持有者的文件」。`--all` 是批量操作，管理员不会逐台查看，这种情况正好会发生。设备离线时 `clear --all` 怎么处理也没写。

**Remedy**

> 写明 `clear` 重新执行失败的回收步骤和健康检查，全部通过才放回可用，失败时保持隔离并报告原因；离线设备跳过并列出。

### R3-6 — consistency (minor)

**Problem**

> 这句和反例 6 的「网关重启则不产生隔离」写得比实际强。CLI 持有者没有后台续期，网关停机期间 `aru lease renew` 和 `aru lease release` 都失败，Agent 放弃后不会回来。网关恢复后这些租约走完剩余时长，按过期处理，桌面资源全部进入 `quarantined`。短暂重启时这句成立，长时间停机时不成立；同一节下一条的 `clear --all` 其实也承认了这种情况。

**Remedy**

> 把说法收窄为「短暂重启且持有者仍在时不产生隔离」，写明长时间停机后放弃的租约仍会过期并隔离，靠 `clear --all` 恢复。

### R3-7 — consistency (minor)

**Problem**

> 这句只在没有 `raw` 能力时成立。`raw` 包含 WebBridge `evaluate` 和 `cdp`，CDP 可能修改下载路径、访问本地文件，影响范围超出单个 profile。这里没有区分，而信任模型正是读者据以分配令牌的依据。

**Remedy**

> 限定为「不带 `raw` 的纯浏览器令牌」，或写明 `raw` 的影响范围需实测。

### R3-8 — completeness (minor)

**Problem**

> 只写了到期这一种情况。设备离线时持有者调用 `aru lease release` 或管理员 `aru admin lease revoke` 时如何处理没有写：是立即成功并标记待回收，还是返回 `DEVICE_UNAVAILABLE`。这会决定该次回收算主动归还还是非正常回收，桌面是否进入隔离。设备永久下线时待回收租约怎么结束也没有写。

**Remedy**

> 写明离线时归还和强制回收都标记待回收，并规定回收方式归类；说明设备被移除时的处理。

### R3-9 — clarity (minor)

**Problem**

> 只写了图片。MCP 的 `file_get` 遇到 PDF、`exec` 的溢出输出等非图片时返回什么没有写，内联图片的大小上限也没有写；大尺寸截图可能超过客户端的消息限制。

**Remedy**

> 写明非图片由 `aru mcp` 落盘到本机路径并返回路径，图片超过上限时同样处理。

### R3-10 — consistency (minor)

**Problem**

> R1-21 未处理：Recommended Approach 仍写「一个安装文件覆盖所有平台」，而分发计划是 3 个系统乘 2 个架构，共 6 个文件。

**Remedy**

> 改为「同一个 Go 程序，每个平台一个单文件」。

### R3-11 — consistency (minor)

**Problem**

> Next Steps 要实测开放问题 1-7，但 The Assignment 仍没有覆盖开放问题 5（节点账户预配置免提权），各实验也没写判据和结果对设计的影响。「一个晚上」是否够用同样没有依据。

**Remedy**

> 让 The Assignment 与开放问题一一对应，每项写判据和影响；或把问题 5 明确排除在实测之外。

### R3-12 — feasibility (minor)

**Problem**

> 第 3 步骨架仍不含工具调用转发，第 4 步要过反例 2（节点拒绝过期调用），而首个适配器到第 5 步才出现，第 4 步没有可被拒绝的调用。

**Remedy**

> 把调用转发加入第 3 步，并用回显测试适配器支撑第 4 步。

### R3-13 — feasibility (minor)

**Problem**

> 上游事实仍未核实：本轮 `agent-desktop` 探测再次被白名单拒绝（未判定为错）。`POST /command`、`upload.files`、`close_session`、Windows 的 Session 0 限制、Simlock 需要 Node 22、UAC 安全桌面不受支持，以及本轮新依赖的「输出路径参数可由调用方指定」（`screenshot.path`、`save_as_pdf.path`、agent-desktop 截图路径），设计都没有引用具体来源，「三份调研」也没写路径。这里只记录未核实，不代表说法有误。

**Remedy**

> 为这些上游事实写明来源路径或文档链接及版本，便于工程评审核对。

### R3-14 — completeness (minor)

**Problem**

> Next Steps 只安排了反例 1 到 5，反例 6 到 9 没有落到任何步骤；第 4 步仍写「心跳」，而续期是无后台进程的方案；分期里没有管理命令和 `aru gateway init` 的落点。

**Remedy**

> 把反例 6 到 9、管理命令和 `aru gateway init` 分配到具体步骤，把「心跳」改为「续期」。

### R3-15 — consistency (minor)

**Problem**

> 前提 3 仍写「网关只管选设备、租约、文件映射」，而网关职责一节已加入能力校验和适配器元数据。适配器一节已说明调用仍原样转发，所以行为上没有矛盾，但前提的表述过时了。

**Remedy**

> 让前提 3 与网关职责一节的说法一致。

### R3-16 — clarity (minor)

**Problem**

> 硬上限是单次 TTL 的上限还是租约总寿命，文字仍没有说清；到达上限后的行为、验证超过 4 小时怎么办也没写。网关停机顺延到期时间后是否受硬上限约束同样没写。`aru mcp` 每 60 秒续期与 Agent 是否活跃无关：Agent 挂住而 MCP 进程还在时，设备会被占到上限。

**Remedy**

> 写明上限是总寿命及到期处理，并让 MCP 续期以近期有工具调用为条件，或设空闲超时。

### R3-17 — feasibility (minor)

**Problem**

> CLI 模式没有后台续期，Agent 超过 15 分钟未调用（长编译、模型长思考）就会过期，桌面随即等人解除；节点重启和系统更新同理。这在四 Agent 并行时可能很常见，与「不靠人」的目标相悖，而设计没有任何通知，管理员只有查 `aru status` 才知道。本轮新增的 `clear --all` 降低了恢复成本，但没有解决发现问题和代价说明。

**Remedy**

> 写明接受这个代价并增加隔离提醒，或区分「过期但无在途活动且健康检查通过」的情况，允许其自动恢复并在证据中标记。

### R3-18 — feasibility (minor)

**Problem**

> 进程组和 Job Object 不能覆盖全部子孙进程：macOS 上 `open` 启动的 App 由 launchd 托管，Unix 上 `setsid` 会脱离进程组，Windows 上进程也可能脱离 Job。「下一持有者读不到上一持有者的文件」同样只对租约目录成立，工具写到其他位置的文件不在此列；本轮新增的「工具写到租约目录外时」说明这种情况是预期内的。

**Remedy**

> 把保证收窄为「进程组或 Job 内的进程」和「租约目录内的文件」，其余归入「节点不回滚」。

### R3-19 — feasibility (minor)

**Problem**

> profile 路由有两个分支，但没有覆盖两支都失败的情况（比如扩展写死端口，多守护进程配对不上），此时用户确认的 profile 并行会落空。单守护进程分支也没写调用里靠什么字段选中 profile。The Assignment 只测两个 profile 连同一守护进程，没测多守护进程那一支。

**Remedy**

> 把多守护进程可行性加入实测，写明两支都失败时的退路（如每设备只开放一个 profile），并在单守护进程分支指明路由字段。

### R3-20 — completeness (minor)

**Problem**

> 断连超过 5 分钟或节点重启时调用结果永久丢失，证据里如何标注这类调用没有规定。`aru call result` 和本轮新增的 `aru call cancel` 都没写归属校验：结果可能含隐私，取消别人的调用属于越权，而文件通道的访问控制不覆盖它们。

**Remedy**

> 写明证据中如何标注结果缺失的调用，并让 `aru call result` 和 `aru call cancel` 按 User 校验归属。

### R3-21 — completeness (minor)

**Problem**

> 「所以证据不受文件 TTL 影响」只在 7 天保留期内导出才成立；临时文件只留 24 小时，而租约结束后是否还能重新导出、审计记录保留多久都没写。租约产物由节点上传，「文件归属上传者的 User」按字面套不上，本轮新增的 `file_get` 是主链路，这条规则需要明确。`aru admin device disable` 遇到在途调用时怎么处理、`clear` 作用于整机还是单个资源，同样未写。

**Remedy**

> 写明证据可导出的期限和审计保留期，规定产物归属租约所属 User，并说明 `disable` 对在途调用的处理和 `clear` 的作用范围。

### Prior finding evidence

**R2-11 → R3-10 (persisting)**

> Recommended Approach 仍写「一个安装文件覆盖所有平台」。

**R2-12 → R3-11 (persisting)**

> The Assignment 未改动，仍不含开放问题 5，也没有逐项判据。

**R2-13 → R3-12 (persisting)**

> Next Steps 第 3、4 步未改动。

**R2-14 → R3-13 (unverified)**

> 设计仍未引用来源路径或文档版本，`agent-desktop` 探测被白名单拒绝，无法核实。

**R2-15 → R3-14 (persisting)**

> Next Steps 未改动，反例 6 到 9 没有落点，第 4 步仍写「心跳」。

**R2-16 → R3-15 (persisting)**

> 前提 3 未改动。

**R2-17 → R3-16 (persisting)**

> 续期条未改动，硬上限含义和 MCP 空闲续期都没有写明。

**R2-18 → R3-17 (persisting)**

> 非正常回收的桌面仍进隔离，没有通知，也没有写明接受这一代价；`clear --all` 只解决恢复。

**R2-19 → R3-18 (persisting)**

> 清理的最低保证中这两句的范围未收窄。

**R2-20 → R3-19 (persisting)**

> 「profile 路由」和 The Assignment 未改动。

**R2-21 → R3-20 (persisting)**

> 调用语义节未写结果缺失的标注规则，也未写 `aru call result` 的归属校验。

**R2-22 → R3-21 (persisting)**

> 证据节和保留节未补导出期限，访问控制节未规定产物归属，`disable` 和 `clear` 的范围未写。

### Unresolved at the cap

1. R3-1 — feasibility (blocking): 「原剩余时长」在网关崩溃后算不出来。设计只说从 SQLite 恢复租约，没有写网关持久化什么。若 SQLite 里只存到期时间，剩余时长只能用「到期时间减当前时间」计算，这恰好把停机时长算进了 TTL，与「网关停机不计入 TTL」相反；崩溃时也来不及在退出前写入剩余时长。而「网关挂」正是这条规则要覆盖的主要情况（不在第一版一节的网关单点说明）。此外「每个租约」按字面也包括已标记待回收的租约，它们会被复活 60 秒。
2. R3-2 — completeness (blocking): 这是回归。这次改动删掉了「节点重连时上报本地租约表」，却保留了「节点进程重启导致本地表丢失：受影响租约判为丢失，走非正常回收」。现在没有任何机制让网关知道节点丢过表。网关对账以自己的记录为准，节点重启重连后网关照常推送租约表，节点就恢复校验，租约继续有效，丢失判定永远不会触发。这时持有者看到的现场可能已经不同（进程已不在），证据里也记成正常结束。同样没写的是：丢表后节点靠什么找到该租约的租约目录和进程组来执行回收。
3. R3-3 — completeness (blocking): `call_result` 从断线补救手段变成了 MCP 下 `device_exec` 的主路径，但它的行为没有定义。第一，没有写运行中返回什么，也没有写终态集合，Agent 无法判断继续轮询还是停止。第二，调用语义节只规定节点保留最近 5 分钟的结果，没有写网关是否保存已上报的结果。`exec` 默认 10 分钟，如果 Agent 在结束后超过 5 分钟才轮询（模型长思考很常见），安装结果可能取不回，而主链路的「安装或解压」正依赖这个结果。第三，异步模式下断线的语义未写：`RESULT_UNKNOWN` 是 `call_result` 的临时状态还是终态，重连上报后能否变成真实结果。
4. R3-4 — completeness (blocking): 原文件名由持令牌的一方提供，而路径模板直接拼接它，设计没有写任何校验。文件名含 `../`，或在 Windows 上含绝对路径和盘符，节点就可能把内容写到租约目录之外，比如用户启动项或 shell 配置。这对纯浏览器令牌是越权：同一轮改动刚声明资源级隔离对它成立，且 `exec` 默认关闭。Linux 上合法的文件名（含 `:` 或保留名 `CON`）在 Windows 上还会写入失败，而失败路径里没有这一项。
5. R3-5 — completeness (blocking): 这次改动让回收任一步失败都进入 `quarantined`，同时新增批量解除，但没有写 `clear` 做什么。如果它只改状态，因租约目录删除失败或进程终止失败而隔离的资源会被放回可用，上一持有者的文件和进程都还在，直接违反「下一持有者读不到上一持有者的文件」。`--all` 是批量操作，管理员不会逐台查看，这种情况正好会发生。设备离线时 `clear --all` 怎么处理也没写。

issues verified: 5 of 5

Verification is deterministic: a fix counts when its `applied_text` is in the current design and absent from the round-3 snapshot. It confirms applied edits, never a review verdict; no reviewer was launched past the cap.

## CEO Review（HOLD SCOPE）

审查深度：实现就绪，但项目还没有代码，所以行项目落到组件和代码路径一层，不到方法名。项目不是 git 仓库，基线分支和提交号相关检查记为不可用。

### 决策台账

| ID 和归属 | 契约和证据 | 当前 | 拟议 | 状态 | 确切批准和范围 |
|---|---|---|---|---|---|
| L1 架构 | 「Recommended Approach」 | 路线 A 薄网关 | 无 | approved | D3「路线 A：薄网关」，第一版架构 |
| L2 租约 | 前提 4、「租约」 | 桌面独占，profile 并行 | 无 | approved | D2 答复，互斥规则 |
| M1 模式 | 0E | 保持范围 | 无 | approved | 模式问题答复「保持范围」 |
| R1 租约 | 「清理的最低保证」 | 过期且各步成功时自动恢复，节点重启和强制回收仍隔离 | 无 | approved | D4「过期自动恢复」，只改过期这一种回收方式 |
| R3 隔离 | 信任模型、O1 | 防误操作，不防恶意 Agent | 无 | approved | D5「收窄保证」，只改纯浏览器令牌的保证说法 |
| R2 修复 | S1-1、S2-2、S2-3、S3-1、S4-1、S7-1、S8-1、S9-1、O2-O6、Section 5 的文档修复 | 已写入正文 | 无 | approved | 用户全局规则：小决策自己拍板；均只收紧或补全，不放宽已批准的保证 |

### Step 0 补充

- **复杂度检查：** 约 30 个以上文件（估算）、三种运行模式，超过 8 文件阈值。用户在看过缩减建议后选了保持范围，本轮不提删减，只保证构建顺序能先跑通主链路。
- **时间线（0I）：** 第 1 小时要先理解节点住在桌面会话、调用至多一次、回收只由网关下令。第 2-3 小时会卡在租约状态机和回收事务边界。第 4-5 小时会被上游输出格式、macOS 权限和 Windows 断开 RDP 的行为影响。第 6 小时以后会希望一开始就有假适配器、可注入时钟和跨网关节点的关联 ID。
- **工作量（估算，未含实测阻塞）：** 人工团队约 6-8 周，AI 编码工具链约 1-2 周。

### Section 1: Architecture Review

```
Agent ──> aru client(CLI/MCP) ──HTTP/WS──> gateway ──> SQLite、文件存储
                                             │ WS（节点主动连）
                                             ▼
                                           node ──> agent-desktop CLI
                                             ├────> WebBridge 127.0.0.1
                                             └────> exec 子进程
```

调用的四条路径：

```
正常：call -> 网关校验 -> 节点复核 -> 换占位符 -> 上游 -> 回传文件 -> 结果入库 -> 返回
空值：缺租约或资源 -> 网关拒绝，不下发
空内容：空参数 -> 按适配器 schema 校验；0 字节文件 -> 允许上传，哈希照常校验
错误：上游失败 -> FAILED；断线 -> RESULT_UNKNOWN -> 真实结果或 LOST；回传失败 -> PARTIAL
```

资源状态机：

```
available -> leased -> draining -> available
                         |  ^
                         |  └── 设备级健康检查失败：停留 draining，恢复后重跑
                         ├── 清洁未证明 → quarantined
                         └── 清洁已证明但工具未就绪 → tool_unavailable
                     quarantined -> draining（admin clear）
available <-> tool_unavailable（就绪帧；不经过 quarantined）
禁止：leased -> available（必须经回收）；quarantined -> leased（必须经 clear）
禁止：就绪帧清除 quarantined / draining / leased
```

| 检查项 | 结论 |
|---|---|
| 耦合 | 网关依赖适配器元数据，都编进同一程序，代价是网关和节点要版本一致（见 Section 9） |
| 10 倍规模 | 40 Agent、20 设备无压力，先撑不住的是网关磁盘 |
| 100 倍规模 | SQLite 单写和单点网关成为瓶颈，超出第一版目标 |
| 单点 | 网关；Tailscale 控制面故障时已建连接不受影响 |
| 回滚 | 换回上一版程序，迁移前备份 SQLite，约 5 分钟 |
| 证据的消费者 | 验证者靠它判断被测构建，有真实消费者，保留 |

**发现 S1-1（WARNING，已自决）：** 部分归还时，回收流程写的是「删除租约目录」，但同一租约未归还的资源还在用这个目录。修复：部分归还不删目录，最后一个资源回收时才删。下一个桌面持有者和这个租约里的浏览器资源互斥，所以保留目录不违反隔离。

### Section 2: Error & Rescue Map

**D4 答复（R1）：** 用户选「过期自动恢复」。已写入「清理的最低保证」和反例 11。

```
代码路径             | 出错情况                 | 错误
---------------------|--------------------------|------------------------
acquire              | 无匹配设备               | NO_MATCH
                     | 暂时被占                 | BUSY
                     | 设备全不可用或隔离        | DEVICE_UNAVAILABLE
device_call          | 令牌无权或动作未声明      | 拒绝，不下发
                     | 租约过期                 | LEASE_EXPIRED
                     | 字面路径                 | INVALID_FILE_REF
                     | 非法文件名               | INVALID_FILE_NAME
                     | 非法 URL                 | INVALID_URL
                     | 设备锁屏或离线            | DEVICE_UNAVAILABLE
                     | 上游返回错误或格式未知     | FAILED，保留原始输出
                     | 执行中断线                | RESULT_UNKNOWN -> 真实结果或 LOST
文件拉取             | 过期、哈希不符、磁盘不足   | 明确错误，不下发上游
产物回传             | 工具成功但回传失败        | PARTIAL
回收                 | 清洁未证明               | quarantined
                     | 清洁已证明但工具未就绪    | tool_unavailable
                     | 设备级健康检查失败        | 停在 draining，恢复后重跑
节点连接             | 协议版本不符              | version_mismatch
```

| 错误 | 已处理 | 处理动作 | 用户看到 |
|---|---|---|---|
| 全部上表错误 | 是 | 不重试，返回错误码和原因 | 明确错误码 |
| 上游输出格式变化 | 是 | `FAILED`，保留原始输出，契约测试提前暴露 | 明确错误 |
| SQLite 写失败 | 是 | 请求失败并记日志，网关不带着未落盘的状态继续 | 明确错误 |

**发现 S2-2（已自决）：** 匹配设备都已隔离时，`--wait` 会空等 30 分钟。已改为立即返回 `DEVICE_UNAVAILABLE` 和原因。

**发现 S2-3（已自决）：** 过期后的调用原本没有错误码，已加 `LEASE_EXPIRED`。

遵守用户红线：全部错误 fail fast，不做自动重试。上表 0 个未处理缺口。

### Section 3: Security & Threat Model

| 威胁 | 可能性 | 影响 | 处理 |
|---|---|---|---|
| 纯浏览器令牌用 `file://` 或本机服务读设备内容 | 中 | 高 | **部分缓解**：`navigate` 校验挡直接打开（反例 13），重定向和页面请求挡不住，D5 决定收窄保证 |
| 持桌面令牌读节点令牌，冒充节点 | 中 | 中 | 已接受：桌面等于整台设备；节点令牌只绑定这台设备 |
| 同 User 的低权限令牌读高权限租约的产物 | 中 | 中 | **O2 已修**：再校验资源白名单 |
| 令牌 A 用令牌 B 的租约 ID | 低 | 高 | 已缓解：网关校验租约归属，单元测试覆盖 |
| 文件名路径穿越 | 中 | 高 | 已缓解：两侧校验，反例 10 |
| 网页内容对 Agent 做提示词注入，再驱动桌面或 exec | 中 | 高 | **部分缓解**：exec 默认关闭，审计可追；根本防护在 Agent 侧，文档写明风险 |
| 网关文件存储被写满 | 低 | 中 | 已缓解：存储上限，超限上传失败 |
| 审计或日志泄露密码、隐私 | 中 | 高 | 已缓解：默认 HMAC，日志不记参数 |
| Go 依赖和上游工具供应链 | 低 | 高 | 依赖数量控制在最少，发布产物附 SHA-256；上游由使用者安装 |

SQL 注入：只用参数化查询。命令注入：`exec` 用参数数组，不走 shell。网关只绑 tailnet IP，靠 WireGuard 加密。

风险等级建议声明 `risk-tier: internal`，开源后如对外提供服务再升级。

### Section 4: Data Flow & Interaction Edge Cases

```
INPUT            VALIDATION          TRANSFORM          PERSIST          OUTPUT
令牌+租约+参数 -> 权限、schema、URL -> 换占位符      -> 审计（HMAC）  -> 结果或文件 ID
   空/类型错 -> 拒绝    过长 -> 拒绝    文件缺失 -> 拒绝   写失败 -> 请求失败   回传失败 -> PARTIAL
   重复调用 ID -> 拒绝                  超时 -> 终止进程树              断线 -> RESULT_UNKNOWN
```

**异步顺序：调用和回收的竞争。** 不变式：回收开始后，不再有新调用到达上游。

```
顺序 1：网关发 call -> 网关发 reclaim -> 节点先收 call
        节点启动调用 -> reclaim 看到在途调用，最多等 30 秒 -> 终止
顺序 2：网关发 reclaim -> 网关发 call -> 节点先收 reclaim
        节点删除租约 -> call 复核失败 -> LEASE_EXPIRED，不到上游
```

单条有序 WebSocket 加节点复核防止第三种顺序。这也是节点复核存在的真实理由，保留。回归测试：用可控暂停点分别跑两种顺序。

工程审查补充第三种：调用通过复核后在下载文件，回收在此期间开始。文件走独立 HTTP 后这个窗口更明确，处理见「在途调用」，回归测试用反例 25。

**授予和断线的竞争。** 网关授予后 `--wait` 连接断开：Agent 没拿到租约 ID，租约等 TTL 后回收，R1 后设备自动恢复，代价是最多空置 15 分钟。已接受。

| 交互 | 边界情况 | 已处理 | 方式 |
|---|---|---|---|
| 重复提交 call | 同一调用 ID | 是 | 拒绝重复 |
| 归还 | 重复归还 | 是 | 幂等，第二次返回已结束 |
| 排队 | 桌面等待时浏览器持续到来 | 是（S4-1） | 不插队 |
| 排队 | 等待中设备被隔离 | 是（S2-2） | 立即出队并返回原因 |
| 排队 | 网关重启 | 是 | 连接断开，Agent 重新申请 |
| 文件 | 同一文件同时被两次调用引用 | 是 | 同租约只拉一次 |
| 文件 | 大文件超过调用超时 | 是（S7-1） | 拉取单独限时 |

### Section 5: Code Quality Review

- 建议按职责分包：`gateway`、`node`、`client`、`lease`、`adapter/*`、`proto`。租约状态机放纯逻辑包，不依赖网络，便于穷举测试。
- 适配器用一个小接口加声明数据。已有 3 个实现，抽象成立。
- 防过度设计：不做插件加载，适配器编译进程序；不做配置化策略引擎。
- 已自决修复的文档不一致：R3-6、R3-7、R3-8、R3-9、R3-10、R3-11、R3-12、R3-14、R3-15、R3-16、R3-18、R3-19、R3-20、R3-21，以及 Next Steps 的反例落点。
- R3-13 未处理：上游事实的来源链接留给工程审查核对。
- R3-21 的另一半未处理：`disable` 对在途调用的影响和 `clear` 作用于整机还是单个资源，留给工程审查定。

### Section 6: Test Review

```
新增事项              | 类型        | 正常              | 失败                  | 边界
----------------------|-------------|-------------------|----------------------|------------------
租约状态机            | 单元        | 申请、续期、归还   | 过期、重启            | 并发申请、4 小时上限
权限和能力            | 单元        | 允许动作           | 未声明动作、越权租约   | 空白名单
文件通道              | 集成        | 上传、替换、回传   | 哈希不符、回传失败     | 0 字节、非法文件名
调用转发              | 集成        | 回显适配器         | 断线、节点重启         | 调用与回收两种顺序
回收                  | 集成        | 主动归还           | 各步失败              | 部分归还
适配器                | 契约        | 真实上游输出样本   | 上游错误样本           | 未知字段
主链路和反例 4、7      | 端到端手工   | 真机               | 锁屏、直连端口         | Windows 断开 RDP
```

| 行为 | 断言 | 拒绝的错误结果 | no_claim |
|---|---|---|---|
| 反例 1、2、6、8、9、11、12、14 | 集成测试断言错误码和最终状态 | 过期调用到达上游 | 真实上游行为（回显适配器代替） |
| 反例 3、10、13 | 集成测试断言拒绝且未写入 | 字面路径到达上游 | WebBridge 真实上传（回显页真机验证） |
| 反例 4、7 | 真机验证 | 挂起或端口可达 | none beyond protects |
| 适配器 | 用真实采集的输出和请求样本 | 解析静默漏字段 | 上游未来版本 |
| 跨边界 | 断言节点实际发给上游的 argv、HTTP 请求体 | 只测内部结构体 | 上游是否接受（真机验证） |

测试基础设施：可注入时钟、可控暂停点、回显适配器。CI 跑单元、集成、契约，覆盖 Linux、macOS、Windows；需要真实桌面的部分走手工清单，发布前执行。

- 周五凌晨敢发布的测试：真机跑完主链路，再杀节点、杀网关各一次。
- 敌对测试：两个令牌并发抢同一设备，同时让租约到期。
- 混沌测试：调用途中随机断开节点连接，检查没有重发。
- 不靠 sleep 判时序，避免不稳定。上游真机测试不进 CI。

### Section 7: Performance Review

**发现 S7-1（WARNING，已自决）：** 1 GB 安装包走 DERP 中继时，拉取可能超过 60 秒的调用超时。已改为拉取单独限时。

| 检查项 | 结论 |
|---|---|
| 内存 | 文件流式传输，不整读进内存；节点缓存限 5 分钟 |
| 索引 | 租约按设备和状态、审计按租约和时间、调用按 ID 建索引 |
| SQLite | 开 WAL，单写者足够；每 5 秒一次存活写入可忽略 |
| 消息 | 工具结果可能很大，WebSocket 消息上限显式设置，超限存文件 |
| 最慢路径 | 文件拉取、`exec`、大快照 |

N+1 不适用：不用 ORM。

### Section 8: Observability & Debuggability Review

**发现 S8-1（WARNING，已自决）：** 设计只有审计，没有运维日志。已加结构化日志和 `call_id`、`lease_id`、`device` 关联。

**发现 S8-2（WARNING，未处理）：** 设备被隔离时没有主动通知，要靠 `aru status` 发现。R1 后隔离只发生在真正异常时，频率下降。通知属于范围扩展，保持范围模式下不加。Agent 收到的 `DEVICE_UNAVAILABLE` 带原因，可以作为发现途径。

- 日常入口：`aru status` 显示设备状态、持有者、隔离原因。`GET /v1/status` 的 `resources[]` 含占用中（`held`：`lease_id`、`expires_at`）与隔离中（`quarantined`：`reason`、`since`、`lease_id`）资源；`holder_user` / `holder_token_id` 仅 admin 令牌可见。
- 三周后排障：用 `call_id` 串起网关日志、节点日志和审计。
- 运行手册（随文档发布）：隔离恢复、节点令牌轮换、macOS 重新授权、网关恢复。
- 第一版不做仪表盘、指标和链路追踪，单机规模下日志够用。

### Section 9: Deployment & Rollout Review

**发现 S9-1（WARNING，已自决）：** 节点手动升级，网关和节点版本可能不一致，而适配器元数据编译在程序里。已加协议版本握手和 `version_mismatch`，反例 14。

部署顺序：

```
备份 SQLite -> 停网关 -> 换程序 -> 启动（自动迁移） -> 逐台换节点 -> aru node doctor -> aru status
```

```
回滚：出问题 -> 换回旧程序 -> 恢复备份 -> 节点换回旧版 -> aru status
```

- 迁移：程序内置版本化 SQLite 迁移，只增不改。回滚依赖备份。
- 旧新并存：握手拒绝不一致的节点，设备显示不可用，不会静默出错。
- 第一版无预发环境，用一台设备先升级验证。
- 部署后 5 分钟检查：`aru status` 全部在线，跑一次申请、调用、归还。
- 功能开关：`raw`、`exec` 已默认关闭，不需要额外开关。

### Section 10: Long-Term Trajectory Review

| 项 | 结论 |
|---|---|
| 技术债 | 单点网关、手动升级、无隔离通知，都已知且可后补 |
| 路径依赖 | 协议和适配器元数据格式开源后难改，发布前定好版本规则 |
| 知识集中 | 需要架构文档、适配器编写指南和运行手册 |
| 可逆性 | 4/5：除开源后的协议外都可替换 |
| 生态 | 新仓库，无既有约定 |
| 一年后 | 三种模式、一个状态机，新工程师能看懂；前提是状态机代码集中 |

### Section 11: Design & UX Review

SKIPPED (no UI scope)。

### Outside Voice

Codex（gpt-6-astra，只读沙箱，项目非 git 仓库，所以用 `--skip-git-repo-check`）。提示词上限 30KB，它只读到正文前约三分之二，文档后半和本节未被审查。

| 发现 | 严重度 | 核对 | 处置 |
|---|---|---|---|
| O1 `navigate` 校验挡不住重定向和页面请求 | High | 成立，S3-1 的保证说过头 | D5 收窄保证 |
| O2 只校验 User 会绕过令牌白名单 | High | 成立 | 已修，只收紧 |
| O3 HTTP 上游调用无法确认已停止 | High | 成立 | 已修，未结束就隔离，列入实测 |
| O4 PID 复用可能误杀 | High | 成立 | 已修，比对 PID 和启动时间 |
| O5 至多一次没有服务端契约 | Medium | 成立 | 已修，先落库再下发 |
| O6 证据不能证明操作的是这份构建 | Medium | 成立 | 已修，要求可见构建标识，反例 15 |

### D5 答复（R3）

用户选「收窄保证」。信任模型已改为：浏览器令牌防误操作，不防恶意 Agent，只发给可信 Agent。`navigate` 校验保留，反例 16 改为验证直接打开被拒绝，并写明重定向和页面请求不在保证范围内。

### 审查收尾

Approval readiness: PASS。已核对：L1（D3 答复）、L2（D2 答复）、M1（模式答复）、R1（D4 答复）、R3（D5 答复）、R2（用户全局规则授权的小决策，均只收紧或补全）。

```
REALITY: premise-table pass 无代码，事实前提已在设计文档标注，上游事实未逐条核实记入 R3-13
REALITY: already-done pass 项目不是 git 仓库，无法 fetch；目录只有三份调研，确认没有已实现代码
REALITY: surface-check finding aru 命令都是新设计，上游命令和字段未逐条对照 --help，转入工程审查
REALITY: binding-decisions pass 只有 D2 和 D3 两条约束，已带入台账
REALITY: numbers pass 超时和保留期都是设计取值，工作量和文件数都标注为估算，没有实测基线
REALITY: deferred-asks pass 没有关联 issue；用户需求里的手机、权限管理已分别列入不在第一版和令牌白名单
REALITY: pr-count pass 没有 ship-policy，按默认每波一个 PR，第 3-8 步各成一波
```

### NOT in scope

- **用户批准延后（设计文档「不在第一版」）：** OIDC、Web 控制台、实时画面与人工接管、手机、网关高可用、虚拟机快照回滚、现场交接、细粒度策略引擎。
- **本轮新增：** 隔离通知（S8-2），属于范围扩展，保持范围模式不加。
- **本轮否决：** CLI 后台续期（D4 未选）、Chrome 企业策略限制（D5 未选）。
- **留给工程审查：** R3-13 上游事实来源；`disable` 对在途调用的影响；`clear` 的作用范围。

### What already exists

agent-desktop、WebBridge、Tailscale 直接复用。Simlock 只作设计参考和手机接入选项。本仓没有代码可复用。

### Dream state delta

这份设计完成后，Agent 能自助借用 Windows 和 Mac，跑完验证并带回证据。距离 12 个月理想还差手机、证据进 PR、人工接管和防恶意 Agent 的隔离。

### Error & Rescue Registry

见 Section 2，共 13 条错误路径，0 个未处理缺口。

### Failure Modes Registry

```
代码路径      | 失败方式                 | 已处理 | 测试     | 用户看到           | 已记录
--------------|--------------------------|--------|----------|--------------------|-------
租约          | 持有者崩溃或沉默          | 是     | 反例 11  | 过期后自动恢复      | 是
租约          | 设备离线时到期            | 是     | 反例 6   | DEVICE_UNAVAILABLE | 是
调用          | 执行中断线                | 是     | 反例 8   | RESULT_UNKNOWN     | 是
调用          | 重复提交                  | 是     | 反例 17  | 已有状态或冲突      | 是
回收          | 进程无法确认归属          | 是     | 反例 18  | quarantined        | 是
回收          | HTTP 上游未停止           | 是     | 集成     | quarantined        | 是
文件          | 哈希不符或拉取失败         | 是     | 集成     | 明确错误            | 是
文件          | 工具成功、回传失败         | 是     | 集成     | PARTIAL            | 是
节点          | 版本不一致                | 是     | 反例 14  | version_mismatch   | 是
上游          | 输出格式变化              | 是     | 契约     | FAILED             | 是
设备          | 锁屏、权限缺失             | 是     | 反例 4   | 明确错误            | 是
```

0 个 CRITICAL GAP。

### Diagrams

已产出系统架构、数据流、状态机、错误流（Section 2）、部署顺序、回滚流程。项目没有既有图，过期图 0 个。

## Implementation Tasks

由本轮发现综合而来。CC 时间按功能约 30 倍估算。

- [ ] **T1 (P1, human: ~1d / CC: ~1h)** — 实测 — 完成 The Assignment 并把结果写回开放问题
  - Surfaced by: Section 1 单点和上游假设；O3 的 `close_session` 行为
  - Files: 设计文档 Open Questions
  - Verify: 开放问题 1-4、6、7 都有实测结论
- [ ] **T2 (P1, human: ~2d / CC: ~1h)** — 租约 — 纯逻辑状态机加可注入时钟
  - Surfaced by: Section 1 状态机、R1、S1-1、S4-1
  - Files: 待定
  - Verify: 单元测试覆盖合法和禁止的状态转换，反例 1、2、9、11、12
- [ ] **T3 (P1, human: ~2d / CC: ~1h)** — 调用 — 先落库再下发，用可控暂停点测两种顺序
  - Surfaced by: O5、Section 4 异步顺序
  - Files: 待定
  - Verify: 反例 8、17
- [ ] **T4 (P1, human: ~1d / CC: ~30min)** — 回收 — 进程身份校验和 HTTP 上游未结束时隔离
  - Surfaced by: O3、O4
  - Files: 待定
  - Verify: 反例 18 和集成测试
- [ ] **T5 (P1, human: ~1d / CC: ~30min)** — 授权 — 文件、结果、取消、证据都校验资源白名单
  - Surfaced by: O2
  - Files: 待定
  - Verify: 低权限令牌读取高权限租约产物被拒绝的集成测试
- [ ] **T6 (P2, human: ~1d / CC: ~30min)** — 协议 — 版本握手和结构化日志
  - Surfaced by: S8-1、S9-1
  - Files: 待定
  - Verify: 反例 14；用一个 `call_id` 能串起网关和节点日志
- [ ] **T7 (P2, human: ~1d / CC: ~30min)** — 适配器 — 采集真实上游样本做契约测试
  - Surfaced by: Section 6
  - Files: 待定
  - Verify: 改坏解析时契约测试变红

### Completion Summary

```
+====================================================================+
|            MEGA PLAN REVIEW — COMPLETION SUMMARY                   |
+====================================================================+
| Mode selected        | HOLD SCOPE                                  |
| System Audit         | 无 git、无代码，只有三份调研和设计文档        |
| Step 0               | 保持范围，无范围变更                         |
| Section 1  (Arch)    | 1 issue found                               |
| Section 2  (Errors)  | 13 error paths mapped, 0 GAPS               |
| Section 3  (Security)| 2 issues found, 1 High severity             |
| Section 4  (Data/UX) | 7 edge cases mapped, 0 unhandled            |
| Section 5  (Quality) | 2 issues found                              |
| Section 6  (Tests)   | Diagram produced, 0 gaps                    |
| Section 7  (Perf)    | 1 issue found                               |
| Section 8  (Observ)  | 2 gaps found, 1 open by scope               |
| Section 9  (Deploy)  | 1 risk flagged                              |
| Section 10 (Future)  | Reversibility: 4/5, debt items: 3           |
| Section 11 (Design)  | SKIPPED (no UI scope)                       |
+--------------------------------------------------------------------+
| NOT in scope         | written (13 items)                          |
| What already exists  | written                                     |
| Dream state delta    | written                                     |
| Error/rescue registry| 13 rows, 0 CRITICAL GAPS                    |
| Failure modes        | 11 total, 0 CRITICAL GAPS                   |
| TODOS.md updates     | 0 items proposed                            |
| Scope proposals      | 0 proposed, 0 accepted                      |
| CEO plan             | skipped by mode                             |
| Outside voice        | Codex completed, 6 findings, 只审到正文前 2/3 |
| Lake Score           | N/A                                         |
| Diagrams produced    | 6                                           |
| Stale diagrams found | 0                                           |
| Unresolved decisions | 0                                           |
| Reality rows         | 7/7 rows, 0 unverified                      |
+====================================================================+
```

## Engineering Review

审查对象：本设计文档。项目不是 git 仓库，分支和提交号相关检查不可用。

### 范围记录

feature answers: 没有提出功能删减；structure: B「Original arrangement」，D1 答复；accepted scope: 设计文档现有范围不变，代码结构为 gateway、node、client、lease、adapter/desktop、adapter/webbridge、adapter/exec、proto 共 8 个包；pending remedies: Scope Challenge 和 Sections 1-4 的发现，逐条处理。

### 本轮核对的事实（只记结果，不含决定）

| 核对项 | 结果 |
|---|---|
| launchd 直接启动编译程序，再由它启动 `agent-desktop` | 辅助功能、屏幕录制都 `denied`，`list-windows` 和截图都 `PERM_DENIED` |
| 编译程序用 `responsibility_spawnattrs_setdisclaim` 启动子进程 | `list-windows` 成功，56 个窗口 |
| 编译程序经 `/bin/zsh -c` 启动子进程 | `list-windows` 成功，56 个窗口 |
| launchd 启动 zsh 脚本，脚本启动编译程序（保留脚本或 `exec` 替换） | 两种写法下 `list-windows` 和整屏截图都成功，约 2.8 MB |
| 编译程序每轮重新编译，二进制哈希变化 | 上述结果不受影响，授权始终在 `agent-desktop` 上 |
| 外来 `Origin`、`Origin: null`、本机其他端口的 `Origin` 调 WebBridge `navigate` | 都被拦截，没有开出标签页；不带 `Origin` 的对照组开出 1 个 |
| mac1 重启相关配置 | FileVault 关闭，自动登录已设置 |
| Windows 的 `agent-desktop` | `.cmd` 调 JS 脚本（5041 字节），真实程序是 `bin/agent-desktop-win32-x64.exe` |

## Decision ledger

### E1: Mac 节点的启动方式
> 2026-11-06 修正：下方「直接启动被拒」的归因不完整，真实原因是软链路径和 `--session`，见「真机验证记录」。启动方案不变。

Finding: 1，CRITICAL，confidence 9，设计文档「节点启动方式」的「macOS：LaunchAgent，用户登录时启动」和实测记录里「权限是否仍落在 agent-desktop 上是推断」，reviewer: Claude 加 mac1 实测
Plan baseline: LaunchAgent 启动节点，文档未写是否经过脚本；未批准具体启动链
Runtime evidence: 见「本轮核对的事实」。直接启动被拒，经 zsh 脚本启动成功。真实 Go 节点未测
Comparison grid:

| 选择 | 当前 | A 启动脚本 | B 给 aru 授权 | C 私有接口 |
|---|---|---|---|---|
| 启动链 | 未写明，按字面会被拒 | launchd -> zsh 脚本 -> aru | launchd -> aru | launchd -> aru，用 cgo 启动子进程 |
| 授权对象 | agent-desktop | agent-desktop | aru | agent-desktop |
| aru 升级是否要重新授权 | 不适用 | 不需要（实测） | 需要稳定签名才能不重新授权 | 不需要 |
| 依赖 | 无 | macOS 未写入文档的行为 | 本地证书或开发者账号 | 私有接口和 cgo |
| doctor 实测权限 | 待定 | 要 | 要 | 要 |

Question D2:
D2 — Mac 节点用什么方式启动？

Project/branch/task: agent-remote-use，设计文档审查，没有分支。

ELI10: macOS 会把权限算到「启动链上负责的那个程序」头上。刚才实测发现，如果 LaunchAgent 直接启动编译好的 aru 节点，节点再去调 agent-desktop，就算 agent-desktop 已授权，也全部被拒，也就是原设计按字面做出来不能用。三种办法都能绕开，差别在依赖什么。

Stakes if we pick wrong: 选错的话，Mac 节点要么升级一次就要人去重新点授权，要么依赖的行为在系统更新后失效。

Recommendation: A 启动脚本 because 实测已通过、不需要任何额外授权和 cgo，失效时由 doctor 明确报告。

Note: options differ in kind, not coverage — no completeness score.

Pros / cons:
A) 启动脚本 (recommended)
  ✅ 实测已通过，辅助功能和屏幕录制都正常，不需要你重新授权
  ✅ aru 升级不影响权限，节点可以自动替换而无需人工操作
  ❌ 依赖 macOS 没有写入文档的行为，将来系统更新可能失效
B) 给 aru 授权
  ✅ 走系统的标准机制，行为有官方文档支撑，不怕未公开行为变化
  ✅ 授权对象固定成 aru，换 computer use 工具时也不用重新授权
  ❌ 每台机器要配本地证书或买开发者账号，否则每次升级都要重新授权
C) 私有接口
  ✅ 不依赖启动脚本，由节点自己控制子进程的权限归属
  ✅ Terminal 等应用也在用这个接口，实测在这台机器上可行
  ❌ 要引入 cgo，失去一条命令交叉编译的能力，且接口没有兼容承诺

Net: A 用一条未写入文档的行为换零配置；B 最正规但门槛最高；C 代价最大。无论选哪个，doctor 都要在真实启动环境里实测权限。
Header: Mac 启动
Options:
A) 启动脚本 (recommended)
LaunchAgent 启动一个 zsh 脚本，脚本 exec aru node。授权继续给 agent-desktop，aru 升级不影响权限。doctor 在节点进程内实跑一次窗口列表和截图，失败报 permission_missing。不引入 cgo。工作量（人工约 0.5 天 / CC 约 15 分钟）。
B) 给 aru 授权
LaunchAgent 直接启动 aru，授权给 aru，用本地自签证书或开发者账号保持签名稳定。doctor 同样实测权限。工作量（人工约 2 天 / CC 约 1 小时，另需每台机器人工配置）。
C) 私有接口
aru 通过 cgo 调 responsibility_spawnattrs_setdisclaim 启动 agent-desktop，授权给 agent-desktop。doctor 同样实测权限。工作量（人工约 1 天 / CC 约 30 分钟，CI 需要 Mac 构建机）。

State: approved
Actual answer: A「启动脚本」，D2 答复
Accepted scope: LaunchAgent 经 zsh 脚本 `exec aru node`；授权给 agent-desktop；doctor 在节点进程内实测窗口列表和截图，失败报 permission_missing；不引入 cgo
History: 无

### E2: 回收时 HTTP 上游未结束的处理
Finding: 2，INFORMATIONAL，confidence 8，设计文档「等待 30 秒后仍有 HTTP 上游调用未结束时，无法确认它已停止，资源进入 `quarantined`，不放回可用，`close_session` 成功也一样」，reviewer: Claude 加实测
Plan baseline: 未结束就隔离，CEO 审查 O3 自决写入，明确交工程审查决定是否放宽
Runtime evidence: mac1 和 win1 上共 3 轮，`evaluate`、`wait` 在 `close_session` 后约 30 毫秒返回 `Detached while handling command`，后续请求没有发出。`upload`、`navigate` 未测
Comparison grid:

| 选择 | 当前 | A 先中止再判断 | B 保持原规则 |
|---|---|---|---|
| 等 30 秒后仍未结束 | 直接隔离 | 执行 `close_session`，再等 5 秒 | 直接隔离 |
| 5 秒内 HTTP 调用返回 | 不适用 | 继续回收，证据记录被中止的调用 | 不适用 |
| 5 秒后仍未返回 | 不适用 | 隔离 | 不适用 |
| 其余回收规则 | 现状 | 不变 | 不变 |

Question D3:
D3 — 回收浏览器时，调用卡住要不要先尝试中止再决定隔离？

Project/branch/task: agent-remote-use，设计文档审查，没有分支。

ELI10: 收回一个浏览器 profile 时，如果上一个 Agent 的调用 30 秒还没结束，原规则是直接隔离，等管理员处理。这条规则定得保守，因为当时不知道调用能不能被中止。现在实测 3 轮，`close_session` 都在约 30 毫秒内把调用中止了。可以改成先中止，确认调用返回了再放回可用，确实停不下来才隔离。

Stakes if we pick wrong: 太保守，一个长 `wait` 就要管理员解除隔离；太宽松，可能把还在跑的调用留给下一个持有者。

Recommendation: A 先中止再判断 because 只有确认调用已返回才放回可用，保证没有变弱，还省掉大多数人工解除。

Note: options differ in kind, not coverage — no completeness score.

Pros / cons:
A) 先中止再判断 (recommended)
  ✅ 卡住的 `wait` 不再需要管理员解除隔离，设备可以自动回到可用状态
  ✅ 调用没有返回时照样隔离，下一个持有者不会撞上还在跑的操作
  ❌ 已经发到外部服务器的请求撤不回来，证据里要标注这次调用被中止过
B) 保持原规则
  ✅ 规则最简单，不用实现中止后的等待和判断，少一条要测试的分支
  ✅ 不依赖 WebBridge 未写入文档的中止行为，上游变化时结论不受影响
  ❌ 任何超过 30 秒的调用都会造成隔离，要等人处理，违背不靠人的目标

Net: A 多一条分支，换来少量人工介入；B 更简单，但每次卡住都要人处理。
Header: 回收中止
Options:
A) 先中止再判断 (recommended)
等 30 秒后仍有 HTTP 上游调用未结束时，执行 `close_session`，再等 5 秒。调用返回则继续回收，证据记录被中止的调用；仍未返回则隔离。其余回收规则不变。工作量（人工约 0.5 天 / CC 约 15 分钟）。
B) 保持原规则
等 30 秒后仍未结束就隔离，`close_session` 成功也一样。其余回收规则不变。工作量为零。

State: approved
Actual answer: A「先中止再判断」，D3 答复
Accepted scope: 等 30 秒后仍有 HTTP 上游调用未结束时，若都是已实测可中止的动作（`evaluate`、`wait`），执行 `close_session`，再等 5 秒；返回则继续回收并在证据记录被中止的调用；其他动作或未返回则隔离；其余回收规则不变
History: D3 答复原文未限定动作。外部审查 O1 指出 `upload`、`navigate` 未测、HTTP 返回不等于停止，依用户「小决定按工程最佳实践自定」的指示收窄为已实测动作，方向是更保守。

### E3: 小决策（用户全局规则授权）

依据：用户全局规则「其余小决策自己拍板」，和 CEO 审查的 R2 相同。以下都只收紧或补全，不放宽已批准的保证。

| ID | 发现 | 决定 |
|---|---|---|
| E3-1 | A1 文件和心跳共用连接 | 文件走单独 HTTP，WebSocket 单条 16 MiB |
| E3-2 | A2 Windows `.cmd` 再解析参数 | 直接启动真实 exe |
| E3-3 | A3 扩展地址没有普通安装路径 | 第 6 步前核实，doctor 核对对应关系 |
| E3-4 | A4 守护进程和 Chrome 无人看管 | 节点拉起并检测，Chrome 不代启 |
| E3-5 | A5 接管标签页不被清理 | `attach_tab`、`list_browser_tabs` 不声明 |
| E3-6 | A6 上游参数能写任意路径 | 参数白名单，`--session` 由节点填 |
| E3-7 | C1 CLI 和 MCP 两份列表 | 共用 client 包的操作表，测试枚举核对 |
| E3-8 | C2 网关依赖执行代码 | 声明数据和执行代码分层 |
| E3-9 | C3 `disable`、`clear` 语义（R3-21 遗留） | 已写入「管理」 |
| E3-10 | P1 大结果塞进 SQLite | 64 KiB 以上进文件存储，上限 20 GiB，每小时清理 |
| E3-11 | 选型 | `modernc.org/sqlite`，`github.com/coder/websocket` |

Approval readiness: PASS。已核对：E1（D2 答复）、E2（D3 答复）、E3（用户全局规则授权，均只收紧或补全）、代码结构（D1 答复）。

### Section 1: Architecture Review

```
Agent -> client(CLI/MCP) -> gateway -> SQLite、文件存储
                              ^  |
              WebSocket 控制  |  |  HTTP 文件和大结果
                              |  v
launchd/任务计划 -> [zsh 脚本] -> aru node（桌面会话）
                                   |-> agent-desktop 真实程序
                                   |-> 每 profile 一个 WebBridge 守护进程 -> 扩展 -> Chrome profile
                                   |-> exec 子进程
```

回收（D3 修订，外部审查收窄）：

```
拒绝新调用 -> 等 30 秒 --都结束--> 终止进程树 -> 适配器清理 -> 删目录 -> 健康检查 -> available
                 |仍有 HTTP 调用，且都可中止；不可中止的直接 quarantined
                 v
           close_session -> 等 5 秒 --返回--> 继续回收，证据标记被中止
                                |未返回
                                v
                           quarantined
```

Two shapes：

- 形状 A（选中）：网关持有租约，节点只持有推送来的只读副本。
- 形状 B：每台设备的节点持有自己的租约，网关只做路由和发现。

```
type DeviceLeases interface { Acquire(req) (Lease, error) } // 节点实现，网关转发
```

选 A：跨设备的平台和标签选择、全局排队、令牌归属、设备离线时的归还，都需要一个在设备之外的状态。形状 B 要把这些再做一遍，节点离线时租约也不可查。A 把策略集中在 `lease` 一个纯逻辑包，接口更小。

八个红旗筛查：

| 红旗 | 位置 | 结论 |
|---|---|---|
| 拆分所有权 | 网关租约表和节点副本 | 副本只读，节点只拒绝不改写，保留 |
| 手工同步的列表 | MCP 工具和 CLI 命令 | 发现 C1，已修 |
| 信息泄漏 | 错误码 | 只定义在 `proto`，客户端不重复定义 |
| 可导入的内部实现 | 执行代码 | 发现 C2，已修 |
| 其余四项 | 无 | 未发现 |

发现：

- [CRITICAL] (confidence: 9/10) 设计文档「节点启动方式」— `macOS：LaunchAgent，用户登录时启动` 按字面实现时全部权限被拒。Dispositions: accepted，D2。
- [CRITICAL] (confidence: 8/10) 设计文档「适配器」— `节点调用本机 CLI`，Windows 上的入口是 `.cmd`，文本参数会被 `cmd.exe` 再解析，页面内容里的 `&` 能造成静默错值。Dispositions: accepted，E3-2。
- [INFORMATIONAL] (confidence: 8/10) 设计文档「转发」— `网关和节点之间是 WebSocket 长连接`，文件也走这里会饿死心跳，1 GB 文件走中继时节点被判 `offline`。Dispositions: accepted，E3-1。
- [INFORMATIONAL] (confidence: 8/10) 设计文档「清理的最低保证」— `WebBridge 执行 close_session`，而上游文档写明 `borrowed tabs stay open`。Dispositions: accepted，E3-5。
- [INFORMATIONAL] (confidence: 7/10) 设计文档 — `地址写入扩展的 local_url`，普通用户的操作路径未核实。Dispositions: accepted，E3-3。
- [INFORMATIONAL] (confidence: 7/10) 设计文档 — `由节点负责拉起`，守护进程退出和 Chrome 未开都没有写。Dispositions: accepted，E3-4。
- [INFORMATIONAL] (confidence: 7/10) 设计文档「适配器」— `未在映射里声明的动作默认拒绝` 只管动作，不管 `--trace`、`--screenshot`、`batch`。桌面持有者本来等于整机，所以不是越权，但会让审计和证据失真。Dispositions: accepted，E3-6。
- [INFORMATIONAL] (confidence: 7/10) 部署 — 网关只绑 tailnet IP，开机时 Tailscale 未就绪会启动失败。systemd 单元写 `After=tailscaled.service` 和重启策略，写入运行手册。Dispositions: accepted。

### Section 2: Code Quality Review

- [INFORMATIONAL] (confidence: 8/10) 设计文档「Agent 入口」— `能力和命令行对齐` 是两份手工列表。CLI 和 MCP 共用 `client` 包的操作表，测试枚举核对。Dispositions: accepted，E3-7。
- [INFORMATIONAL] (confidence: 7/10) 设计文档「适配器」— 适配器把声明和执行放在一起，网关会依赖 `exec` 代码。Dispositions: accepted，E3-8。
- [INFORMATIONAL] (confidence: 8/10) 设计文档「管理」— R3-21 遗留的 `disable`、`clear` 语义。Dispositions: accepted，E3-9。

R3-13 上游事实已核对：

| 事实 | 来源 | 结果 |
|---|---|---|
| `POST /command`、`upload.files`、`close_session`、`save_as_pdf.path` | WebBridge skill 文档加实测 | 成立 |
| `screenshot <PATH>` | agent-desktop 1.0.2 `--help` | 成立，是位置参数 |
| Windows Session 0 假成功 | 实测 | 成立 |
| Simlock 需要 Node 22、UAC 安全桌面不受支持 | 仅来自调研报告 | 未核实，不影响第一版 |

抽象审查：没有新增共享代码提取，`client` 操作表有 CLI 和 MCP 两个使用者。

### Section 3: Test Review

测试框架：Go 自带 `go test`，表驱动，不引入新框架。项目还没有代码，以下都是拟议路径。

```
代码路径                                        用户流程
[+] proto、client                               [+] 主链路（Mac、Windows）
  ├── [GAP] CLI 和 MCP 操作表一致                  ├── [GAP] [→E2E] 真机主链路
  └── [GAP] 版本握手（反例 14）                     └── [GAP] [→E2E] 真实 Go 节点权限（反例 19）
[+] lease                                       [+] 反例
  ├── [GAP] 状态转换全集                            ├── [GAP] 反例 1-3、5-18
  └── [GAP] 排队、硬上限、停机顺延                   └── [GAP] [→E2E] 反例 4、7（真机）
[+] gateway                                     [+] 错误状态
  ├── [GAP] 先落库再下发、去重（反例 8、17）          ├── [GAP] [→E2E] Session 0 拒绝（反例 20）
  ├── [GAP] 大结果进文件、存储满返回 PARTIAL          └── [GAP] 卡住调用的回收（反例 22）
  └── [GAP] 文件传输时心跳正常（反例 23）
[+] node
  ├── [GAP] 回收两种竞争顺序
  ├── [GAP] 中止后返回和不返回两支（反例 22）
  ├── [GAP] 守护进程退出：无租约重拉，有租约隔离（反例 24）
  ├── [GAP] 下载文件时回收（反例 25）
  └── [GAP] 清理中互斥继续有效（反例 26）
[+] adapter
  ├── [GAP] 参数白名单、`--session` 由节点填
  ├── [GAP] [→E2E] 特殊字符到达上游（反例 21）
  └── [GAP] 2.0.22、2.0.32 真实响应样本

COVERAGE: 0/15 路径有测试，项目还没有代码，全部写入计划
QUALITY: 无既有测试
```

不涉及 LLM 调用，没有评测范围。本计划不淘汰任何既有测试。

测试计划见内部设计评审记录（未公开）。

本节新增的测试都是已批准行为的必要证明，已写入计划。

### Section 4: Performance Review

- [INFORMATIONAL] (confidence: 8/10) 设计文档「调用语义」— `结果到达网关后由网关保存`，真实快照约 350 KB。4 个 Agent 每 5 秒一次快照时约 1 GB/小时（估算：350 KB × 12 × 60 × 4），全进 SQLite 会让库快速膨胀。Dispositions: accepted，E3-10。
- 规模未知：每次调用启动一个 `agent-desktop` 进程的开销未测，不影响 4 个 Agent 的规模，实现时看日志里的耗时。
- SQLite：WAL 模式，单写连接，设 `busy_timeout`；纯 Go 驱动的 WAL 细节未查到权威资料，实现时用并发测试确认。

### 范围审查结论

Step 0: scope accepted as-is。

- What already solves it：agent-desktop、WebBridge、Tailscale 直接复用；Go 标准库的 `os/exec`、`net/http`；SQLite 驱动和 WebSocket 库见 E3-11 [Layer 1]。没有第一方代码可复用。
- 文件数：原结构约 30 个（估算），超过门槛，D1 确认保留。
- 分发：见 Distribution Plan，CI 产物 6 个。
- TODOS：项目没有 TODOS.md，本轮没有新的 TODO 提议，未完成的实测都落到了 Next Steps。

外部资料：[Qt：责任进程](https://www.qt.io/blog/the-curious-case-of-the-responsible-process)、[coder/websocket 对比](https://websocket.org/guides/languages/go/)。

### Outside Voice

Codex（gpt-6-astra，只读沙箱，项目非 git 仓库，用 `--skip-git-repo-check`）。提示词含文档前 30 KB，并要求读全文，重点看上一轮没看到的后半部分。

| 发现 | 严重度 | 核对 | 处置 |
|---|---|---|---|
| O1 HTTP 返回不等于上游停止 | High | 成立，`upload`、`navigate` 未测 | E2 收窄到已实测动作，反例 22 加副作用断言 |
| O2 守护进程重启没有 session 恢复契约 | High | 成立 | 有活跃租约时判丢失并隔离，反例 24 |
| O3 下载文件期间的回收竞争 | High | 成立，本地审查漏了 | 文件拉取算在途，启动上游和回收互斥，反例 25 |
| O4 隔离没有继承互斥关系 | High | 成立 | 清理完成前互斥继续有效，反例 26 |
| O5 Windows 截图未证明实时 | High | 成立，已实测通过，只覆盖记事本 | 写入实测记录，真实应用验证提到第 3 步前 |
| O6 结果保留 24 小时和证据 7 天冲突 | Medium | 成立 | 结果也保留 7 天 |

依据：用户 2026-11-05 指示，非重大问题按第一性原理和工程最佳实践自定。这 6 条都只收紧或补全。

### 事实核对

| premise | claim | receipt | verdict |
|---|---|---|---|
| 权限归属 | 编译程序直接启动时被拒 | 本节「本轮核对的事实」 | verified |
| WebBridge 接口 | `/command`、`upload`、`close_session` | R3-13 核对表 | verified |
| Origin 拦截 | 网页不能驱动守护进程 | 本节「本轮核对的事实」 | verified |
| Windows 入口 | `.cmd` 外壳，真实程序是 exe | 本节「本轮核对的事实」 | verified |
| 截图实时 | 记事本下窗口截图随内容变化 | 实测记录 | verified，范围仅记事本 |
| Go 节点行为 | 与 C 启动器一致 | 无 | unverified |
| Simlock、UAC | 调研报告的说法 | 无 | unverified |

```
REALITY: premise-table pass 7 条前提 unverified=2，都不阻塞第一版
REALITY: already-done pass 项目不是 git 仓库，目录里只有调研和 docs，没有实现代码
REALITY: surface-check finding `--trace`、`--screenshot`、`batch` 和 `attach_tab` 是本轮查到的新面，已处理
REALITY: binding-decisions pass D2-D5 和 D1、E1、E2 都已带入，未重新引入被否决的默认值
REALITY: numbers pass 实测值都来自本轮探针，1 GB/小时、文件数和工作量标注为估算
REALITY: deferred-asks pass 没有关联 issue
REALITY: pr-count pass 没有 ship-policy，默认每波一个 PR，并行线路见 Worktree parallelization strategy
```

### NOT in scope（工程审查）

- 节点代启 Chrome：节点只报告，范围外。
- 系统更新后的启动链自动修复：doctor 报告即可。
- `agent-desktop` 升级免授权：上游是 ad-hoc 签名，无法解决，升级算人工操作。

### What already exists（工程审查）

没有新增的共享代码提取。上游工具和第三方库的复用见上。

### Failure modes（工程审查）

```
路径            | 失败方式              | 测试     | 处理               | 用户看到
----------------|-----------------------|----------|--------------------|---------------------
Mac 启动链      | 系统更新后权限失效     | 反例 19  | doctor 实测         | permission_missing
Windows 文本    | cmd 再解析            | 反例 21  | 直接启动 exe        | 不会发生
大文件          | 心跳被饿死            | 反例 23  | 独立 HTTP           | 不会发生
卡住的调用      | 中止后不返回          | 反例 22  | 隔离                | DEVICE_UNAVAILABLE
守护进程        | 退出                  | 集成     | 拉起，tool_unavailable | 明确错误
结果存储        | 存储已满              | 集成     | PARTIAL             | 明确错误
上游 Origin 拦截 | 升级后失效            | 手工清单 | 复查                | 无提示，手工清单兜底
```

0 个 critical gap。上游 Origin 拦截失效时没有运行时提示，但有手工清单覆盖。

### Worktree parallelization strategy

| Step | Modules touched | Depends on |
|---|---|---|
| 骨架和协议 | proto、gateway、node、client | — |
| 租约 | lease、gateway | 骨架 |
| 文件通道 | gateway、node | 骨架 |
| agent-desktop 适配器 | adapter/desktop、node | 骨架 |
| WebBridge 适配器 | adapter/webbridge、node | 文件通道 |
| exec 和证据 | adapter/exec、gateway | 租约、文件通道 |

Lane A: 骨架 -> 租约。Lane B: 文件通道 -> WebBridge。Lane C: agent-desktop 适配器。

Execution order: 先合骨架。然后 A、B、C 并行，合并后做 exec 和证据。Conflict flags: `node` 和 `gateway` 被多条线改动，骨架要先定好适配器接口和路由注册点。

## Implementation Tasks（工程审查）

由本轮发现综合而来。

- [ ] **E-T1 (P1, human: ~0.5d / CC: ~15min)** — node — macOS 启动脚本和 doctor 实测权限
  - Surfaced by: E1
  - Files: 待定
  - Verify: 反例 19，在 LaunchAgent 下跑，不在 SSH 下跑
- [ ] **E-T2 (P1, human: ~0.5d / CC: ~15min)** — adapter/desktop — 直接启动真实程序，参数白名单
  - Surfaced by: A2、A6
  - Files: 待定
  - Verify: 反例 21；断言实际 argv
- [ ] **E-T3 (P1, human: ~0.5d / CC: ~15min)** — node — 回收中止分支
  - Surfaced by: E2
  - Files: 待定
  - Verify: 反例 22，两支都测
- [ ] **E-T4 (P1, human: ~1d / CC: ~30min)** — gateway — 文件和大结果走 HTTP，存储上限和清理
  - Surfaced by: A1、P1
  - Files: 待定
  - Verify: 反例 23；存储满时返回 `PARTIAL`
- [ ] **E-T5 (P1, human: ~2h / CC: ~1h)** — 实测 — 锁屏检测、`local_url` 设置方式、Windows `snapshot` 内容
  - Surfaced by: 开放问题 4、7，A3，O5
  - Files: 设计文档
  - Verify: 各项写回实测记录。真实应用和锁屏需要用户配合
- [ ] **E-T8 (P1, human: ~1d / CC: ~30min)** — lease、node — 文件拉取算在途、启动上游和回收互斥、清理中互斥继续有效、守护进程丢失处理
  - Surfaced by: O2、O3、O4
  - Files: 待定
  - Verify: 反例 24、25、26
- [ ] **E-T6 (P2, human: ~0.5d / CC: ~15min)** — client — CLI 和 MCP 共用操作表
  - Surfaced by: C1
  - Files: 待定
  - Verify: 枚举测试，少一项时变红
- [ ] **E-T7 (P2, human: ~0.5d / CC: ~15min)** — adapter — 声明数据和执行代码分层
  - Surfaced by: C2
  - Files: 待定
  - Verify: 网关编译不依赖执行代码

任务清单未持久化到外部工具（项目当时不是 git 仓库），以本节为准。

### Completion Summary（工程审查）

- Step 0: Scope Challenge — scope accepted as-is
- Reality rows: 7/7 applicable rows emitted, 2 unverified premises
- Architecture Review: 8 issues found
- Code Quality Review: 3 issues found
- Test Review: diagram produced, 15 gaps identified（项目没有代码，全部写入计划）
- Performance Review: 1 issue found
- NOT in scope: written
- What already exists: written
- TODOS.md updates: 0 items proposed to user
- Failure modes: 0 critical gaps flagged
- Unresolved decisions: 0 in this review
- Outside voice: Codex completed，6 findings
- Parallelization: 3 lanes, 3 parallel / 1 sequential
- Lake Score: N/A，本轮问题不按覆盖度打分

## Review Summary

| Review | Focus | Runs | Status | Findings |
|--------|-------|------|--------|----------|
| CEO Review | Scope & strategy | 1 | CLEAR | mode: HOLD_SCOPE, 0 critical gaps |
| Outside Review | Codex（独立第二意见，自动运行） | 2 | completed | CEO 6 findings; Eng 6 findings; 全部已处理 |
| Eng Review | Architecture & tests | 1 | ISSUES OPEN | 27 issues, 0 critical gaps |
| Design Review | UI/UX gaps | 0 | — | — |
| DX Review | Developer experience gaps | 0 | — | — |

- **OUTSIDE COVERAGE:** Codex，plan-review 阶段，CEO 和 Eng 两轮都已完成。Eng 轮要求读全文，覆盖了上一轮没看到的后半部分。
- **CROSS-MODEL:** 双方都认为回收边界风险最高。本地审查靠实测发现了 Mac 启动链和 Windows `.cmd` 两个问题；Codex 发现了下载期间的回收竞争、隔离不继承互斥、保留期冲突，这些本地审查漏了。
- **VERDICT:** CEO CLEARED。Eng 已完成，发现都已处理或写入计划，状态按规则记为 ISSUES OPEN。没有未决问题，真实应用验证已收口：点击、读取、截图走通，文本输入未走通，用户决定遇到实际场景再处理，不阻塞开工。

NO UNRESOLVED DECISIONS
