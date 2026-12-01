# 缺陷 issue 分诊与分批根治（2026-11-30）

risk-tier: internal。基线 `da1efb7`（origin/main）。上一份分诊 `docs/sessions/261119-issue-triage/design.md` 覆盖的 issue 均已关闭或转 #144，与本批无交集，本批全部为新分诊。

## 范围

- 带 `bug` 标签的 open issue：#333–#349。
- 补标 `bug` 纳入：#324–#328（形式化验证 F-1..F-5）、#309（skill 文档缺口）。
- 不在范围：#144（阻塞:需真机）、#85（阻塞:需用户确认）、#329（enhancement）。
- 深审汇总单 #346–#349 与多项汇总单 #343/#344/#345 按条目拆子 issue（见「子 issue 映射」）。

## 第 2 步：主干复核

主脑已证：`git diff 67770fd da1efb7 -- . ':!docs' ':!*.md'` 为空——形式化验证（基线 67770fd）与深审（基线 da1efb7）的复现结论对当前主干代码原样成立。逐条复跑由只读卡 V0 在 da1efb7 干净检出上执行，结果见下表（V0 回收后回填）。

| issue | 条目 | 判定 | 证据 |
|---|---|---|---|
| （待 V0） | | | |

## 第 3 步：根因归并

### R1 网关「资源占用」状态分散在多处、迁移不是原子的

- **覆盖**：#325（放锁后置 draining 前可授新租约，含崩溃与部分归还变体）、#334（P1，saveReleased 与 updateReclaim 两次提交间崩溃）、#337（自愈不看 reclaim_stuck_calls）、#348-D2（替换配对 busy 检查认不出生产形态的待回收/draining）、#348-D3（revalidate/clear/自愈放回 available 后不 pump，立即授予不看同资源排队）、#344-1、#344-3、#344-5、#348-S1。
- **根因**：一个资源「能不能再授予」由四处数据共同决定——`lease_resources.released_at`、`leases.reclaim_pending_at`、`resource_states`（draining/quarantined）、内存 holdings/队列；释放、标待回收、置 draining 分在不同事务、不同锁段写；读取方（立即授予 `CheckAcquire`、排队 `tryGrantLocked`、替换配对 busy、自愈）各自拼一份判断。
- **为何反复出现**：没有一个「占用迁移」的唯一写端，也没有一个「资源空闲」的唯一谓词；每新增一个入口（部分归还、替换配对、自愈、revalidate）就要重新想一遍四处数据的组合，漏一处就是一个窗口。
- **根治**：
  1. 释放（整租/部分）= 一个 SQLite 事务内同时写「行释放 + 每资源待回收记录 + draining」，且在持 `g.mu` 时完成；崩溃后重启从待回收记录恢复（部分归还也留记录，hello 能补发）。
  2. 一个 `resourceBusy`/占用谓词（数据库侧），立即授予、排队、替换配对 busy、自愈前置检查全部调用它；自愈放行必须同时证明 `reclaim_stuck_calls` 为空。
  3. 一个「资源回到可授予」的唯一出口函数，内部必 `pumpLocked`；revalidate、clear、自愈、普通回收 OK 全走它。立即授予同样经 `queueBlocksDeviceLocked`。
- **只修症状会漏**：只在 release 放锁前置 draining 仍有崩溃变体（#334）和部分归还永久丢清理；只给 busy 查询补条件仍留 revalidate 插队。

### R2 调用终态没有权威对账：结果投递依赖「当前这条会话」与「内存等待者」

- **覆盖**：#349-D1（P1，同进程重连后在途调用结果写进旧会话闭包，cache 本会话不再冲）、#327（重报缓存整批删除、写失败只放回一条）、#328（换启动代后异步 RUNNING 不标 LOST）、#335（网关在 insertCall 后崩溃，RUNNING 永久卡住）。
- **根因**：节点侧结果的「待投递」只在写失败时进 cache，且 cache 只在 hello_ok 那一刻冲一次；网关侧 RUNNING/RESULT_UNKNOWN 的收敛只在「换启动代 + RESULT_UNKNOWN」这一种组合下发生。两端都没有「谁还在途」的权威集合可对账。
- **为何反复出现**：投递与会话生命周期耦合（闭包捕获 conn），恢复逻辑按已知故障枚举状态组合，每个未枚举的崩溃点都留一条永久中间态。
- **根治**：
  1. 节点：结果先入 outbox（与会话无关），由当前活跃会话发送并在网关确认后出队；新会话建立即冲 outbox；写失败不丢已出队以外的任何条目。
  2. hello 携带节点在途 dispatch 集合；网关对该设备所有 RUNNING/RESULT_UNKNOWN 行：不在「在途 ∪ outbox」里的一律收敛（LOST），在的保持等待（顾问意见第 7 条后删去「网关启动时 RUNNING 一刀切降级」）。调用状态所有写端经同一个带「允许来源状态」的迁移函数。
- **只修症状会漏**：只让 `markUnknownLost` 覆盖 RUNNING 修不了同启动代下的 #335（派发帧从未发出）；只修 cache 放回仍漏 #349-D1。

### R3 节点流水线「可否启动上游」的判定分散在多个阶段与多个取消入口

- **覆盖**：#333（P1，prepare 期间租约过期，invoke 前不复核）、#349-D2（call_cancel 不把未启动调用标 canceled）、#349-D3（waitInflight 用已耗尽的共享 timer）、#336（锁屏时无头资源回收返回 draining）、#339（exec lease.json 单 PGID 覆盖写，崩溃后孤儿进程组）、#344-7、#346-S1、#349-S1、#349-S2。
- **根因**：authorize 只在入口查过期；`markStarted` 只认回收设置的 `canceled`；call_cancel 走另一条只对已启动进程有效的路径；回收等待有两份实现（`drainInflight` 已修、`waitInflight` 未修）；回收健康判定没有按资源区分无头资源；exec 的进程归属记录是单值覆盖写。
- **根治**：`markStarted` 成为启动上游前的唯一闸，在同一把锁里核「租约仍在且未过期、未取消、未回收中」；回收与 call_cancel 共用同一个 `cancelInflight`；删除 `waitInflight` 改用 `drainInflight`；`inspectHealth` 对无头资源只看资源自身健康；exec 进程归属改为每调用独立记录、回收遍历全部。
- **只修症状会漏**：只在 invoke 加过期检查仍漏 cancel 未启动；只修 timer 留两份实现继续漂移。

### R4 令牌/会话权威迁移不是两阶段的

- **覆盖**：#340（吊销提交后、关 WS 前旧会话仍能接新调用）、#341（replace collect 回包丢失→新旧令牌皆不可用）、#343-2（配对限流与真实拒绝同形→邀请作废）、#344-6、#348-S2。
- **根因**：吊销/替换先提交数据库、再异步处置在线会话；派发只看 `g.conns`。替换配对在同一事务里「发新 + 吊旧」，新令牌未确认送达旧令牌已失效。限流没有自己的错误码。
- **根治**：吊销/替换/重发在持 `g.mu` 时提交并同时摘除 `g.conns` 中该设备会话（派发在同锁下看不到旧会话）；替换改两阶段——新令牌签发后旧令牌保留到节点首次以新令牌握手成功才吊销；限流用独立错误码，`join` 把它当可再次执行而非终态。
- **只修症状会漏**：只在 dispatchCall 加令牌复核仍有已派发帧在旧会话执行；只让 collect 重试违反「不自动重试」且仍可能在节点写盘前崩溃。

### R5 授权：资源白名单没有在每个「把资源纳入/导出」的入口统一执行

- **覆盖**：#324（P1 越权：extend 不查白名单）、#326（证据导出按任一资源授权打包整租）、#348-D1（证据「上一租约」按设备 LIMIT 1）、#344-2。
- **根因**：白名单检查是每个 handler 手写的；acquire 写了，extend 没写；证据写成「任一」。
- **根治**：一个「令牌对资源集合全部授权」谓词，acquire、extend、证据导出、调用重放句柄统一调用；证据前约查询按资源 join。
- **只修症状会漏**：下一个新增入口再漏。

### R6 适配器把「占用/归属」标记与真实资源状态分开维护

- **覆盖**：#338（ego cleanupSlot 置 closing 放锁后误杀下一任实例）、#346-D2（ego 孤儿按路径子串匹配）、#346-D3（LCU js 超时即放 busy，上游仍在跑）、#343-1（LCU active 标志与 monitor 竞态）、#346-D1（desktop 截图固定文件名）、#342（fs 校验与打开之间的符号链接 TOCTOU）、#344-8。
- **根因**：占用标记（closing/busy/active/路径校验结果）先于或晚于真实资源（进程、文件、目录）变化，并以弱标识（子串、固定名、事后校验过的路径）指代资源。
- **根治**：按适配器分别把占用标记与资源生命周期绑在同一临界区/同一句柄上：ego 在 closing 期间拒绝复用并在实例真正退出后才放槽、孤儿按精确 `--user-data-dir=` 参数匹配；LCU 超时保持 busy 直到 MCP 回复或 worker 死亡，active 在握手前置位；desktop 每调用唯一文件名；fs 改用 `os.Root` 句柄打开。
- **只修症状会漏**：各适配器独立，无跨适配器公共抽象（不新增）。

### R7 客户端/运维装配与文档漂移

- **覆盖**：#347-D1（`--out .` 误拒）、#347-D2（evidence 非原子落盘）、#347-D3（unix leave 缺 token 直接退出）、#345（ARU_ALLOW_EXEC 文档开关不存在、systemd 空 ARU_LISTEN 绑 `[::]`、compose 不透传环境、testfake perm 形状、gateway plist 缺日志路径）、#309（skill 未写 evaluate 时限与参数名）。
- **根治**：evidence 解包复用 `file.get` 的「临时文件 + 校验 + rename」并用 `filepath.Rel` 判逃逸；leave 缺 token 与 Windows 同语义；网关拒绝空监听主机（fail fast，而非依赖每个模板加必填保护）；文档以代码为准订正。

## 第 4 步：双顾问意见

两家：Codex astra（gpt-6.2-astra，报告 `~/.local/state/agent-config/consult/20261130-233541-codex-astra-09e2bb/report.md`，未读代码）；CC fable5（报告 `.../20261130-233558-claude-fable-09e2bb/report.md`，按外层要求只读核对了 gateway/node 关键文件）。

| # | 意见 | 来源 | 裁决 | 理由 |
|---|---|---|---|---|
| 1 | R1 漏写端：`handleResourceLost`（`gateway/ws.go:326-349`）与 release 同形两次提交；`startReclaim` 中 `setResourceState` 失败只打日志 | fable | 采纳 | 已对上代码；并入 B1 |
| 2 | R1 更底层根治：资源行 `released_at` 只由「回到可授予」唯一出口写，持有者放手另记一列；归还变单条 UPDATE，唯一索引 `lease_resources_active` 继续充当互斥；离线归还分支已是此形态 | fable | 采纳 | 让「放手后、清理前可再授予」在数据库层物理不可能，而不是靠 draining 补；与已有离线路径对齐，不是新机制 |
| 3 | B 拆分：astra 按「清理责任未解除不可授予」vs「恢复后按队列授予」拆；fable 按 B1=数据模型+唯一写端+唯一谓词、B2=唯一出口+pump+排队判定+自愈核 stuck 拆 | 两家 | 采纳（两家实质一致，取 fable 的切法） | 「原子释放 vs 统一谓词」拆会出现写端已换、读端拼旧判断的中间态 |
| 4 | 一个通用 `resourceBusy()` 布尔太粗：自愈要判断能否解除本次 draining，队首不能被自己挡 | astra | 采纳 | 写进 B1/B2 卡验收 |
| 5 | R2 先修与协议无关的结果投递（outbox），协议 v5 对账另做一个可发布增量 | astra | 采纳 | 拆为 C1（无协议变更，波次 1）与 C2（v5） |
| 6 | Q1：选 hello 在途集合 + 协议 v5，不选时间看门狗；在途集合必须在读循环里同步登记、快照「在途 ∪ outbox」同锁取；调用状态所有写端经带「允许来源状态」的唯一迁移函数（`abandonCall` 会把 LOST 写回 RESULT_UNKNOWN） | fable（astra 同向：看门狗只能标长期未决、不能判 LOST） | 采纳 | LOST 的含义变成「节点明确否认持有」；协议升级须用户确认部署节奏（见下「需用户确认」） |
| 7 | 网关重启时不要把全部 RUNNING 一刀切降级，先核 RUNNING 对外语义 | astra | 采纳 | 改为只由 hello 对账收敛，删掉草案「启动时 RUNNING→RESULT_UNKNOWN」 |
| 8 | 节点永不再上线时 RUNNING/UNKNOWN 永存，应由设备移除路径收敛 | fable | 采纳为 C2 验收项 | — |
| 9 | R3 拆根因：#339 属 R6（归属标记弱于真实资源），#336 是就绪分类问题 | fable（astra 同向） | 采纳根因拆分；#339 因 `terminateLeaseProcs` 在 `node/reclaim_engine.go` 仍随卡 D 交付，#336 拆小卡 D2 | 文件归属决定交付卡，根因说明分开写 |
| 10 | `markStarted` 复核租约后，重连 `resetLeases` 到补推之间 prepare 中的调用会被误判 LEASE_EXPIRED | fable | 采纳为「已知并接受的行为变化」写进卡 D 并测试锁定 | 至多一次不受影响，失败可见 |
| 11 | `markStarted` 与上游取消句柄建立之间的空档，取消必须送达；#339 要说明「进程已创建、记录未写」窗口 | astra | 采纳，写进卡 D 验收 | — |
| 12 | R4 拆三项（#340 撤权 / #341 凭据交付 / #343-2 限流） | astra | 部分采纳：#341 独立为 E2；#340 与 #343-2 同文件（`routes_pair.go`）合在 E1 | 文件重叠优先 |
| 13 | Q2：astra 反对「旧令牌保留到新令牌首次握手」（延长泄露旧凭据权限），倾向节点先生成候选令牌、网关原子切换；fable 指出普通配对 collect 已可重跑、hello 处已有消费点 `markPairingConsumed`，建议替换路径对齐为「collect 可重跑，设备旧令牌在消费点才吊销」，并要求待生效令牌有期限、核 HTTP 面 `lookupToken` 是否查当前指针 | 两家冲突 | **裁决：采纳 fable 方案 + astra 的约束**。替换配对 ≠ 吊销：显式吊销仍立即生效（E1 保证）；替换期待生效令牌带期限，到期配对显式失败；HTTP 面令牌判定必须同查当前指针，否则不合入 | fable 方案复用已有消费点、改动最小；astra 的「节点生成令牌」需改令牌格式与配对防调换，前提未证 |
| 14 | 用户重跑 `join` 不算自动重试 | fable | 采纳 | 符合「不自动重试」 |
| 15 | R5 授权放写端（`insertLease`/`extendLease` 同事务校验） | fable | 采纳，写进卡 A | 下一个入口无法漏 |
| 16 | #324 先单独合、证据两条放证据专用文件避免抢 `store.go` | fable | 采纳：A 只含 #324+#344-2；A2 证据卡把查询移出 `store.go` | 缩短 #334（B1）等 A 的时间 |
| 17 | #326 留在高优先：整包导出子集授权也可能达越权红线 | astra | 采纳：A2 排在 B1 之后的第一空位 | — |
| 18 | E 与 B 同文件（`store_pairing_replace.go`），E 不是无依赖；`ws.go` 三方争用 | fable | 采纳：#348-D2 busy 检查并入 E2，E2 串在 B1 之后；E1 不碰 `ws.go` | — |
| 19 | 加纯移动卡 P0 把 `handleResourceLost` 与 hello 注册序列拆出 `ws.go` | fable | **驳回** | 纯移动在 4 张卡在途时会与所有后续卡冲突，收益只是并行度；改为 B1→C2/E2 串行，P1 #334 的 B1 仍在第二位 |
| 20 | C1 的在途台账放新文件，不复用卡 D 在改的 `n.inflight` | fable | 采纳（台账属 C2，C1 只做 outbox） | — |
| 21 | #347-D2 须定原子性粒度：逐文件 rename 仍可能留半套证据 | astra | 采纳：G 卡要求整包解到临时目录、校验通过后整体替换 | — |
| 22 | LCU 超时保持 busy 须确认迟到回复有接收者释放，否则变永久占用 | astra | 采纳，写进 F-lcu 验收 | — |
| 23 | #324 后果是「越权调用」还是「越权占用并触发他人资源回收」需确认 | fable | 不影响处置（两者都越权，都在 A 修），A 的验收覆盖调用与占用两面 | — |

## 第 5 步：分批计划

在途上限 4。依赖只写产物/同文件；同文件依赖标「文件」。

| 卡 | 覆盖 issue | 主要文件 | 依赖 | 验收判据（摘要） |
|---|---|---|---|---|
| **A** 授权进写端 | #324(P1) #344-2 | gateway/routes_lease.go、store.go、新 store_lease_grant.go | 无（波次 1） | extend 越权被拒且不写库不推帧；重放句柄校验变异变红 |
| **D** 节点启动唯一闸 | #333(P1) #362 #363 #339 #353 #364 #344-7 | node/reclaim_engine.go、adapter_exec.go、stage_*、file.go、adapter/exec | 无（波次 1） | 过期/取消后上游 Invoke=0；回收等待不挂死；并发 exec 崩溃回收无孤儿 |
| **C1** 节点结果 outbox | #366(P1) #327 | node/node.go、新 result_outbox.go | 无（波次 1） | 旧会话调用新会话上报；批量写失败不丢 |
| **F-fs** os.Root | #342 | adapter/fs | 无（波次 1） | 校验后换符号链接不能越界读写 |
| **B1** 占用数据模型 | #334(P1) #325 + `handleResourceLost` 同形 + `setResourceState` 失败静默 | gateway/routes_lease.go、store.go、reclaim_engine.go、ws.go(handleResourceLost)、新迁移 | A（文件） | 两次提交间杀进程/部分归还/WS 写阻塞窗口，清理前均不可授予；重启后可补发回收 |
| **A2** 证据授权与前约 | #326 #357 #344-4 | gateway/evidence.go、新证据查询文件、store_file_test.go | 无 | 部分授权拒绝或按授权过滤；交错资源前约正确 |
| **D2** 无头资源健康 | #336 #365 | node/reclaim_verdict.go、node/adapters.go 等 | D 合并后（同目录不同文件，可并行；为控在途排后） | 锁屏下 exec/fs 回收不 draining |
| **E1** 令牌撤权 + 限流 | #340 #343-2(子) #344-6 #361 | gateway/auth.go、routes_pair.go、routes_admin.go、store_pairing.go、pair_ratelimit.go、proto/errors.go、node/join.go | 无 | 吊销提交后旧会话拿不到新派发；限流独立错误码、join 不作废邀请 |
| **F-ego** | #338 #351 | adapter/ego | 无 | closing 期间不复用；精确 profile 匹配 |
| **F-lcu** | #352 #343-1(子) | adapter/lcu | 无 | 超时保持 busy 至回复/worker 死；active 握手前置位 |
| **F-desktop** | #350 #344-8 #345-testfake(子) | adapter/desktop、internal/testfake/desktop | 无 | 每调用唯一截图名；去抖变异变红 |
| **G** 客户端/装配/文档 | #354 #355 #356 #345-其余(子) #309 | client/ops_evidence.go、cmd/aru/leave.go、网关监听校验、packaging/、docs/、skills/aru | 无 | `--out .` 可用；整包原子替换；unix leave 补偿；空监听 fail fast |
| **B2** 唯一出口 + pump | #359 #337 #344-1 #344-3 | gateway/reclaim_engine.go、reclaim_heal.go、lease_queue.go、resource_readiness.go、routes_lease.go | B1（产物：占用谓词/出口） | revalidate/clear/自愈后排队者先得；有 stuck 调用不自愈 |
| **E2** 替换配对可重跑 | #341 #358 #360 #344-5 | gateway/store_pairing_replace.go、ws.go(消费点)、node/join.go | B1（产物：占用谓词）、E1（文件） | 回包丢失后重跑 join 可恢复；busy 认生产形态待回收/draining |
| **C2** 协议 v5 在途对账 | #328 #335 | proto、node（读循环台账）、gateway（ws.go hello、调用状态唯一迁移函数） | C1（产物：outbox）、B1（文件 ws.go）；**需用户确认协议升级** | 换启动代/网关崩溃后 RUNNING 收敛；不会把仍在节点手里的调用判 LOST |

补位顺序（有卡合并或封存即补）：B1（A 合并后）→ A2 → E1 → F-lcu → F-ego → F-desktop → G → D2 → B2（B1 后）→ E2（B1、E1 后）→ C2（C1、B1 后，且用户确认）。

### 需用户确认

- C2 把 WS 协议升到 5：版本不等时节点直接退出，下一次发版后所有节点须同批升级（本仓发版与真机升级本就需用户授权）。C2 派卡前问。

### 子 issue 映射

#346→#350 #351 #352 #353；#347→#354 #355 #356；#348→#357 #358 #359 #360 #361；#349→#366 #362 #363 #364 #365。#343/#344/#345 在派出对应卡时按卡建子 issue（A、D 以 `Issue-Claim: #344` 认领各自条目）。

## 第 6 步：补轮分诊（2026-12-01，盯守纠偏后）

盯守指出 12 条 open 缺陷未入表。逐条在最新主干 `b68055bba578e44586fd9c858be1def4ed2ebff2` 上用 `git show`/`git grep` 核对缺陷代码或测试仍在，结论如下。

| issue | 主干核实 | 处置 | 批次 / 卡 |
|---|---|---|---|
| #374 | 仍在（S-audit 核对表；属 #344-5 测试缺口） | 纳入 | 在途 E2（与 #341 #360 同卡） |
| #375 | 部分已修：空监听、文档假开关已修且有测试锁；compose 环境行、网关 plist 日志键删掉不会让任何测试变红；systemd 单元 `${ARU_LISTEN}` 无 `:?` | 纳入（剩余项） | 第 5 批 V5（packaging/deploy 测试锁） |
| #381 | 仍在：`gateway/evidence_query.go` 只看 `released_at` 非空 | 纳入 | 在途 U-411 → PR #438 |
| #383 | 已修 | 已关（附证据） | T-383 → PR #436 合并 `b68055bba578e44586fd9c858be1def4ed2ebff2` |
| #397 | 仍在：`gateway/resource_readiness.go:43` 新启动代无条件删全部 `tool_unavailable`，`TestNewBootClearsLeftoverToolUnavailable`（`resource_readiness_test.go:410`）把「清掉」锁成期望；B2 未改这段 | 纳入 | 第 5 批 V3 |
| #410 | 部分已修：第 1 条有回归锁；第 2 条 `adapter/fs/fs_parent_windows.go` 的 `NtCreateFile` 只有交叉编译 | 第 2 条**不纳入：需真机**（Windows 交互会话） | 待用户（见「待用户批准」） |
| #411 | 仍在（四项） | 纳入 | 在途 U-411 → PR #438 |
| #421 | 仍在：`gateway/quarantine_clear_test.go:149` 读帧不按类型过滤 | 纳入（先定性：确认非生产重复下发） | 第 5 批 V2 |
| #430 | 第 1 条仍在：`gateway/routes_status_test.go:354` 无锁改写 `h.g.clock`；第 2 条（排队饿死）根因窗口已随 B3（#432）收进同一临界区 | 第 1 条纳入；第 2 条 **flaky 跟踪**，主干观察 | 第 5 批 V2 |
| #431 | 仍在：`adapter/ego/closing.go:74` 诊断日志 `call_id=- lease_id=- device=-` | 纳入 | 第 5 批 V1 |
| #435 | 仍在：`adapter/ego/ego_test.go:329` 就绪后立即 `os.Stat(heartbeat)` | 纳入 | 第 5 批 V1 |
| #437 | 两条均仍在：ego `TestTimeoutBoundsCLIWithDescendantHoldingStdout`（`ego_test.go:376`）墙钟 3 秒上界；`TestLeavePauseBlocksJoinZeroHTTP`（`cmd/aru/lifecycle_lock_test.go:106`）node.json 丢失，可能是真竞态 | 纳入 | ego 条 → V1；lifecycle 条 → V4（先确定性复现再定性） |

### 第 5 批（按文件切，互不重叠）

| 卡 | 覆盖 | 文件边界 | 依赖 | 验收判据 |
|---|---|---|---|---|
| **V1** ego 收尾 | #431 #435 #437-1 | `adapter/ego/**` | 无 | 删除失败诊断带真实 call/lease/device；心跳与超时测试改可控同步点，无墙钟上界；原断言保留 |
| **V2** 网关测试同步 | #430-1 #421 | `gateway/routes_status_test.go`、`gateway/quarantine_clear_test.go`（若需改时钟读法再申请） | 无 | `-race` 下无 DATA RACE；读帧按类型断言；#421 写明生产侧是否存在重复下发 |
| **V3** 新启动代保留回收判定 | #397 | `gateway/resource_readiness.go`、`resource_readiness_test.go`，必要时 `node/` hello | U-411 无重叠，可并行 | 新启动代不清掉回收写入的 `tool_unavailable`，直到节点对该资源报就绪；空窗内桌面租约不授出；改写原锁定「清掉」的测试 |
| **V4** 节点生命周期锁 | #437-2 | `cmd/aru/leave*.go`、`cmd/aru/lifecycle_lock*.go` | 无 | 确定性复现 leave 暂停期间 node.json 丢失；真竞态则修生产，测试问题则改同步 |
| **V5** 装配测试锁 | #375 剩余 | `packaging/**`、`deploy/**` 及其测试 | 无 | 删 compose 环境行 / plist 日志键测试变红；systemd 空 `ARU_LISTEN` 单元级失败 |

派发顺序（在途上限 4，现有 E2、U-411 两张）：V3、V1 先派；V2、V4、V5 有卡合并即补。

汇总单收口：#348 待 E2（#360）合并后关；#344 待 E2（#374）合并后关；#345 待 V5（#375）合并后关。

## 第 7 步：冲线期只读深审与第 6 批（2026-12-01）

盯守转达用户裁决：Codex 冲线开关开到 12-02 07:30，期间单仓实现卡 ≤6、只读卡 ≤4；已知缺陷派完后可按 P1 红线派只读深审，核实后开 bug 单纳入本轮，P2 及以下合一张改进汇总单、不排实现卡。

### 只读深审（主干 `b68055b`，四张按模块切）

| 卡 | 范围 | 执行器 | 结论 |
|---|---|---|---|
| W-gw-lease | 网关租约/回收/占用/队列/调用状态 | kimi-pi（codex-pi-sol cyber_policy 拒后改派） | 无 P1；P2×2、P3×4 → #449 |
| W-gw-auth | 网关认证/配对/令牌/文件/审计 | grok-pi | 无 P1；P2×3、P3×2 → #449 |
| W-node | 节点流水线 + exec/fs | grok-pi（codex-pi-sol 拒后改派） | **P1×2**：#446、#447（主脑在主干 `0dd7467` 核对代码仍在）；P2×1 → #449 |
| W-adapters | 桌面/浏览器适配器与客户端 | kimi-pi（codex-pi-sol 拒后改派） | 无 P1；P2×2、P3×4 → #449 |

### 第 6 批实现卡与第二轮深审（2026-12-01 ～ 2026-12-02）

| 卡 | 覆盖 | 最终 PR / 合并提交 | 结论 |
|---|---|---|---|
| X-443 | #443（V1 终审 P2：ego 残留墙钟、组长 ESRCH 防回退测试） | PR #448 → `494b4eca` | 已合并关单 |
| U-411 / U2-411 | #411 #381（伴随 fs 共享、0407 迁移、证据 `ended_normally`） | PR #438 → `83139ff6` | 已合并关单 |
| Y-445 | #445（V3 终审 P2：无探活假就绪、旧行解除入口、hello 原子性） | PR #452 → `82bbde5d` | 已合并关单 |
| Y-447 | #447（P1 fs push 取消后已写入） | PR #451 → `b89f0da4` | 已合并关单 |
| Z-453 | #453（exec 回收清理失败测试 flaky） | PR #454 → `12676c03` | 已合并关单 |
| Y-446 / Y-446-clean | #446（P1 Linux exec 后台子进程孤儿） | PR #463（接续 PR #450）→ `a6cbe225` | 已合并关单 |
| Y-455 | #455（P1 fs 读动作拒绝节点 DataDir） | PR #456 → `5531c446` | 已合并关单 |
| Y-457 / Y-457b | #457（P1 部分归还在途隔离自愈无条件 `LeaseEnded=true`） | PR #460 → `726876e6` | 已合并关单 |
| Y-458 | #458（P1 协议版本不匹配 hello 改写设备 `boot_id`） | PR #459 → `e90192dc` | 已合并关单 |
| Y-461 | #461（P1 `aru leave` 将 `*url.Error` 包装的 `GATEWAY_PIN_MISMATCH` 误判为不可达） | PR #462 → `4f1093ed` | 已合并关单 |
| E2 / E2-clean / E2-fix1 | #341 #374 #360（替换配对两阶段交接、0408 迁移，收口 #348 #344） | PR #464（接续 PR #433）→ `66d9b1b3` | 已合并关单 |

#### 第二轮只读深审（主干 `b89f0da`，6 张按模块切）

| 卡 | 范围 | 执行器 | 结论 |
|---|---|---|---|
| D-gw-lease | 网关租约/回收/占用/队列 | grok-pi | 无 P1；P2×4、P3×2 → #449 |
| D-exec-fs | exec 与 fs 适配器 | grok-pi | **P1×1**：#455（已由 PR #456 合并关单） |
| D-gw-call | 网关调用/文件/审计/证据 | kimi-pi | 无新 P1/P2；P3×4 → #449 |
| D-node-core | 节点流水线与回收引擎 | grok-pi | **P1×1**：#457（已由 PR #460 合并关单）；P2×1 → #449 |
| D-gw-ws | 网关 WS 握手/就绪/状态帧 | grok-pi | **P1×1**：#458（已由 PR #459 合并关单）；P2×2、P3×2 → #449 |
| D-adapters-client | 桌面/浏览器/ego/lcu 与客户端 CLI | grok-pi（codex-pi-sol `cyber_policy` 拒后改派） | **P1×1**：#461（已由 PR #462 合并关单）；P2×1、P3×1 → #449 |

## 打回明细

| 卡号 | PR | 第几轮 | 打回来源 | 问题类型 | 一句话原因 | 返修方式 |
|---|---|---|---|---|---|---|
| A | #378 | 1 | Codex 终审（codex-pi） | 语义：逻辑 | 写端授权谓词只认授权行、不认令牌已吊销，排队申请在吊销后仍获授 | resume |
| D | #382 | 1 | Codex 终审（codex-pi） | 语义：并发/时序 | EGO 取消早于句柄登记漏掉；回收打断已返回 exec 的产物上传；共享拉取连坐；cancel 早于登记被忽略 | resume |
| E1 | #385 | 1 | Codex 终审（原生 codex） | 语义：越权 | 旧 approved 配对跨「设备移除+同名重建」续接 collect，吊销新设备令牌并摘除其在线会话（grok 终审未发现） | resume |
| F-lcu | #379 | 1 | Codex 终审（原生 codex） | 语义：生命周期 | macOS 启动器退出而子进程持标准流，cmd.Wait 被复制管道拖住，onLost 不发、会话卡 BUSY（grok 终审未发现） | resume |
| C1 | #377 | 1 | gate 主审（primary） | 语义：可靠性 | 结果仅凭本地 WS 写成功即出队，网关落库前断连丢唯一副本；并入协议 v5 结果确认 | resume |
| G | #390 | 1 | Codex 终审（原生 codex） | 语义：越权/误操作 | Unix leave 令牌缺失时卸载的是当前常驻节点服务而非待退出配置所属服务 | resume |
| F-fs | #386 | 1 | gate 主审（primary） | 语义：并发/时序 | 根目录自身在校验后被替换的竞态；push 的 DataDir 限制可经根内符号链接绕过；逃逸分类依赖错误字符串（grok、kimi 两家交叉终审未判阻断） | resume |
| D | #382 | 2 | Codex 终审（codex-pi 复审） | 语义：跨边界 | 节点侧已修；网关归还撤持有后拒绝在途产物上传（基线已存在，归 B1 释放模型）→ 拆 #398 依赖 B1，D 按节点侧验收 | 拆新卡（#398） |
| B1 | #399 | 1 | draft CI（gate/quality vet） | 语义冲突 | 卡分支基于旧主干，删除的 saveResourceReleased 仍被已合并 A2 测试引用 | delegate resume 合主干修 |
| G | #390 | 2 | gate 主审（primary） | 数据丢失 | 解包到已有目录逐成员覆盖同名文件、发布中途失败留半套 | 续修轮已用尽，新卡 G2 改派（接 G head） |
| F-fs | #386 | 3 | 交叉复审（kimi-pi） | 安全：TOCTOU | DataDir 判定与实际写入非同一句柄，判定后换父目录为指向 DataDir 的链接仍可写入（PoC 实测） | delegate resume（grok 第 2 轮） |
| J-reclaim | — | 0 | 在途上限 | 调度 | F-fs 返修回派后本仓在途达 5 张，停止 dlg-20261130-181615-68aaa2（刚开跑），待空位重派 | 主脑撤卡 |
| C1 | #377 | 3 | gate 主审（primary） | 数据丢失 | 大 PARTIAL 有等待方时不入库，等待方离开后确认帧固化空终态（grok P2 被主审升 major） | 续修轮已用尽，新卡 C1b（主干为基线并入 C1） |
| C1b | #405 | 1 | gate 主审（primary） | 违反设计契约 | 大 PARTIAL 一律入库违反设计 :161「不落库只留原因」；与上轮主审 major 方向相反，按设计权威改为同一临界区判定+投递 | delegate resume |
| F-fs | #386 | 4 | gate 主审（primary） | 安全：TOCTOU | 未配置 Roots 分支 DataDir 仍按路径判定，replace 可覆盖 DataDir；上溯 256 跳硬上限 | grok 续修轮用尽，新卡 F-fs2（codex-pi-sol，主干为基线并入 F-fs） |
| F-fs2 | — | 0 | 派发 | 执行器拒绝 | codex-pi-sol 实现卡被 cyber_policy 拒（分支仅有合并 F-fs 的 5bdf80f），改派 grok-pi | 改派 |
| J-reclaim | #409 | 2 | gate 主审（primary） | 资源生命周期 | 回收步骤超时后遗留执行体仍在跑，clear 可并发新一轮清理；pidfd 未声明最低内核 | 续修轮用尽，新卡 J2（codex-pi-sol，主干为基线并入 J） |
| J2 | #415 | 1 | 交叉终审（grok-pi P1；kimi 记范围外） | 并发/重入 | 重连重发 reclaim 在首轮未超时时通过 reclaimBusy，并发清理并可报可用；主脑裁定按 P1 | delegate resume（开始即登记 active） |
| C2 | — | 0 | 派发闸（scope_conflict_active_dispatch） | 调度：主脑拆卡失误 | B2 卡 Scope-Globs 写成 gateway/**，独占网关目录，C2（及 P-398）的 gateway 测试 glob 与之冲突被拒；应按文件切 glob | B2 完成后再派 C2/P-398 |
| C2 | — | 0 | 派发闸（scope_conflict_active_dispatch） | 调度：主脑拆卡失误 | 重派时与 P-398 的 gateway/*_test.go 测试 glob 冲突（同类失误第二次：测试 glob 未按文件前缀切） | P-398 完成后再派 C2 |
| B2 | #424 | 2 | gate 主审 fail（ready 后完整 gate） | 判据错 | 为 #337 加「卡死记录存在即拒自愈」，但自愈只用于 inflight 隔离、该隔离必有卡死记录且记录无删除路径 → 自愈永远被拒，在途返回自愈功能失效；两家交叉终审都把改写的测试期望认作 #337 合规而放过 | 新卡 B3：放行条件改为卡死集合 ⊆ 节点声明已返回集合（同启动代），恢复原 e2e |
| F-fs | — | 0 | 其他（执行器安全过滤） | 其他：执行器拒绝 | codex-pi-sol 对符号链接逃逸修复卡触发 cyber_policy，零提交 | 改写派单换执行器（grok-pi） |
| U-411 #411 | 草稿 CI 红：`TestFSCompanionAllowsParallelBrowserLeasesAndReclaim` | **主脑判据错**：卡面要求 fs 伴随资源与普通资源一致互斥，违背设计（`lease/lease.go:159-160` 伴随资源由并行浏览器租约共享）；真缺陷是 0405 占用唯一约束对 fs 强制单持有。resume 一轮改为约束与 `lease.Conflicts` 一致 |
| V3 #397 | 完整 gate 主审 major：回收写入不更新来源标记、新启动代重置误删 | **主审误报**：主脑一次性副本实测回收写入后 detail=reclaim_readiness、新启动代重置后行仍在（`detail = excluded.detail` + `WHERE fromReclaim`）。resume 一轮只补回归测试锁该场景并加注释，不改生产逻辑 |
| Y-446 #446 | 主脑验收打回：调用返回前即终止同组后台进程，违反设计 `docs/designs/agent-remote-use.md:535`（后台进程活到回收）与 :118（节点不自行杀进程） | **主脑卡面失误**：目标 1 写了「例如调用返回前」选项而未核对设计。resume 一轮改为保留僵尸组长维持组身份，回收/clear 时按已核实成员终止 |
| Y-446-merge | #450 | 2 | gate 主审（primary） | 语义：测试完整性 | `adapter/exec/lease_procs_test.go:88` 删去短命调用持久化进程身份字段断言后，未在存活进程组路径补回等价断言 | 改写新卡 Y-446-fix-test（禁 resume）补存活组 JSON 身份断言 |
| Y-446-clean | #450→#463 | 3 | 合并预检（`pr_merge_ready.py`） | 机械：署名闸 | PR #450 两亲合并主干引入无署名 GitHub 合并提交，触发 `MERGE-RECEIPT-IDENTITY-PREMERGE` | 改写新卡 Y-446-clean（基于主干单提交逐字节重放）开 PR #463，关 #450 |
| Y-457 | #460 | 1 | 原生 codex 终审（被 `cyber_policy` 中断前实测抓出） | 语义：并发/断连竞态 | `cleanInflightReclaim` 查易失内存表 `n.leases[leaseID]` 推断 `leaseEnded`，断连调用 `resetLeases()` 后误判 `true` 删活跃租约目录 | 改写新卡 Y-457b 改为由 `runReclaim` 权威 `!partial` 传入并补断连回归 |
| E2-clean | #464 | 1 | 原生 codex 终审（`dlg-20261201-210823-2313ff`） | 语义：并发/状态覆写 | ① 候选 hello 接管事务前未复查 `checkReplacementDeviceBusyTx`，collect 后新借租约会被换证中断标 `restart`/调用标 `LOST`；② 旧会话 `device_status` 帧越过锁外检查后可能排在接管提交后覆写新会话状态 | 改写新卡 E2-fix1 事务内复查占用 + `applyWSDeviceStatus` 锁内会话指针守卫 |

### 终审执行器偏离记录

- 简报要求终审用 `delegate --executor codex`。本会话 C1、F-lcu、A2、E1、F-fs 的首轮终审落到 grok-pi，原因**不是**在途上限或水位：codex-pi 终审 C1 被 OpenAI `cyber_policy` 安全过滤拒绝（报告 20261130-155647），原生 `--executor codex` 预检报 `readonly_profile_unsupported`（只读执行档仅 pi 系支持），主脑据此改派 grok-pi。
- 补审实测（2026-11-30 16:44 UTC）：原生 `--executor codex`（gpt-6.2-sol）对 C1、A2、F-fs 终审卡同样 `turn.failed`：「This content was flagged for possible cybersecurity risk」，零产出（报告目录 20261130-164200 / 164246 及 F-fs 对应目录）。codex 与 codex-pi 同模型同过滤，被拒卡在 Codex 家无可用终审通道。
- 盯守纠偏后：grok 结论只作参考；以上五张合并前补一轮原生 `--executor codex` 终审（卡面改 default 执行档 + `Verify-Command: git diff --exit-code HEAD` 约束不改仓）。
- 2026-12-01 冲线期：V2（PR #442）、V4（PR #441）终审派原生 `--executor codex` 被 `executor_inflight_limit(30/30,pool=codex)` 挡下，改由 kimi-pi 单家终审。**这不是简报允许的降级情形**（简报只允许安全过滤拒审时降级）；盯守认可仅限只改测试的卡。改动业务代码的卡终审仍等原生 codex 名额，期间先推进别的卡。
- 2026-12-01 冲线期：V5（PR #444，只加 packaging 测试）原生 codex 终审同样被 `executor_inflight_limit(30/30,pool=codex)` 挡下，改 kimi-pi 单家终审，理由同上（仅限只改测试的卡）。
- 2026-12-01：U-411（PR #438）、Y-446（PR #450）原生 codex 终审 `cyber_policy` 拒，按裁决改 grok-pi + kimi-pi 交叉终审（允许的降级情形）。
- 2026-12-02（AGY 主脑接手段）：Y-455（PR #456，`dlg-20261201-162138-db23e8`）与 Y-457（PR #460，`dlg-20261201-165136-7abe84`）原生 codex 终审均触发 `cyber_policy` 拒审，按裁决改 grok-pi + kimi-pi 双审（其中 Y-457 原生 codex 在中断前实测抓出断连 P1 竞态，主脑已采纳并派 Y-457b 根治后交双审零 finding 通过）。Y-458（PR #459）、Y-461（PR #462）、E2-clean（PR #464 首轮与 E2-fix1 复审）均由原生 `--executor codex` 独立完成终审。

## 待用户决定（含原「待用户批准」）

（2026-12-02 凌晨用户睡眠期间按盯守规则不执行生产部署与实机操作，全部 PR 已合并进主干，以下两项待用户醒来拍板后执行）

| 事项 | 关联 PR / 主干 SHA | 证据与风险 | 推荐选项 |
|---|---|---|---|
| **生产部署与发版（protocol 4 → 5 + 迁移 0405–0408）** | 主干 `66d9b1b3f2cc788eb62ed6e06504a2c0e761a88c`（含本批全部缺陷修复 PR #432–#464） | 本机实测现网 `aru version` = `0.1.0-rc.30 protocol 4`。主干含协议升版（WS v5，版本不等节点退出）及 4 项不可逆 SQLite 迁移（`0405_lease_occupancy`、`0406_reclaim_heal_boot`、`0407_lease_end_reason`、`0408_pairing_replace_activation`），须网关与全部节点（含 dev02 控制端）同批切换。 | **推荐（由用户确认窗口后执行）**：① 先读 `deploy-ops` 检查清单并备份网关 SQLite DB；② 打新 `v0.1.0-rc.31` tag 触发 release 构建；③ 升级网关并核验 0408 迁移；④ 同批升级各真实设备节点与 dev02 控制端，逐台 `aru version` / `aru status` 回读验证。 |
| **#410 第 2 条 Windows 真机验证** | #410（`adapter/fs/fs_parent_windows.go`） | `NtCreateFile` + `..` 父目录打开语义目前仅有 `GOOS=windows` 交叉编译，缺少 Windows 交互会话实机验证（公司机器屏幕/页面内容不回显）。 | **推荐**：随上述同批 Windows 节点升级后，在 Windows 交互会话跑一次 `fs.push` 相对父目录用例，只输出状态与退出码；通过即附证据关闭 #410。 |

### 用户裁决记录

- 2026-12-01（用户原话「给你授权，自行去验证和部署都没问题。」）：真机验证（含 #410-2 Windows）与网关/节点部署授权主脑自行执行；部署前仍先备份网关数据库，公司机器屏幕与页面内容不回显。（注：2026-12-02 凌晨因跨 protocol 4→5 全网同批切换且用户睡眠中，经盯守提醒改为写入「待用户决定」清单待白天窗口执行。）

- 2026-12-01（经盯守转达，用户原话「按你建议吧」）：B1 #399 批准合并（交叉终审 grok+kimi 通过、完整 gate 含主审全绿）。合并后**不部署网关**；网关升级前须先备份网关数据库，部署时机另问用户。已合并：#399 → d4a3ba66ac43c529a3d7a644609dbfdab91944d3（已从待批表移除）。合并前主脑在临时树对「B1 + 最新主干 5fb6d5d」跑 make lint && make test 复核语义冲突，全绿。

## 流程摩擦记录

1. **OpenAI `cyber_policy` 安全过滤大面积拒审（最高耗时摩擦）**：codex / codex-pi-sol 对涉及进程回收、令牌权限、fs 数据目录越权、只读深审「找缺陷」类任务大面积触发 `cyber_policy` 拒审（两轮深审与 #438/#450/#456/#460 终审均中招），每次白耗 3–8 分钟等待后再改派 grok-pi + kimi-pi 双审。上游已有 open lesson issue `agent-config#8206` 跟踪。
2. **两亲合并主干引入无署名提交触发 `pr_merge_ready.py` 拦截**：PR #450（`Y-446-merge`）采用 `git merge --no-ff` 追平主干后，GitHub PR commits 列表把主干的 GitHub Web 合并提交（无 `Dispatch-Id`/`Agent-Session` trailer）一并算入 PR 历史，不仅使 PR 体积预检膨胀到 5001 行，还被 `MERGE-RECEIPT-IDENTITY-PREMERGE` 拦下；改用基于最新主干的干净单提交重放（PR #463、PR #464）彻底解决。建议后续遇冲突或长尾分支统一基于最新主干重放单提交而非反向合并旧主干。
3. **跨工具主脑交接（Claude Code → AGY）与 `delegate collect` 会话归属校验**：AGY 主脑接手上一会话已封账的 8 张派发时，`delegate collect` 校验 `owner_session` 拒绝跨会话回收（仅能收集本会话新派发的卡），属可预期但需在交接指引中明示。
4. **宿主 `/tmp` 不传播进 Docker 与宿主 inotify 配额耗尽**：多个执行器与审查器在 `/tmp` 下建一次性副本挂载进 Docker 均读到空目录，挪到 `$HOME` 下解决；`node` 包 `TestReclaimAllExecProcessGroupsAfterRestart` 多次因宿主 inotify 实例上限报 `too many open files`（对照 base 同败确认非回归）。
5. **两家顾问改变的关键决策**：
   - **CC fable5**：① 将 R1 根治从「加 draining 补丁」推进到底层数据模型（`released_at` 仅由唯一出口写，唯一索引继续充当物理互斥）并补齐 `handleResourceLost` 漏写端；② 提出 C2 协议 v5 + 唯一调用状态迁移函数；③ 给出 E2 复用已有 `markPairingConsumed` 消费点的两阶段替换方案；④ 建议 R5 授权下沉到写端同事务校验、并把 #324 与证据查询拆卡减少 `store.go` 争用。
   - **Codex astra**：① 将 R2 拆为无协议变更的 C1（outbox）与协议 v5 的 C2（对账），删去「网关重启时 RUNNING 一刀切降级」；② 补充 E2 替换配对与显式吊销的权限边界约束；③ 推动 G 卡证据解包改为整包临时目录校验后原子替换、F-lcu 超时保持 busy 须确认迟到回复释放者；④ 将 #326 留在高优先。
   - **本轮原生 codex 终审的价值**：虽然安全类卡受 `cyber_policy` 影响，但原生 codex 在 E1、F-lcu、G、Y-457（断连 `resetLeases` 误删目录）、E2-clean（接管前漏查 busy + 旧会话状态帧覆写）连续抓出其他审查器漏掉的真实 P1，证明高风险逻辑卡坚持原生 codex 终审极具价值。
