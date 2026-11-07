# cua-driver 0.41.2 上游形状录制

上游固定版本 `cua-driver-rs-v0.41.2`（GitHub tag，上游提交
`86b5ea2d403017d224bb7a1057f1841668b0a68c`）。本目录的录制在无桌面、无守护
进程的 Linux x86_64 裸 shell 上取得，是真实 CLI 的原始 stdout/stderr。

## 捕获方式

- 下载资产：`gh release download cua-driver-rs-v0.41.2 --repo trycua/cua
  --pattern 'cua-driver-rs-0.41.2-linux-x86_64.tar.gz' --pattern 'checksums.txt'`
- 发布包 SHA-256（与官方 checksums.txt 逐字比对一致）：
  `da11b0ad6daff410e0695b403372c801a996239c797464dd3340136da8ae4b86`
- 解压后 CLI 二进制 `cua-driver` SHA-256：
  `cfecbb65595dea1d99832219030924e9777deb885d8468d26fb1b198b6532d4c`
- 捕获命令（`$C` 为解压目录下的 `cua-driver`）：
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
  配置版本号判定（testdata/version.txt）。
- `call` 的用法（testdata/call-help.txt）：`call <tool-name> [<json-args>]`，
  旗标只有 `--screenshot-out-file`（本卡不使用，路径经 JSON 参数
  `screenshot_out_file` 由守护进程侧工具写入）与 `--socket`。
- `describe get_window_state` 的 Linux schema `required` 只有 `["pid"]`
  （window_id 缺省时由守护进程选择目标窗口）。适配器当前按设计卡要求
  把 `pid` 与 `window_id` 都设为必需（比 Linux schema 更严，见适配器
  注释）；Mac/Windows 真机录制后由主脑决定是否对齐。

## `call` 的成功与错误输出形状（按上游源码构造，待真机录制替换）

以下样本未经真机执行，依据固定提交的 CLI 投影逻辑与守护进程响应契约
构造（调研报告 1.2/1.5 节；上游 `libs/cua-driver/rust/crates/cua-driver/src/cli.rs`
的 `call` 投影：有 `structuredContent` 时 stdout 打印其 pretty JSON）：

- 动作成功（共享 ActionResult，`click` 等）：
  `{"effect":"confirmed","route":"accessibility","delivery":{"mode":"background","delivered_count":1}}`
- 动作被拒（`effect:"refused"`，退出码仍可为 0）：
  `{"effect":"refused","route":"accessibility","error":{"code":"background_unavailable","hint":"..."}}`
- 观察类成功（`list_windows`）：
  `{"windows":[{"window_id":1,"pid":844,"app_name":"...","title":"...","bounds":{"x":0,"y":0,"width":100,"height":100},"is_on_screen":true,"z_index":null}]}`
- 守护进程未启动 / 连接失败：stderr 诊断，退出码 1。
- 位置 JSON 解析失败：stderr 含 received 提示，退出码 2。

主脑在 Mac 真机装好 CuaDriver.app 后录制真实 `call` stdout/stderr/exit
与截图文件字节，替换本节并校准适配器的错误映射。
