# #303 PR1：Windows 节点生命周期、准入与退出证明

- 卡：#303 PR1（windows-node-lifetime-lock）
- Base：80b1371625609bff83a6c086ca67cebdc55dbda5
- 状态：implementing

## 目标

新版 Windows `aru join` / 重新 join / `aru leave` 形成同一条可证明的生命周期：

1. 计划任务动作直启 `conhost --headless <aru> node run --config <cfg> --from-task`，
   调度器跟踪到 conhost → aru 真实父子链；`/End` 传导到节点进程（移植 #304）。
2. 节点启动准入：先取得本数据目录 `node.lock` 独占锁并终身持有，再检查令牌
   封存状态；迟到启动（分钟触发、手工 `/Run`）要么被锁拒绝、要么被封存的令牌拒绝，
   无法联网。
3. `leave` 只有在本安装节点真正退出（限时取得锁）且不会迟到重启（先封存令牌、
   后删派生任务）后才能成功；任何查询/权限/等待/超时错误 fail loud 并保留恢复材料。
4. 旧版安装（固定任务名 `aru-node`）在副作用前 fail loud，PR1 不迁移（PR2 做迁移）。

## 非目标

- 不自动清理旧 `cmd /c` / 手工 PowerShell 安装的孤儿，不改旧进程强杀逻辑。
- 不改 Linux/macOS 行为；不改网关协议、适配器动作、公开 API、发布流程。
- 不引入随机 install ID、PID 登记状态机、任务 XML 授权记录、后台协调进程。
- 旧版自动迁移属于 PR2；#303 在本卡完成后保持开放。

## 三问（分区/删除/约定）

- **分区**：节点准入（cmd/aru `node run`）、任务生命周期编排（node 包
  service_install/service_uninstall，经注入的锁原语）、锁实现（cmd/aru，
  Windows 专属文件）三层。锁实现放 cmd/aru 因为它的三个消费者（run 准入、
  leave 等待、join 注入）都在 CLI 层；node 包只依赖注入接口，Windows 专属
  代码不进 node 包（Linux CI 无法编译测试 windows 标签文件，node 包的服务
  编排测试必须全平台可跑）。
- **删除**：删除固定任务名 `aru-node` 的盲用（install /Create /F、/End、/Run、
  uninstall、locate、doctor 全部改派生名）；删除 install windows 分支的
  无条件 `/End`（停旧挪到 join 写新配置前，由「停旧并证明退出」原语承担）；
  `NodeLogPaths` 已由 #304 导出，本卡沿用。
- **约定**：令牌封存文件名固定 `node.token.leaving`（= `cfg.TokenFile` +
  `.leaving`，TokenFile 自定义路径时跟随）；准入拒绝条件是「封存文件存在即拒」，
  不区分 node.token 是否存在；等待锁的截止时长 `leaveStopDeadline = 30s`
  （真机 PT1M 边界内留两倍余量），测试经注入时钟压缩。

## 选定方案

### 1. 派生任务名 `WindowsNodeTaskName(configPath)`

`aru-node-<sha256(规范化路径)前 16 hex>`。哈希**保留真实大小写**（R3-B：不做整体
`ToLower`）；规范化只是纯字符串归一：`/`→`\`、去重复前导反斜杠（保留 UNC `\\`
前缀）、合并重复分隔符、去尾分隔符。输入必须绝对，含 `.`、`..` 段或扩展路径
直接拒绝；已知向量：

```
C:\Users\alice\AppData\Local\aru\node\node.json → aru-node-caf158252e71ef1d
C:\Users\alice\AppData\Local\other\node\node.json → aru-node-f8388595b73bb238
\\srv\share\aru\node\node.json                  → aru-node-46a9748674569997

同文件的其他拼写（`C:/…`、重复分隔符、尾分隔符）纯字符串归一后得到同一名字；
resolver 把大小写拼写归一真实大小写后再哈希，因此
`c:\users\ALICE\appdata\local\aru\NODE\node.json` 自己是一个身份
（aru-node-363bb83860d3fc55），不会折叠成 alice 的真实拼写。
```

物理别名（8.3 短名、目录联接、不同大小写/分隔符拼写、跨目录文件链接）不在纯
字符串层解析，而由 `ResolveWindowsInstallIdentity`（`node/service_identity*.go`）
用句柄最终路径（`GetFinalPathNameByHandle` + `GetFileInformationByHandle`）解析：
config/exe/目录打开自身，config 不存在时解析父目录再拼基名；只接受已定义前缀
（盘符 `\\?\X:\` 与 `\\?\UNC\`），其他前缀与 API 错误一律
`windows-install-identity-invalid` fail loud；`NumberOfLinks>1` 拒绝。调用方必须
先过 resolver 再派生任务名与取锁，且**解析结果贯穿后续所有步骤**（R4-1：leave 的
字节 1/字节 0/任务归属/清理、join 的 lock/旧材料/发布/写配置、node run 的准入锁与
读配置都用同一个规范 config 身份）。系统 XML 反解出的 config 必须满足原串 ==
规范串（生产 Windows 严格；Linux 仅对宿主绝对路径保留模拟兼容）。安装/卸载/leave/join 在各自任务与本地文件副作用前扫描数据目录已有的 `aru-node-*.task.xml` 非当前身份副本，错误给出副本路径及 XML 记录的 config，不新增状态。locator 从系统任务 XML 反解 config 后重新派生任务名，必须与查询名一致。CLI 对 leave 显式 config、join data-dir、doctor config 先绝对化。

### 1a. 计划任务查询分态（F1）

legacy 固定名、派生任务归属和 Windows locator 共用 `queryWindowsTaskDefinition`：精确执行 `schtasks /Query /TN <name> /XML /HRESULT`。退出码 0 时还要求任务 XML 可解码且根元素为 `Task`；`errors.As` 从 `%w` 包装中提取进程退出码，按 `uint32` 只把 `0x80070002` 与 `0x80070003` 判为 absent；`0x80070005`、其他退出码、无退出码、启动失败及空/坏 XML 均以 `task-query-failed` fail loud。错误文案与 runner argv 不参与分类。

真实 A `result.json` SHA-256=`bc013dec842eb410f3c607dec581007dd2bdf91d0881098f00aa487d337f3453`（present rc=0；根 absent=03；文件夹 absent=02；denied 因 Administrator 不可用未取得）；duola `result.json` SHA-256=`c17788b6d3f5756a4acc7fd5a3e5f57d23ebfb13e786ca53ebe7c6c0d4071526`（present rc=0；根 absent=02；denied=05 且独立确认任务在册）。

### 1b. B1a-R1 启动动作、unchanged 与 doctor

- 系统任务归属解析只接受生成器形状：一个 `Actions Context="Author"`、一个 `Exec`，其下按序只有 `Command` 与 `Arguments`。参数必须精确为 `--headless "<aru>" node run --config "<cfg>" --from-task`；额外 `Exec`/`Actions`、其他参数、`--config=`、`-config`、重复 `--config` 均 fail loud。既有旧 `cmd /c` UTF-16 fixture 保留为负例；产品 producer XML 字节不改。
- rc0 XML 必须只有一个完整 `Task` 根元素，根外只允许空白；多根和根外非空白都属于 `task-query-failed`。根前最多出现一个 XML 声明，两个声明按坏 XML `task-query-failed` 拒绝（R4-4）。
- install 的 `unchanged` 需要系统归属通过，并比较系统与期望动作中规范化后的 `Command`、`ArUPath`、`ConfigPath`，再比较 `Triggers` 与全局 `Settings/Enabled`。任何差异都 `/Create /F` 收敛；不比较调度器可能重排/改编码的整份 XML。系统侧缺 `Triggers`、`Settings/Enabled` 为 `false` 或缺失都属于「与期望不同」→ 更新，不是解析错误（R4-3）。
- join 的真实发布（`publishWindowsNodeTask`）直接消费 `StopAndLock` 在字节 0 内取到的 `WindowsTaskOwnership` 快照：`/F` 与二次 `/End` 共用同一 `Exists`，发布内部不再查询归属（R4-2）；快照与 config 派生身份不一致、或在册快照缺定义字节时 fail loud。公开 `InstallNodeService` 传 nil 快照，仍自行查询。
- sidecar 别名扫描用 `os.ReadDir` 读取字面数据目录，仅按 entry 文件名匹配 `aru-node-*.task.xml`；目录读取错误 fail loud。
- doctor 对显式或定位到的 config 调共享 `VerifyWindowsTaskOwnership`：真实 absent 记 warn；查询/归属失败记 fail；在册后才读 PowerShell `State`。仅 Ready/Running 表示 loaded，Disabled 表示 not loaded，启动错误、空值和未知状态返回 `doctor-task-state-query` fail。

### 2. `node.lock`：单实例与退出证明

- 文件：`<dataDir>/node.lock`（0600）。同一物理文件两个区间：
  - **字节 0**：节点在读配置/令牌与网络之前 `LockFileEx` 独占即时锁。release
    闭包放包级引用防 GC，**不** Unlock/Close；由进程 rundown 内核释放
    （P-EXIT：另一进程 `LockFileEx` 成功时原句柄未必已 signaled，C 用有界等待）。
    句柄不可继承。
  - **字节 1**：join 在 data-dir Abs 后、`node.Join` 前立即取得，持到 Join（含
    install/`/Run`）返回；leave 在 locate 后、ReadNodeConfig 前取得，持到清理结束。
    冲突立即 `node-lifecycle-busy`，不等待。release 错误影响退出码。
- 字节 0 被占：`node-admission-denied`。`--config` 与无 config 但显式 `--data-dir`
  共用「字节 0 → 封存检查」；无 data-dir 的纯临时手工节点不阻断，不在退出证明范围。
- 任务模式取得字节 0 后 `WaitForSingleObject(parent, 0)` 复查，父已退出
  `task-parent-unavailable`；原异步等待继续。
- StopAndLock 仍限时等待字节 0 证明节点退出。`node.lock` 文件保留。
- 查询/加锁的系统调用失败（非占用类错误）与「锁被占」分态：前者 fail loud
  原样上抛，不当作「无节点」。

### 3. 令牌封存准入

- `leave` 在任何副作用前把 `node.token` 改名 `node.token.leaving`（覆盖已有）；
  节点准入在读令牌前检查：封存文件存在 → `node-admission-denied: admission
  token revoked (node.token.leaving present)`，不上线不联网。
- join 不封存：停旧并证明退出后先删旧 `node.token` 再写新配置，迟到实例读
  不到令牌即拒绝（`node-admission-denied: admission token missing`）。
- 重跑：leave 中断后 `node.token` 已封存，重跑读 `.leaving` 的令牌做远端
  吊销后继续；join 遇到残留 `.leaving` fail loud（上次 leave 未完成）。

### 4. leave 顺序（Windows；darwin/linux 路径不变）

1. 定位 config（显式 `--config`，或 locator 按默认数据目录 config 派生任务名
   查询）；固定任务名 `aru-node` 存在 → `legacy-node-install-detected` fail loud
   （副作用前）。
2. 读 config；读令牌（`node.token` 优先，`.leaving` 兜底）。
3. 查派生任务：存在 → 核对动作 `--config` 归属（不匹配 = 他安装，fail loud）。
4. 封存令牌（改名）。两份令牌都缺失且 config 仍在：跳过远端，仍持锁清理，
   最终 rc1 + 控制端补偿提示，不得报成功。
5. 远端吊销（现有顺序与语义不变：UNAUTHORIZED 容忍、网关不可达容忍）。
6. `/End`（任务存在才发）；等待/权限/查询失败 fail loud，材料保留。
7. 限时拿锁；超时 → `node-still-running` fail loud，任务与材料保留。
8. 锁内重查系统归属：在册才 `/Delete`；无论副本是否存在都尝试删除；再删
   `.leaving` 与 config；release（错误上抛）。不删 `node.lock`。rc0 要求
   以上全部成功。卸载失败包装为 `leave-cleanup-failed`。

同目录手工节点（`--config` 手工模式也拿锁）：任务可缺席但锁等不到 →
第 7 步 fail loud，材料保留；其他数据目录手工节点不受影响。

### 5. join 顺序（Windows）

J0 自检与数据目录可写（既有）。随后：

1. **J1 redeem 前**（默认 join 与 `--no-service` 共用，零 HTTP）：Inspect 旧固定名/别名/派生归属；**两处** `.leaving`（旧 config 的 `TokenFile+".leaving"` 与默认写入目的地 `<data-dir>/node.token.leaving`，同路径去重）存在即拒，Stat 的非 NotExist 错误同样 fail loud。默认 join 派生任务缺席时做一次即时锁探针（取得立即 release，释放错误上抛）；占锁说明手工节点。`--no-service`：派生任务在册即拒（先 leave 或去掉 no-service）；锁探针被占也拒；不得自动停/删已有服务。
2. **J2** redeem，然后 collect。
3. **J3** 用同一函数重做 Inspect 与两处 `.leaving`；`--no-service` 再拒新增服务。J3 至 WriteNodeConfig 前的失败包装 `join-pairing-consumed`（配对已消费，处理后需要新邀请）。
4. **J4/J5** 默认 join 调 `StopAndLockWindowsNode`（在册才 `/End`，限时取锁并持有）。`--no-service` 只取锁持有，不 `/End`。
5. **J6** 持字节 0 后再查两处 `.leaving`，删除旧 token（路径始终从旧 config 的 TokenFile 读，显式 `--env-path` 不得跳过）和旧 config。
6. **J7 发布（R3-C）** 持锁发布新定义：`/Create`（仅锁内重查确认原任务在册才 `/F`）并提交 sidecar，**此时不 `/Run`**。
7. **J7b** 若第 4 步重查时原任务在册，再 `/End` 一次，覆盖首次 `/End` 到覆盖定义之间以旧动作拉起的实例。`/Create` 已生效而 sidecar 提交失败时，只要原任务在册仍尽力完成这次 `/End`，两种错误 `errors.Join` 保留。
8. **J8** `WriteNodeConfig`：新凭据在定义与二次 `/End` 之后才落地，旧动作读不到它。
9. **J9** release 字节 0。失败且新配置已写：返回 result+错误，**不 `/Run`**，不误报需要新邀请。
10. **J10** release 成功后显式 `/Run` 一次；失败返回 result+错误并附手工命令。
11. **J11** CLI 释放字节 1（错误 `errors.Join` 上抛）。

- 发布与启动是同一包内拆开的两个函数（`publishWindowsNodeTask` /
  `runWindowsNodeTask`）：join 只调发布；公开 `InstallNodeService` 走
  「发布 + 启动」的正常安装路径。没有公开 NoStart 选项，也没有第三套停止原语。
- 窗口B（`/Create` 到 `/Run` 之间的分钟触发实例）：任务已是新动作，但 config
  在 release 前不存在、release 后被旧锁/新锁拒绝或读到新代，语义与 `/Run`
  实例一致；`/Run` 可能被 IgnoreNew 吞掉，节点最迟一个触发周期上线（影响可用性
  不影响安全）。
- **尚未证明**：二次 `/End` 对「`/Create /F` 覆盖前拉起的旧定义实例」的真实
  调度器效果依赖真机 P-END；本卡只锁代码顺序。
- darwin/linux 不走 J1–J10 的 Windows 原语，行为不变。

### 6. conhost 绝对路径（修复 #304 顾问发现）

任务动作 `Command` 写系统目录绝对 conhost（`ServiceSpec.SystemDir`，缺省
`C:\Windows\System32`，join 在 Windows 上经 GetSystemDirectory 填充，与
父校验同源，#303 独立审查 F4：不再从 `%SystemRoot%` 拼接），与节点
父身份校验比较的路径同源。父校验本身沿用 #304：`os.Getppid` → 受限句柄 →
映像 == 系统目录 conhost、创建时间更早、同会话，否则
`task-parent-unavailable` 拒绝上线。动作是单层 `conhost --headless <aru>
node run --config <cfg> --from-task`：conhost 只出现在 Command，Arguments
直接以 `--headless "<aru>"` 开始——实际 /XML 字节曾解出第二个 conhost
开头（F4 取证），外层会把它当客户命令，由
TestInstallWindowsPersistsHeadlessTask 的 single-conhost-xml 计数与
TestGoldenWindowsTaskXML 字节锁死。

### 7. 定位（locator）与 doctor

- `ServiceLocator` 增加 `WindowsConfigPath`（派生源）：显式 config 场景由
  调用方传入；无显式 config 时按默认数据目录 config 派生。只有真实 absent HRESULT
  才回落默认目录；权限/执行/XML 错误 fail loud。系统定义反解出的 config 必须
  重新派生为同一任务名，否则报身份不匹配。**限制**：自定义 data-dir 安装且无
  `--config` 的 leave/doctor 无法自动发现（不再全局枚举 schtasks），错误信息引导
  补 `--config`；PR2 迁移时再评估枚举。
- doctor 的 Windows 服务检查改用派生名，另把固定名任务存在列为显式 fail 项
  （提示 PR1 不迁移）。

## 已否决方案

- 日志占用退出证明 / Enabled、State、空实例判干净：已证不成立（主脑预取）。
- 按进程名全局强杀：伤及他安装与手工节点。
- 随机 install ID / PID 登记状态机 / 任务 XML 授权记录：卡面禁用。
- join 后按 PID/句柄校验新节点代次：需要任务句柄 API，超出最小方案；
  窗口B 收敛语义已满足轴表。
- join 版封存文件（`.leaving` 复用）：与「准入见封存即拒」冲突，需引入
  例外规则；改为「删旧 token 挡迟到」，无例外。
- locator 全局枚举 `schtasks /Query /FO CSV`：输出编码随系统代码页漂移、
  CSV 解析脆；PR1 用派生名直查 + 显式 --config 兜底。
- PR1 顺带迁移旧安装：与 PR2 拆分是卡面决策。

## 共享资源清单

| 资源 | 写入方 | 读取方 | 守卫（谁挡谁） | 代码位置 |
|---|---|---|---|---|
| `node.lock` | 任何拿锁者（0字节锁区间；文件由首个拿锁者创建 0600） | join/leave 限时持锁、节点准入 | LockFileEx 独占+即时失败；占用→`node-admission-denied`，系统错误→fail loud | `cmd/aru/node_lock_windows.go`、`cmd/aru/node_lock_other.go`；消费：`cmd/aru/main.go`（run 准入与 join LockAcquire）、`node/join.go`/`node/service_uninstall.go`（注入） |
| `node.token` | join `WriteNodeConfig`（node/config_file.go）；leave 只改名不删内容；join 停旧后删旧文件 | 节点准入（读令牌前查封存）、leave（吊销凭据） | leave：`.leaving` 存在即拒准入；join：token 缺失即拒准入 | `cmd/aru/leave.go`（封存）、`cmd/aru/main.go`（准入）、`node/join.go`（删旧） |
| `node.token.leaving` | leave 副作用前改名产生；leave 持锁清理阶段删除 | 节点准入（存在即拒）；leave 重跑读令牌兜底 | 与 node.token 同规则；删除只在持锁后 | `cmd/aru/leave.go`、`cmd/aru/main.go` |
| 派生任务名 `aru-node-<16hex>` | 纯函数，无状态 | install/uninstall/locate/leave/join/doctor/节点（不用） | 归属核验：任务动作 `--config` 必须 == 派生源，否则 fail loud；固定名 `aru-node` 存在 → `legacy-node-install-detected` | `node/service.go`（WindowsNodeTaskName）、各消费点 |
| 任务定义副本 `<taskName>.task.xml`（数据目录） | install 原子写（temp+rename） | uninstall/leave 持锁删除；定位不再读它（读系统侧） | 副本不是系统在册证据，不决定 `/Delete` | `node/service_install.go`、`node/service_uninstall.go` |
| 系统计划任务（注册表侧） | install `/Create`(/F)；leave/uninstall `/Delete`；stop 原语 `/End` | locate/legacy/归属 `schtasks /Query /TN <name> /XML /HRESULT`；doctor | 仅 02/03 为 absent；其他查询错误 fail loud；`/F` 只在归属核验通过后；`/End`/`/Delete` 只对派生名 | `node/service_install.go`、`node/service_uninstall.go`、`node/service_locate.go` |

## 线性格论证

1. 任一时刻同一 config 路径至多一个节点进程持锁：锁独占 + 准入先于一切
   网络/配置读取 ⇒ 双实例不可能（除非进程强杀后内核释放，由下一准入收敛）。
2. leave rc0 ⇒ 探测/`/End`/等锁/锁内重查删除全部成功 ⇒ 封存已生效且系统
   在册任务已 `/Delete`（无副本不是跳过删除的理由）⇒ 任何迟到 `/Run`/分钟
   触发要么无任务可拉、要么实例被封存拒绝 ⇒ 不会产生联网节点（真机矩阵
   1/2 验证，至少 3 轮分钟边界）。系统缺席+有副本只删副本，不算 rc0 漏删任务。
3. join 替换 ⇒ 旧节点退出（锁证明）先于新凭据落盘 ⇒ 旧代读不到新凭据；
   新定义先发布、二次 `/End` 再用、凭据最后写、字节 0 释放后才显式 `/Run`
   ⇒ 覆盖定义前拉起的旧动作实例既无凭据又被 `/End` 覆盖；写新凭据后拉起的
   实例读新凭据 ⇒ 语义新代；最终单实例持锁。
4. 旧形状（固定名任务）在任何副作用前被固定名查询发现 ⇒ fail loud，
   无 `/End`、无 `/Delete`、无材料改动（测试锁定零副作用）。
5. 查询/权限/等待失败与「任务不存在/已退出」严格分态 ⇒ 阴性证明只来自
   阳性证据（拿到锁、确认 WAIT_OBJECT_0），任何一类错误不得当成功。

## 「代码在哪、哪个测试锁死」（最终实现落点）

| 不变式 | 代码 | 锁死测试 |
|---|---|---|
| 任务动作直启+系统目录绝对 conhost（与父校验同源，单层 conhost） | node/service.go WindowsTaskXML/WindowsConhostPath | node/service_install_win_test.go TestGoldenWindowsTaskXML + TestInstallWindowsPersistsHeadlessTask（single-conhost-xml 计数） |
| 派生名绝对路径、已知向量；拒绝相对/`.`/`..`/扩展输入 | node/service.go WindowsNodeTaskName/normalizeWindowsConfigPath | node/service_install_win_test.go TestWindowsNodeTaskNameKnownVectors |
| 计划任务查询分类：errors.As 取退出码，仅 02/03 absent；XML 恰好一个完整 Task 根 | node/service_install.go queryWindowsTaskDefinition；node/service_locate.go validateWindowsTaskXML | node/service_install_test.go TestWindowsTaskQueryHRESULTClassification/TestQueryWindowsTaskDefinitionRequiresValidXMLAndHRESULTArgv |
| 归属解析拒绝多 config/其他启动参数/额外动作 | node/service_locate.go parseWindowsTaskAction/parseWindowsTaskArguments | node/service_install_win_test.go TestVerifyWindowsTaskOwnershipRejectsAmbiguousActions；node/service_locate_test.go TestWindowsTaskLegacyFixtureRejectedForDerivedOwnership |
| unchanged 只在系统与期望 Command/ArUPath/ConfigPath 语义一致时成立 | node/service_install.go installNodeServiceWindows；node/service_locate.go windowsTaskActionEquivalent | node/service_install_win_test.go TestInstallWindowsUnchangedChecksSystemActionSemantics |
| 别名副本按字面目录扫描；目录读取错误 fail loud | node/service_install.go CheckWindowsTaskDefinitionAliases | node/service_install_win_test.go TestCheckWindowsTaskDefinitionAliasesReportsRecordedConfig（`node[1]` 与 ReadDir 错误反例） |
| doctor absent/owned/state 三态明确；PowerShell 启动及未知状态 fail loud | cmd/aru/doctor_service_probe.go doctorProbeService | cmd/aru/doctor_locate_test.go TestDoctorWindowsTaskStateRequiresOwnedTaskAndKnownState；cmd/aru/doctor_test.go Windows absence integration |
| 锁先于读配置/令牌与网络；字节 0 不显式 release（包级引用防 GC） | cmd/aru/main.go runNode（holdNodeAdmissionLock） | cmd/aru/lifecycle_lock_test.go TestRunNodeDoesNotReleaseAdmissionLock |
| join/leave 字节 1 全生命周期互斥，冲突立即 busy | cmd/aru/main.go runJoin；cmd/aru/leave.go | cmd/aru/lifecycle_lock_test.go TestLeavePauseBlocksJoinZeroHTTP / TestJoinCollectHoldsLifecycleLockBlocksLeave |
| raw data-dir 与 config 共用字节 0→封存；任务模式取锁后复查父句柄 | cmd/aru/main.go runNode；cmd/aru/node_task_windows.go | cmd/aru/lifecycle_lock_test.go TestRawDataDirAdmissionLockAndSealZeroHTTP / TestTaskParentRecheckAfterLockRejects |
| 锁被占/令牌封存分态拒绝（node-admission-denied） | cmd/aru/node_lock.go checkTokenSeal/admissionDenial | cmd/aru/node_lock_test.go TestNodeRunAdmissionTokenSeal |
| leave 顺序：Inspect→封存→吊销→StopAndLock→锁内重查 /Delete→副本/.leaving/config→release | cmd/aru/leave.go + node/service_uninstall.go | cmd/aru/leave_test.go TestLeaveWindows*（含 rerun、缺令牌补偿、I7 中断） |
| leave 超时 fail loud 保留材料（leave-cleanup-failed / node-still-running） | node/service_uninstall.go StopAndLockWindowsNode | cmd/aru/leave_test.go lock timeout 子测试 + node/service_uninstall_test.go TestUninstallWindowsLockTimeoutFailsLoudKeepingMaterials |
| 卸载 /Delete 跟锁内系统重查（I5 四组合）；持锁窗口覆盖删除与 Cleanup（I6）；release 错误上抛；linux 卸载 argv 不变 | node/service_uninstall.go InspectWindowsInstall/StopAndLockWindowsNode | node/service_uninstall_test.go TestUninstallWindows* |
| join 前置零 HTTP；collect 后重查；持锁换代 | node/join.go joinWindowsGuard/joinWindowsCommit；StopAndLockWindowsNode | node/node_test.go TestJoinWindowsPreflightZeroHTTP / TestJoinWindowsLockWindowCoversRotation |
| join 代次发布顺序：发布（不 /Run）→ 原在册时二次 /End → 写凭据 → release → /Run；Create 失败不写新 config；二次 End/写/release 失败不 /Run | node/join.go joinWindowsCommit/joinWindowsPublish；node/service_install.go publishWindowsNodeTask/runWindowsNodeTask | node/join_publication_test.go TestJoinWindowsPublicationOrder + 五个失败矩阵测试 + TestPublishWindowsNodeTaskNeverRuns |
| 两处 `.leaving` 在兑换前、collect 后、写前拒绝 | node/join.go joinLeavingSeals/checkJoinLeavingSeals | node/join_publication_test.go TestJoinWindowsPublicationSeals 三子测试；node/node_test.go TestJoinWindowsPreflightZeroHTTP |
| 首装无 /F；他安装任务不覆盖；固定名 fail loud；发布不 /End、不自动 /Run | node/service_install.go publishWindowsNodeTask/installNodeServiceWindows | node/service_install_test.go TestInstallWindowsCreateThenRun + TestInstallWindowsRejectsForeignAndLegacyTasks；node/join_publication_test.go TestPublishWindowsNodeTaskNeverRuns |
| locator 派生名查询+旧形状 fail loud | node/service_locate.go | node/service_locate_test.go（windows task query/absent/failure/legacy 四子测试） |
| doctor 派生身份与 legacy 检查；PowerShell State 白名单与失败可见 | cmd/aru/doctor.go runNodeChecks；cmd/aru/doctor_service_probe.go doctorProbeService | cmd/aru/doctor_locate_test.go TestDoctorWindowsTaskStateRequiresOwnedTaskAndKnownState；cmd/aru/doctor_test.go TestDoctorNodeServiceCheckArgvPerPlatform |
| R3-B 真实安装身份：句柄最终路径归一大小写/别名，拒多硬链接，保留真实大小写哈希；不动点生产 Windows 严格 raw==canon（R3-B-R1；Linux 仅 POSIX 宿主路径保留模拟兼容） | node/service_identity*.go Resolve/RequireFixedPoint；node/service.go 保留大小写规范化 | node/service_identity_test.go（统一拼写/硬链接/不动点/调用计数/触发器/XML尾随/env-path/前缀） |
| unchanged 触发器漂移必须 /Create /F；XML 根外只许空白与前导声明 | node/service_locate.go triggers/validate | node/service_identity_test.go TestInstallWindowsTriggerDriftRepairsWithCreateF + TestWindowsTaskXMLRejectsTrailingComment |
| doctor custom.json 用实际路径派生；Linux 显式 env-path 不被坏旧 config 阻断 | cmd/aru/doctor.go runNodeChecks(cfgPath)；node/join.go EnvPathSet 分支 | cmd/aru/doctor_custom_identity_test.go；node/service_identity_test.go TestLinuxExplicitEnvPathRecovery |
| 父身份校验/退出码 | cmd/aru/node_task_windows.go（移植 #304） | cmd/aru/node_task_test.go（非 Windows 可测部分） |
| 旧 fixture 识别为 legacy（真机录制字节） | testdata/schtasks-query-xml-ascii-utf16decl.bin | node/service_locate_test.go real schtasks fixture 子测试 |
| 真机矩阵 | 隔离 Win10 19044 VM | 仓外证据 /home/zlx/.local/state/aru-303-std-vm/pr1-windows-lifetime/ |

## 验收对照

- Accept-Check 三条命令（git diff --check、窄测试、card_scope_check）。
- E2E-Assertion 与真机矩阵 1–6 见卡面；证据 SHA 绑定最终候选提交。
- 失败可见性：`node-still-running`（leave_test.go）、`task-parent-unavailable`
  （node_task_test.go）、`node-admission-denied`（node_lock_test.go /
  node_task_test.go）。
