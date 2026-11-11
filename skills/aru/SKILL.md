---
name: aru
description: 只在任务必须用到真实设备时使用 aru CLI：设备上的桌面应用、设备上才有的登录态或文件、在真实 Windows/Mac/Linux 上安装并验证程序。能用官方 CLI、API、curl 或本机工具完成时不要用 aru。
---

# aru Agent 使用说明

## 先判断要不要用 aru

aru 消耗真实设备和租约，能用更轻的手段就不要用。按从轻到重逐档判断，命中即停：

1. 官方 CLI 或 API：如飞书 `lark-cli`、GitHub `gh`。
2. `curl` 或普通 HTTP 抓取：公开页面和不需要登录的接口。
3. 本机无头浏览器：需要渲染但不需要真实登录态。
4. aru `browser:webbridge:<profile>` 或 `browser:ego:<profile>`：必须用设备上真实的登录态或扩展。申请时 CLI 必须写后端，例如 `--browser webbridge:work` 或 `--browser ego:work#2`，不要猜测后端。
5. aru `desktop:agent-desktop`：目标只有桌面应用、要用 agent-desktop 动作集（`list-windows` / `snapshot` / `set-value` 等），或确实没有网页和 API。同一设备若还挂了 `desktop:cua`（cua-driver），二者互斥——同一时刻只有一个持有者能拿到这台设备的桌面。cua 适合后台操作、不抢前台；要原有动作集时用 `desktop:agent-desktop`。CLI `--desktop` 只借 `desktop:agent-desktop`；借 cua 用 `--resource desktop:cua`。

反例：读公开网页不要申请租约；能用 API 读的飞书文档不要开浏览器；不要为了「看一眼」占桌面租约。申请租约前先确认前几档确实不行，且失败原因具体（例如「接口没有这个字段」「需要设备上的登录态」），不要凭「可能方便」就占用设备。

你通过网关借用真实设备。先确认设备状态，申请租约，在租约内操作，取回证据，最后归还。只调用已授权的设备和资源；不要猜测设备、应用或浏览器 profile 名称。确认要用后，若存在 `~/.config/aru/devices.md`，先读它确定设备和资源名。

## 连接与查看设备
客户端连接参数可写成 `--gateway`、`--token`，也可通过 `ARU_GATEWAY`、`ARU_TOKEN` 环境变量提供；显式参数优先。令牌由任务提供，勿把令牌写进输出、证据说明或提交的配置文件。
```sh
export ARU_GATEWAY="<网关地址>"
export ARU_TOKEN="<分配给你的令牌>"
aru status
```

`aru status` 查看设备、资源和状态。设备不可用时不要反复申请抢占；先按错误处理章节判断下一步。

`aru version` 输出一行 `aru <version> protocol <ProtocolVersion>`；版本未注入时 `<version>` 为 `dev`。

## 申请、续期、归还
```sh
aru lease acquire --device <设备名> --desktop --ttl 15m
aru lease acquire --device <设备名> --browser webbridge:<profile> --ttl 15m
aru lease acquire --device <设备名> --browser ego:<profile> --ttl 15m
```

也可用 `--platform` 或 `--tag` 选择设备；一次申请可带多个资源（如 `--desktop` 与 `--browser webbridge:<profile>`）。`--browser` 必须带后端，不要写裸 profile。保留返回的租约 ID，可设为 `ARU_LEASE`；支持 `--lease` 的命令会读取它。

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

需要让上传文件带执行权限时，`file put` 加 `--executable`。`file get` 的 ID 是工具结果或文件上传响应里的文件 ID。

`exec` 将命令及参数作为 argv 传递，不经过 shell。连接参数和租约参数必须放在 `--` 之前；其后才是设备上的命令。令牌需要 `exec` 能力，节点也须允许 `exec`，且此租约必须同时持有任一桌面类资源（`desktop:agent-desktop` 或 `desktop:cua`）：

```sh
aru exec --gateway "$ARU_GATEWAY" --token "$ARU_TOKEN" --lease "$ARU_LEASE" -- <程序及参数>
```

Windows 上可用 `cmd /c start "" <程序>` 启动 GUI 程序；该进程可在 `exec` 调用返回后继续运行，直到租约回收。回收会终止租约内仍归属该进程组/Job 的进程；软件安装本身不会自动回滚。`stdio_truncated=true` 表示输出不完整（主进程已退出但管道未读到 EOF 被强收）；`exit_code` 仍是进程退出码。

## 操作桌面
先列窗口，使用返回的窗口 ID 和实际窗口信息定位目标；不要猜品牌名。`--app` 必须使用系统返回的应用显示名。优先使用窗口列表给出的精确窗口标识；若上游明确提供窗口标题或 bundle ID，使用原值，不自行推测。

```sh
aru call --lease "$ARU_LEASE" --resource desktop:agent-desktop --tool list-windows --params '{}'
aru call --lease "$ARU_LEASE" --resource desktop:agent-desktop --tool snapshot --params '{"window-id":"<窗口ID>"}'
```

`snapshot` 返回的元素 `ref`（例如 `@snapshot:e1`）用于后续元素操作；原样传入当前租约快照中的 ref，不要编造或复用旧租约的 ref：

```sh
aru call --lease "$ARU_LEASE" --resource desktop:agent-desktop --tool click --params '{"ref":"<snapshot返回的ref>"}'
```

桌面适配器声明的动作有 `list-windows`、`list-displays`、`list-apps`、`snapshot`、`screenshot`、`set-value`、`get`、`press`、`type`、`clear`、`click`。例如 `get`/`clear`/`click`/`type`/`set-value` 使用 snapshot 的 `ref`；`press` 接收按键字符串。动作及参数以实际工具声明为准。

默认无头模式不抢前台。`headed: true` 可用于 `click`、`press`、`type`、`set-value`，但会抢占前台，可能打断用户。Mac 实测中无头 `click` 可能被上游以 `POLICY_DENIED` 拒绝，`press` 不稳定；需要交互焦点时才考虑 `headed`。这些是上游桌面工具的行为，不是 aru 协议错误码。

### 使用 desktop:cua（cua-driver）

`aru device tools --resource desktop:cua` 返回 `adapter` 为 `cua` 时，动作是 snake_case：`list_apps`、`list_windows`、`get_window_state`、`click`、`type_text`、`set_value`、`press_key`、`hotkey`、`scroll`；窗口目标用 `pid`+`window_id` 或 `element_token`，以动作声明的 schema 为准。Mac 与 Windows 真机实测要点：

- `get_window_state` 默认返回 markdown 树（`tree_markdown`），元素 token 是 `<snapshot_id>:<行号>`（如 `s00000002a:11`）；要结构化 `elements` 数组和逐元素的 `element_token`，传 `tree_format: "elements"`。
- 截图由节点落盘，结果里的 `screenshot_file_path` 是文件 ID，用 `aru file get` 取回。
- 动作结果 `effect` 为 `unverifiable` 时上游没能验证动作是否生效，必须再读窗口确认后再继续，不能当成功。
- 后台对非焦点窗口发组合键（`hotkey`）会被拒绝（`effect: "refused"` 并建议改前台）。不要自动把目标窗口切到前台：那会打断设备当前使用者；需要前台时先与任务发起方确认。
- `type_text` 把文本插在光标处，不是追加到末尾。Windows 真机实测：后台键入常返回 `effect: "unverifiable"`（`route: "synthetic_events"`），必须读回字段确认后再继续，否则可能重复输入。
- 参数按平台不同（Mac 的 `set_value` 不接受 `delivery_mode`；`get_window_state` 的 `screenshot_format`/`screenshot_quality` 仅 Mac schema 有）；上游拒绝未知参数返回 `BAD_REQUEST`，按返回的 `hint` 修正参数后用新调用 ID 重发。

### 提权与授权弹窗

- Mac 安装 `.pkg` 用 `sudo -n installer -pkg <pkg> -target /`；失败表示节点未配置免密 sudo，停止并报告给人，不要尝试输入密码。
- Windows 安装 `.msi` 用 `Start-Process -Verb RunAs -Wait`；若卡住或设备变为 `locked`，说明 UAC 未配置静默，停止并报告给人。
- Mac 隐私弹窗只处理本任务触发的提示：用 `desktop:cua` 对 `UserNotificationCenter` 的 PID 调 `list_windows`，再以 `tree_format: "elements"` 调 `get_window_state`；对 label 为「允许」/`Allow` 的 `AXButton` 执行 `click`。
- `click` 结果若为 `effect: unverifiable`，回读确认窗口消失且原命令返回；不要点击无关弹窗。`desktop:agent-desktop` 的 `list-windows` 看不到这类弹窗。

## 操作浏览器
浏览器资源名带后端：WebBridge 为 `browser:webbridge:<profile>`，ego 为 `browser:ego:<profile>`。同一 profile 配了多个槽（`#1` 起）时，任选一个空闲槽，不要在一个任务里占多个槽。用 `device_call`/`aru call` 时，`--resource` 必须是租约实际持有的该资源。适配器声明的常用动作包括 `navigate`、`click`、`fill`、`send_keys`、`snapshot`、`read_page`、`find`、`list_tabs`、`screenshot`、`upload`。

`navigate` 只接受 `http`、`https`；回环和链路本地地址也会被拒绝。`upload` 的 `files` 是字符串数组，数组元素使用文件引用：

```sh
aru file put <本地文件> --lease "$ARU_LEASE" --resource "browser:webbridge:<profile>"
aru call --lease "$ARU_LEASE" --resource "browser:webbridge:<profile>" --tool upload --params '{"files":["aru-file:<id>"]}'
```

### ego 脚本调用

先用 `device_tools` 查看租约设备和浏览器资源的工具（CLI 可用 `aru device tools --device <设备名> --resource "browser:ego:<profile>"`）。返回的 `adapter` 为 `ego` 时，只提供 `run_script`；它要求 Agent 令牌和节点都允许 `exec`。一次 `run_script` 调用中完成多步操作，脚本先用节点注入的 `aru.space` 建立本租约的任务 Space：

```sh
aru call --lease "$ARU_LEASE" --resource "browser:ego:<profile>" --tool run_script --params '{"script":"const space = await taskSpace(aru.space); console.log(\"ready\");"}'
```

不要用固定空间名（如 `taskSpace("my-task")`）：多个 Agent 共用同一 ego 实例（profile 配了多个槽）时，固定名会把所有 Agent 带进同一个空间；`aru.space` 是节点为本租约分配的空间名。

按 ego 提供的 API 在 Space 中完成浏览器步骤。需要等待时用 `page.waitForTimeout(n)`，不要在脚本中使用 `await new Promise(r => setTimeout(r, n))`：Windows 版 ego 0.6.2.7 实测它不会返回，直至调用超时；Mac 版 0.6.2.9 正常。

上传文件时，`run_script` 的 `files` 数组使用 `aru-file:<id>` 引用；脚本中的 `aru.files` 是这些上传文件在设备本机上的路径。需要返回文件时，把参数设为 `"output": null`，并在脚本中将产物写入 `aru.output`；调用结果的 `output` 用 MCP `aru.file_get` 或 CLI `aru file get` 取回。脚本输出可能出现在 `stderr` 或 `stdout`，两边都要查看。

`run_script` 超时或取消的行为分两种：profile 未配多槽（`slots` 缺省）时终止整个 ego 实例，下一次调用会重新启动实例，之前的 Space 和页面状态不保留，Cookie 可能丢失最近约 30 秒内的写入；profile 配了多个槽时只终止本次客户端进程，实例和其他槽不受影响，本租约的空间在归还租约时结束。正常归还租约会保留 Cookie。脚本等同在设备本机执行，权限级别为 `exec`；只对可信 Agent 开放。

## 取证据并结束
被测构建必须带界面上可见且唯一的标识（如构建号）。操作后用截图或快照核对界面显示的标识确实与上传的构建相符；文件上传记录或哈希本身不能证明界面运行的就是该构建。

```sh
aru evidence "$ARU_LEASE" --out <证据目录>
```

证据包包含系统记录和产物；可选 `--commit`、`--notes` 提交 Agent 自报信息。取完证据后归还所有租约资源。

## 错误处理
调用至多一次，aru 不自动重试。没有收到成功响应不等于调用没有发生；先查询调用结果、设备状态和证据，再由你判断是否重新执行。若重新执行，使用新的调用 ID，不要把不同参数复用到旧 ID。

| aru 错误码 | 建议动作 |
|---|---|
| `BUSY` | 资源正被占用；等待或选择已授权的其他设备，不要密集重试。 |
| `DEVICE_UNAVAILABLE` | 检查 `aru status`；设备离线、禁用或资源隔离时不要反复硬抢，等待恢复或归还租约。 |
| `LEASE_EXPIRED` | 该租约不能继续使用；重新申请租约后再决定是否重做。 |
| `CAPABILITY_DENIED` | 当前令牌没有该动作能力；停止调用，申请具有正确授权的令牌。 |
| `UNAUTHORIZED` | 检查令牌是否正确、是否有权访问目标设备/资源；不要输出令牌。 |
| `INVALID_FILE_REF` / `INVALID_FILE_NAME` | 重新用 `file put` 上传并引用 `aru-file:<id>`；文件名不要包含路径分隔符。 |
| `INVALID_URL` | 改用安全的 `http` 或 `https` 地址；不要尝试回环或链路本地地址。 |
| `CALL_ID_CONFLICT` | 调用 ID 已绑定另一组参数；为新调用生成新的 ID。 |
| `RESULT_UNKNOWN` | 不要直接重发；用 `aru call result --id <调用ID>` 查询，并结合设备状态判断。 |
| `TOOL_UNAVAILABLE` / `PERMISSION_MISSING` | 上游工具或设备权限不可用；停止盲目重试，修复环境或联系设备维护者。 |
| `PARTIAL` | 工具可能已执行但部分产物未送达；先读取返回结果、文件 ID 和证据，再决定如何补取。 |

Windows 窗口截图接近上游 5 秒上限，可能超时。先查调用结果和设备状态；若确认值得再试，一次有判断的重发是合理的，并使用新的调用 ID（同一 ID 会被去重）。其他调用不要自动重试。错误码只列 aru 在 `proto/errors.go` 中定义的码；例如 `POLICY_DENIED`、`STALE_REF` 是上游桌面工具可能返回的代码。

## 本地 MCP
在 Agent 宿主的 MCP 配置中，将 aru 作为 **stdio 子进程**启动：`command` 指向 aru 二进制，参数为 `mcp`；通过宿主进程环境提供 `ARU_GATEWAY` 和 `ARU_TOKEN`（也可在 `aru mcp` 后传 `--gateway`、`--token`）。宿主配置文件格式各不相同，敏感令牌由宿主的密钥注入机制提供，不要提交明文令牌。

当前主干二进制的 `tools/list` 实际提供：`device_call`、`call_result`、`evidence_export`、`device_exec`、`call_cancel`、`file_put`、`file_get`、`lease_acquire`、`lease_renew`、`lease_extend`、`lease_release`、`device_status`、`device_tools`。`device_call` 的 `params` 是对象，`device_exec` 的 `argv` 是字符串数组。

`file_put`、`file_get`、`evidence_export` 均可用。`file_get` 对 5 MB（5 MiB）以内的图片以内联图片返回；其他文件写入 MCP 客户端本机临时文件并返回路径。

用 `device_tools` 查看某设备资源支持的动作及每个动作的 `input_schema`（InputSchema）。MCP 参数为 `device`、`resource`；CLI 命令名和参数按 `client/ops_tools.go` 为 `aru device tools --device <设备名> --resource <资源>`。WebBridge 多数动作未声明字段，空 `properties` 不代表动作无参数；结合该动作的实际输入要求填写参数，不要从空 schema 推断可省略。
