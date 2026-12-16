---
name: aru
description: 只在任务必须用到真实设备时使用 aru CLI：设备上的桌面应用、手机或模拟器上的 App、设备上才有的登录态或文件、在真实 Windows/Mac/Linux 上安装并验证程序。能用官方 CLI、API、curl 或本机工具完成时不要用 aru。
---

# aru Agent 使用说明

## 首次部署与人机交接

用户要求配置控制机时，Agent 可以检查主机和仓库、用 `ARU_ROLE=control` 安装 aru、运行 `aru up --install`、用 `aru mcp install` 安装 MCP、运行 `aru doctor --test`，并通过 `aru admin token create` 创建最小权限 Agent 令牌。令牌不得出现在聊天、日志或提交文件中。

Agent 严禁调用 `aru pair`：该命令会等待 stdin 审批，代表必须由人作出的信任决策。不得代替用户运行 `aru join`，也不得替用户点击操作系统信任提示。此时必须停下，明确告诉用户如何批准配对请求、如何携带邀请运行 `aru join`、如何信任 macOS 签名并授予辅助功能/屏幕录制（TCC），以及如何处理 Windows SmartScreen/UAC 和交互桌面提示。不得绕过或自动化这些信任根授权。

用户确认完成后，再继续运行 `aru doctor --test` 和 `aru status`；有权限缺失或设备离线时如实报告，不得宣称验收成功。完整交接与配对后速查见[日常使用](../../docs/usage.zh-CN.md)和[部署指南](../../docs/deploy.zh-CN.md)。

## 先判断要不要用 aru

aru 消耗真实设备和租约，能用更轻的手段就不要用。按从轻到重逐档判断，命中即停：

1. 官方 CLI 或 API：如飞书 `lark-cli`、GitHub `gh`。
2. `curl` 或普通 HTTP 抓取：公开页面和不需要登录的接口。
3. 本机无头浏览器：需要渲染但不需要真实登录态。
4. aru `browser:webbridge:<profile>` 或 `browser:ego:<profile>`：必须用设备上真实的登录态或扩展。申请时 CLI 必须写后端，例如 `--browser webbridge:work` 或 `--browser ego:work#2`，不要猜测后端。
5. aru `desktop:agent-desktop`：目标只有桌面应用、要用 agent-desktop 动作集，或确实没有网页和 API。同一设备若还挂了 `desktop:cua`（cua-driver），二者互斥——同一时刻只有一个持有者能拿到这台设备的桌面。cua 适合后台操作、不抢前台。CLI `--desktop` 只借 `desktop:agent-desktop`；借 cua 用 `--resource desktop:cua`。
6. aru 手机/模拟器资源：必须在 iOS 模拟器、安卓模拟器或 USB 真机上操作 App（打开、读界面、点按、填表、截图）时使用。资源名以 `aru status` 为准，如 `ios-sim`；安卓形如 `android-emu` / `android-phone`。

反例：读公开网页不要申请租约；能用 API 读的飞书文档不要开浏览器；不要为了「看一眼」占桌面租约。申请租约前先确认前几档确实不行，且失败原因具体（例如「接口没有这个字段」「需要设备上的登录态」），不要凭「可能方便」就占用设备。

你通过网关借用真实设备。先确认设备状态，申请租约，在租约内操作，取回证据，最后归还。只调用已授权的设备和资源；不要猜测设备、应用或浏览器 profile 名称。确认要用后，若存在 `~/.config/aru/devices.md`，先读它确定设备和资源名。各资源的动作与参数以 `device_tools` 返回为准（CLI：`aru device tools --device <设备名> --resource <资源>`）；动作或参数不被声明时会被拒绝，报错会提示改用 `device_tools`。

## 连接与查看设备
客户端连接参数可写成 `--gateway`、`--token`，也可通过 `ARU_GATEWAY`、`ARU_TOKEN` 环境变量提供；显式参数优先。独立配置可使用 `config.json` 并将令牌放在 `token_file`；也支持环境变量。令牌由任务提供，勿把令牌写进输出、证据说明或提交的配置文件。
```sh
export ARU_GATEWAY="<网关地址>"
export ARU_TOKEN="<分配给你的令牌>"
aru status
```

`aru status` 查看设备、资源和状态。若资源为 `quarantined`，先看 `reason` 和隔离行里的 `caused by`（触发隔离的租约号与持有者标签，那是历史租约，不是「还有人占着」）：

- 在途调用卡住导致的隔离通常在调用结束后自愈，不要反复申请。
- `restart` 或历史版本遗留的 `expired` 导致的隔离不会自愈；若触发租约是你的（持有者标签对得上），确认桌面干净后执行 `aru lease clear-quarantine --lease "$ARU_LEASE"` 解除，响应里资源从 `pending` 变为恢复可用。
- `revoked`（管理员回收）或触发租约不是你的：把设备名、资源名和原因报告给人。

桌面资源隔离期间整台设备申请不到新租约（桌面与所有资源互斥）；受影响的 Agent 应改用其他设备或等待解除。

`aru version` 输出一行 `aru <version> protocol <ProtocolVersion>`；版本未注入时 `<version>` 为 `dev`。

## 申请、续期、归还
```sh
aru lease acquire --device <设备名> --holder <会话标识> --desktop --ttl 15m
aru lease acquire --device <设备名> --holder <会话标识> --browser webbridge:<profile> --ttl 15m
aru lease acquire --device <设备名> --holder <会话标识> --browser ego:<profile> --ttl 15m
```

`--holder` 必填：填本次会话或派发 ID，排查时用它认领隔离与占用。也可用 `--platform` 或 `--tag` 选择设备；一次申请可带多个资源（如 `--desktop` 与 `--browser webbridge:<profile>`）。`--browser` 必须带后端，不要写裸 profile。`exec` 可单独申请（`--resource exec`），也可与桌面资源同租（`--desktop --resource exec`）。

申请响应的 `lease` 字段是租约句柄（`<租约号>.<随机串>`）。后续所有 `--lease` 参数一律用这个句柄，不要用 `aru status` 里的裸租约号——句柄才能证明持有者身份（续期、解除隔离都靠它）。保留句柄，可设为 `ARU_LEASE`；支持 `--lease` 的命令会读取它。

CLI 没有后台续期：每次工具调用会续期租约。长时间思考、等待或与人确认期间没有工具调用时，主动续期：

```sh
aru lease renew --lease "$ARU_LEASE"
```

默认 TTL 为 15 分钟，租约总寿命上限为 4 小时。结束时必须归还；多资源租约可用 `--resource` 部分归还，全部工作结束后仍要归还剩余资源：

```sh
aru lease release --lease "$ARU_LEASE"
```

## 传文件与运行程序
上传文件会返回文件 ID。工具输入中必须使用 `aru-file:<id>`，不能传设备上的字面路径。租约含多个资源时，上传时用 `--resource` 指明文件归属的资源：

```sh
aru file put <本地文件> --lease "$ARU_LEASE" --resource desktop:agent-desktop
aru file get <文件ID> --out <本地输出文件>
```

需要让上传文件带执行权限时，`file put` 加 `--executable`。

`exec` 将命令及参数作为 argv 传递，不经过 shell。连接参数和租约参数必须放在 `--` 之前；其后才是设备上的命令。令牌需要 `exec` 能力，节点也须允许 `exec`；`exec` 可独立租约，也可与任一桌面类资源同租：

```sh
aru exec --gateway "$ARU_GATEWAY" --token "$ARU_TOKEN" --lease "$ARU_LEASE" -- <程序及参数>
```

Windows 上可用 `cmd /c start "" <程序>` 启动 GUI 程序；该进程可在 `exec` 调用返回后继续运行，直到租约回收。回收会终止租约内仍归属该进程组/Job 的进程；软件安装本身不会自动回滚。

## 不会报错的坑

以下失败没有专门的报错提醒，先记住再开始调用：

- 新建调用的自选 ID 必须符合 `^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$`。持有者可凭租约句柄取消 `RUNNING` 或 `RESULT_UNKNOWN` 调用。成功取消响应中的 `cancel_sent` 表示网关是否写出了取消帧；即使为 `true` 也不证明设备上的动作已停止。
- 取消 `RESULT_UNKNOWN` 调用后，继续查询原调用 ID 以获取最终结果。
- 调用至多一次，aru 不自动重试。断线或收到 `RESULT_UNKNOWN` 不要重发：调用可能已发生，先查结果、设备状态和证据再判断是否重做；重做用新调用 ID。
- cua 动作结果 `effect: unverifiable` 表示上游没能验证动作是否生效，必须回读窗口或字段确认后再继续，不能当成功。
- Windows 上 cua 后台键入（`type_text`）常返回 `effect: unverifiable`，不读回字段确认就继续，可能重复输入。
- WebBridge 多数动作的 schema 为空：空 `properties` 不代表动作无参数，按动作的实际输入要求填写参数，不要从空 schema 推断可省略。`evaluate` 用 `code`，`click` 用 `selector`（`@eN` ref 也放在 `selector`）。
- WebBridge 的 `evaluate` 有单次时限。长任务在页面内启动后台任务，再用短 `evaluate` 轮询状态。超时后接下来几次调用可能返回 `TOOL_UNAVAILABLE`；先等，再查页面状态，不要重发长脚本。
- ego 脚本里等待用 `page.waitForTimeout(n)`，不要 `await new Promise(r => setTimeout(r, n))`：Windows 版 ego 实测它不返回，直至调用超时。
- 手机复用旧租约或旧 snapshot 的 ref 不一定报错：编号在新界面树里恰好存在时会静默绑定到别的元素；每次界面变化后重新 snapshot，ref 只从本租约最新的 snapshot 拿。
- 手机 `type` 是追加不是替换：想改已有内容却用 `type` 会得到叠加文本且不报错；替换用 `fill`。
- 手机 `open` 的 stderr 会带提示文本，属正常成功路径的一部分，不要当失败。

## 操作桌面
先列窗口，用返回的窗口 ID 与 ref 定位目标，不猜应用名：

```sh
aru call --lease "$ARU_LEASE" --resource desktop:agent-desktop --tool list-windows --params '{}'
aru call --lease "$ARU_LEASE" --resource desktop:agent-desktop --tool snapshot --params '{"window-id":"<窗口ID>"}'
aru call --lease "$ARU_LEASE" --resource desktop:agent-desktop --tool click --params '{"ref":"<snapshot返回的ref>"}'
```

### 提权与授权弹窗

- Mac 安装 `.pkg` 用 `sudo -n installer -pkg <pkg> -target /`；失败表示节点未配置免密 sudo，停止并报告给人，不要尝试输入密码。
- Windows 安装 `.msi` 用 `Start-Process -Verb RunAs -Wait`；若卡住或设备变为 `locked`，说明 UAC 未配置静默，停止并报告给人。
- Mac 隐私弹窗只处理本任务触发的提示：用 `desktop:cua` 对 `UserNotificationCenter` 列窗口，再读窗口状态拿逐元素 token（`tree_format: "elements"`），对 label 为「允许」/`Allow` 的按钮执行 `click`。
- 点击结果若为 `effect: unverifiable`，回读确认窗口消失且原命令返回；不要点击无关弹窗。`desktop:agent-desktop` 的窗口列表看不到这类弹窗。

## 操作浏览器
浏览器资源名带后端：WebBridge 为 `browser:webbridge:<profile>`，ego 为 `browser:ego:<profile>`。同一 profile 配了多个槽（`#1` 起）时，任选一个空闲槽，不要在一个任务里占多个槽；调用时 `--resource` 必须是租约实际持有的该资源。归还租约会关闭本租约打开的标签页并结束会话。

### ego 脚本调用

`browser:ego:<profile>` 的动作只有 `run_script`：一次调用内完成多步操作，脚本先用节点注入的空间名建本租约的任务 Space：

```sh
aru call --lease "$ARU_LEASE" --resource "browser:ego:<profile>" --tool run_script --params '{"script":"const space = await taskSpace(aru.space); console.log(\"ready\");"}'
```

必须用 `taskSpace(aru.space)`，写固定空间名会直接报错——多个 Agent 共用同一 ego 实例（profile 配了多个槽）时，固定名会把所有 Agent 带进同一空间。脚本等同在设备本机执行（exec 权限级）。profile 未配多槽时，`run_script` 超时或取消会终止整个 ego 实例，Space 与页面状态不保留，Cookie 可能丢失最近约 30 秒内的写入；配了多槽只终止本次调用进程，正常归还租约保留 Cookie。

## 操作手机/模拟器
手机类资源名不带冒号：iOS 模拟器如 `ios-sim`，安卓模拟器与真机形如 `android-emu`、`android-phone`，以 `aru status` 返回为准。申请没有专门 flag，用 `--resource` 指明资源名：

```sh
aru lease acquire --device <设备名> --resource ios-sim --ttl 15m
```

动作集：`open`（按 bundle id 打开 App）、`snapshot`（读界面元素树，返回 ref）、`get`（读元素文本）、`is`（查元素是否可见，只收 selector 表达式如 `label="添加"`，不收裸 ref）、`press`（点按 ref）、`fill`（向 ref 填文本，替换现有值）、`type`（向焦点元素键入，追加）、`scroll`（方向只有 down，amount 是 0 到 1 的比例）、`back`（应用内返回）、`wait`（毫秒，上限 30000）、`screenshot`。会话与设备由节点按租约注入，传入会被拒绝；各动作的参数以 `device_tools` 返回为准。典型顺序是 open → snapshot → 用返回的 ref press/fill：

```sh
aru call --lease "$ARU_LEASE" --resource ios-sim --tool open --params '{"bundle_id":"com.apple.MobileAddressBook"}'
aru call --lease "$ARU_LEASE" --resource ios-sim --tool snapshot --params '{}'
aru call --lease "$ARU_LEASE" --resource ios-sim --tool press --params '{"ref":"<snapshot返回的ref>"}'
```

ref 只在本租约最新 snapshot 内有效，原样传入；界面变化后旧 ref 会报过期，重新 snapshot 再取。不要写上游文档里带代数的 pin 形式（如 `@e12~s4`），节点会拒绝，只认 snapshot 返回的 `@e<N>`。`screenshot` 结果里的 path 是 ARU 文件 ID，用 `file get` 取回：

```sh
aru file get <文件ID> --out <本地输出文件>
```

## 取证据并结束
被测构建必须带界面上可见且唯一的标识（如构建号）。操作后用截图或快照核对界面显示的标识确实与上传的构建相符；文件上传记录或哈希本身不能证明界面运行的就是该构建。

```sh
aru evidence "$ARU_LEASE" --out <证据目录>
```

证据包包含系统记录和产物；可选 `--commit`、`--notes` 提交 Agent 自报信息。取完证据后归还所有租约资源。

## 错误处理
重新执行任何调用都用新的调用 ID，不要把不同参数复用到旧 ID。

| aru 错误码 | 建议动作 |
|---|---|
| `BUSY` | 资源正被占用；等待或选择已授权的其他设备，不要密集重试。 |
| `DEVICE_UNAVAILABLE` | 检查 `aru status`；资源为 `quarantined` 时按隔离行分类处理：在途调用卡住的自愈；`restart` 或历史版本遗留的 `expired` 且触发租约是你的，确认干净后用 `aru lease clear-quarantine --lease "$ARU_LEASE"` 解除；否则报告设备名、资源名和原因，不要反复申请。 |
| `LEASE_EXPIRED` | 该租约不能继续使用；重新申请租约后再决定是否重做。 |
| `CAPABILITY_DENIED` | 当前令牌没有该动作能力；停止调用，申请具有正确授权的令牌。 |
| `UNAUTHORIZED` | 检查令牌是否正确、是否有权访问目标设备/资源；不要输出令牌。 |
| `INVALID_FILE_REF` / `INVALID_FILE_NAME` | 重新用 `file put` 上传并引用 `aru-file:<id>`；文件名不要包含路径分隔符。 |
| `INVALID_URL` | 改用安全的 `http` 或 `https` 地址；不要尝试回环或链路本地地址。 |
| `CALL_ID_CONFLICT` | 调用 ID 已绑定另一组参数；为新调用生成新的 ID。 |
| `RESULT_UNKNOWN` | 不要直接重发；用 `aru call result --id <调用ID>` 查询，并结合设备状态判断。界面动作（press/fill 等）也可能返回此码：动作可能已派发到设备但结果未确认，先 snapshot 看当前界面再判断。 |
| `STALE` | 动作肯定没执行：引用的元素 ref 已因界面变化失效；重新 snapshot 拿新 ref 后再决定。 |
| `TOOL_UNAVAILABLE` / `PERMISSION_MISSING` | 上游工具或设备权限不可用；停止盲目重试，修复环境或联系设备维护者。 |
| `PARTIAL` | 工具可能已执行但部分产物未送达；先读取返回结果、文件 ID 和证据，再决定如何补取。 |

Windows 窗口截图接近上游 5 秒上限，可能超时。先查调用结果和设备状态；若确认值得再试，一次有判断的重发是合理的，并使用新的调用 ID（同一 ID 会被去重）。其他调用不要自动重试。上表只列 aru 自己定义的错误码；`POLICY_DENIED`、`STALE_REF` 等是上游桌面工具可能返回的代码，不在表中。

## 本地 MCP
在 Agent 宿主的 MCP 配置中，将 aru 作为 **stdio 子进程**启动：`command` 指向 aru 二进制，参数为 `mcp`；通过宿主进程环境提供 `ARU_GATEWAY` 和 `ARU_TOKEN`（也可在 `aru mcp` 后传 `--gateway`、`--token`）。宿主配置文件格式各不相同，敏感令牌由宿主的密钥注入机制提供，不要提交明文令牌。

`lease_acquire` 成功后，后续调用可省略 lease 参数：MCP 进程记住最近一次申请的租约，显式参数优先，全部归还后清除。用 `device_tools` 查看某设备资源支持的动作及每个动作的 `input_schema`。`file_get` 对 5 MB 以内的图片以内联图片返回；其他文件写入 MCP 客户端本机临时文件并返回路径。

每个 MCP 工具调用最多阻塞 45 秒：`lease_acquire` 的排队等待 `wait` 超过 45 秒会被截断为 45 秒，到点未排到则网关返回 `BUSY`；`device_call` 以非阻塞方式发起，45 秒内未完成时返回 `{"call_id","status":"RUNNING"}`，此时用 `call_result`（id=call_id）续查结果，调用本身只发起一次、不要重发。
