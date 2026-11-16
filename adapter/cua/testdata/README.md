# cua-driver 0.41.2 上游形状录制

上游固定版本 `cua-driver-rs-v0.41.2`（GitHub tag，上游提交
`86b5ea2d403017d224bb7a1057f1841668b0a68c`）。形状材料有两批：
`macos-0.41.2/` 与 `windows-0.41.2/` 是真机 `call` 输出录制（已入库，单测与端到端直接回放）；
本文件其余部分记录的 Linux 裸 shell 录制未入库（当时超 diff 预算），
是 R33 声明与参数白名单的 schema 来源；两平台 describe 录制共同约束
白名单（取并集，测试分别比对）。

## Linux 裸 shell 录制（未入库，schema 来源）

- 下载资产：`gh release download cua-driver-rs-v0.41.2 --repo trycua/cua
  --pattern 'cua-driver-rs-0.41.2-linux-x86_64.tar.gz' --pattern 'checksums.txt'`
- 发布包 SHA-256（与官方 checksums.txt 逐字比对一致）：
  `da11b0ad6daff410e0695b403372c801a996239c797464dd3340136da8ae4b86`
- 解压后 CLI 二进制 `cua-driver` SHA-256：
  `cfecbb65595dea1d99832219030924e9777deb885d8468d26fb1b198b6532d4c`
- 捕获命令（`$C` 为解压目录下的 `cua-driver`；输出文件留在录制现场，未入库）：
  - `$C --version > version.txt`
  - `$C --help > help.txt`
  - `$C call --help > call-help.txt`
  - `$C list-tools > list-tools.txt`
  - `$C describe <tool> > describe-<tool>.txt`（10 份：首批 9 个动作 + `end_session`）
- `list-tools.txt` 证实首批 9 个动作与 `end_session` 都在该平台 live 工具
  注册表里；其余条目（browser_*、launch_app、bring_to_front、剪贴板等）
  不在适配器白名单，网关按声明默认拒绝。

## 真实形状要点（已录入声明与白名单）

- `--version` 输出为单行 `cua-driver 0.41.2`；适配器 Health 按输出包含
  配置版本号判定。
- `call` 的用法：`call <tool-name> [<json-args>]`，
  旗标只有 `--screenshot-out-file`（本卡不使用，路径经 JSON 参数
  `screenshot_out_file` 由守护进程侧工具写入）与 `--socket`。
- `describe get_window_state` 的 Linux schema `required` 只有 `["pid"]`
  （window_id 缺省时由守护进程选择目标窗口）。适配器按设计卡要求把
  `pid` 与 `window_id` 都设为必需（比 Linux/Mac schema 更严，见适配器
  注释）。

## macos-0.41.2/（Mac 真机录制，已入库）

主脑在 Mac 真机（cua-driver 0.41.2，`CuaDriver.app` 持有授权，自建
`aru-cua-test.txt` 测试文档）录制；已脱敏：应用名、窗口标题、bundle id、
路径等字符串值统一替换为 `x`，截图文件路径写作占位符。文件名为
`<用例>.out.json` 或 `<用例>.out`（stdout 原文）、`<用例>.err`（stderr 原文）、
`<用例>.rc`（退出码）；另有 `describe_*.out`（10 份动作 schema）、
`call_help.out`、`list_tools.out`、`version.out`、`typed.flag`（探测标记）。
单测与端到端用这些真实字节做假 CLI 的输出，断言实际发出的 argv 与映射后的
错误码；错误映射的形状依据都在这里。

真实 `call` 输出形状要点（已录入适配器错误映射）：

- 动作成功：退出码 0，stdout 为结果 JSON 原样返回（`type_text.out.json`、
  `press_key.out.json`、`list_windows.out.json` 等）。`effect` 为
  `unverifiable` 的动作结果也是成功退出，原样返回，调用方必须再读回确认。
- 参数被拒（`bad_field.out.json`、`set_value.out.json`）与过期元素 token
  （`bad_token.out.json`）：退出码 1，stdout 为
  `{"status":"refused","refusal":{"code","message"},"hint"}`。
  `refusal.code` 为 `invalid_arguments`、`stale_element_token` 时映射
  `BAD_REQUEST`，其他 `refusal.code` 映射 `TOOL_UNAVAILABLE`；返回给调用方的
  错误信息只带 code 和 `hint`，不带 `refusal.message` 原文。
- 窗口定位失败（`no_window.out.json`）：退出码 1，stdout 顶层带 `code`
  （如 `window_id_not_found`）与 `hint`、`next_call`，映射 `NOT_FOUND`。
- 截图路径不可写（`shot_badpath.out`）：退出码 1，stdout 是纯文本不是
  JSON，映射 `TOOL_UNAVAILABLE`，文本不回给调用方。
- 位置 JSON 解析失败（`bad_json.err`）：退出码 2，stderr 有说明，
  stdout 为空，映射 `BAD_REQUEST`。
- `end_session` 成功（`end_session.out.json`）：退出码 0，
  `{"session","active":false}`，幂等。守护进程还有动作未结束时退出码 1，
  stdout 为 `{"code":"session_cleanup_pending","cleanup_complete":false,...}`
  （issue #65 停止语义实测），适配器归还时据此有界重试确认。
- R33 按源码构造的「`effect:"refused"` 且退出码 0」形状未在真机出现，
  对应构造样例已删除；退出码 0 的 `effect:"refused"` 分支保留（拒绝绝不
  当成功），其测试沿用原构造形状。

### 授权缺失形状（#147 证据，2026-11-16 补录）

Mac 真机（cua-driver 0.41.2）在系统设置里撤销 CuaDriver 的辅助功能与
屏幕录制授权后录制；命令经一次性 LaunchAgent 在登录桌面会话执行（SSH 下
`permissions status` 只报 unknown，不入库），bin 取节点 `cua.json`（该
节点未配 socket，argv 不带 `--socket`）。已脱敏：stderr 中的 home 绝对
路径统一替换为 `<home>/`。结论细节与时间线见
`docs/sessions/261116-cua-tcc-revoked/record.md`。

- `permissions_status_granted`：`permissions status`，两项
  `✅ granted`，另有 Direct Capture `previously verified` 历史行，退出码 0。
- `permissions_status_denied`：同命令。Accessibility 行
  `❌ not granted`（实测实时准确）；Screen Recording 行仍 `✅ granted`
  （`Source: driver-daemon`），而之后系统设置截图两项均关——status 有
  轮询窗口期滞后，且守护进程随后消失（撤销与设备重启两因素无法区分），
  退出码仍 0。**不能把 `permissions status` 当屏幕录制授权的可靠探针**。
- `permissions_status_nodaemon`：守护进程消失后 `permissions status` 两行均为
  `❓ unknown` 并提示 daemon 不在，退出码 0；按
  `docs/sessions/261116-cua-tcc-revoked/record.md` 的完整原文转录入库，home 路径
  不在这段输出中。与 SSH 下看到的 unknown 同形，仅凭该输出无法区分
  「未授权」与「读不到」。
- `permissions_status_help`：从官方 Linux x86_64 v0.41.2 发布二进制执行
  `permissions status --help` 的真实 stdout，rc 0。帮助仅列 `--json`，无 `--socket`；
  上游 `cli.rs` 的 `run_permissions_status` 也固定使用默认 socket。Health 仅在
  Darwin 且未配置自定义 socket 时执行权限探测：非 Darwin 没有 TCC，自定义 socket
  则跳过探测以免误查默认 daemon；这两种情况只查版本。
- `version_denied`：`--version` 与授权无关，输出与授权时相同（单行
  `cua-driver 0.41.2`，退出码 0），所以不能单独证明 Darwin 默认 socket 上的授权状态。
- `list_windows_denied` / `end_session_denied`：守护进程消失后 `call`
  动作 stdout 为空，stderr 两行 `Cua Driver daemon is not running on
  <home>/…`（含 serve 启动提示），退出码 1。**不是** #147 现场的
  exit 75：守护进程存活但 TCC 被拒的形状随进程消失不可复现，未录到。

## windows-0.41.2/（Windows 真机录制，已入库）

主脑在 Windows 真机（cua-driver 0.41.2 windows-x86_64，守护进程在交互
会话）录制，命名与 Mac 录制一致；已脱敏。窗口标题保留测试文档名
（`aru-cua-rec.txt`，主脑为录制自建），与 Mac 录制保留
`aru-cua-test.txt` 同一做法；其余字符串值替换为 `x`。仓库根
`.gitignore` 的 `*.out` 对 `**/testdata/**/*.out` 有例外，录制文件直接
`git add` 即可。

Windows 与 Mac 的 `call` 失败形状差异（错误映射的依据）：

- 窗口定位失败（`no_window.out`）：退出码 1，stdout 是纯文本，以
  `No window with window_id ` 开头（Mac 是顶层 `code` 的 JSON）。映射
  `NOT_FOUND`，归一化代号 `window_not_found`，文本不回给调用方。
- `set_value` 目标不支持 ValuePattern（`set_value.out`）：退出码 1，
  stdout 纯文本，含 `does not implement ValuePattern`（Mac 同名用例是
  参数被拒的 refused JSON）。调用方选错元素，映射 `BAD_REQUEST`，
  归一化代号 `pattern_unsupported`，文本不回给调用方。
- 截图路径不可写（`shot_badpath.out.json`）：退出码 1，stdout 是
  refusal JSON，`refusal.code = protected_resource_scope_invalid`
  （Mac 是纯文本）。按「其他 refusal → TOOL_UNAVAILABLE」处理。
- `bad_token`（`stale_element_token`）、`bad_field`（`invalid_arguments`）、
  `bad_json`（退出码 2）与 Mac 一致。
- 成功结果平台差异原样透传不改写：`list_windows.out.json` 带
  `_legacy_windows` 字段；`type_text.out.json` 的 `effect` 为
  `unverifiable`、`route` 为 `synthetic_events`；`press_key.out.json`
  带 `escalation`。
