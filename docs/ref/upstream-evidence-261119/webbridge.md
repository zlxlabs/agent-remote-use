# WebBridge 取证（只有 macOS arm64 节点 1 配置了 WebBridge）

## 配置与版本

- profile：`chrome`，4 个槽位，端口 10088，`args = ["run","--addr","127.0.0.1:{port}"]`，健康检查路径 `/status`。
- 守护进程（上游 kimi-webbridge）版本：`v2.0.32`（`/status` 的 `version`）；上游提示可更新到 `v2.0.39`。
- 浏览器扩展版本：`2.0.22`（`/status` 的 `extension_version`，`extension_connected: true`）。
- 上游二进制没有 `--version` 子命令；只有 `status`、`start`、`stop` 等子命令，没有动作列表或 schema 端点。对守护进程做 `GET /tools`、`/schema`、`/actions`、`/help`、`/openapi.json`、`/commands` 均返回 404。因此动作参数形状只能从调用响应取得。

## 实际监听（TCP LISTEN，只分类）

| 进程 | 类别 | 端口 |
|---|---|---|
| 节点拉起的 WebBridge 守护进程（节点的子进程） | 回环 | 10088 |

命令行带 `--addr 127.0.0.1:10088`，与 `lsof` 观察一致，无非回环监听。同机另有两个不属于本节点的 kimi-webbridge 守护进程（回环 10086、10087），不在节点管辖内，未触碰。

## 动作参数形状（真实上游录制）

录制文件：`webbridge-recording.json`。方法：申请 `browser:webbridge:chrome#1` 租约，经 `aru call` 调用；先不开标签页调用，再 `navigate` 打开一个公共示例页（只开本租约自己的新标签页，不碰用户标签页），之后用空参数或不完整参数让上游返回缺参错误，从错误文案读必填字段；没有执行任何有副作用的动作（未点击、未填写、未发键、未截图、未导出 PDF），租约归还时该标签页关闭。录制里不含页面文本与标签页 id，只留响应形状。

| 动作 | 上游实测参数 | 来源 |
|---|---|---|
| `navigate` | `url`（字符串，必填）、`newTab`（布尔，实测传 true 成功）。返回 `success`、`tabId`、`url` | 成功响应 |
| `list_tabs` | 无参。返回 `success`、`tabs[]`（每项含 `active`、`borrowed`、`groupTitle`、`tabId`、`title`、`url`） | 成功响应 |
| `find_tab` | `url`（必填）：`find_tab: url is required` | 缺参错误 |
| `click` | `selector`（必填，"CSS selector or @e ref"）；元素不存在报 `element not found: <selector>` | 缺参错误、元素缺失错误 |
| `fill` | `selector`（必填，同上）、`value`（必填） | 逐步缺参错误 |
| `send_keys` | `keys`（必填，字符串，例 `"Enter"`、`"Mod+A"`、`"Shift+Tab"`、`"Enter Escape"`） | 缺参错误 |
| `snapshot` | 无必填；未知参数被忽略（传 `bogus_param` 仍成功）。返回 `title`、`tree[]`（`name`、`role`）、`url` | 成功响应 |
| `read_page` | 无必填。返回 `chars`、`complete`、`screens`、`text`、`totalChars` | 成功响应 |
| `find` | `query`（必填）。返回 `matches[]`、`query`、`title`、`totalMatches`、`url` | 缺参错误、成功响应 |
| `wait` | 至少一个条件：`text`（出现）、`text_gone`（消失）、`selector`（可见）、`frame`（内嵌文档出现）；超时字段名是 `timeout_ms`（响应文案 "retry with a longer timeout_ms"，默认约 10000ms，传 `timeout` 无效）。超时返回 `ok:false`、`timedOut:true`、`waitedMs`、`note`，调用本身仍是成功状态 | 缺参错误、超时响应 |
| `evaluate` | `code`（必填，字符串）。返回 `type`、`value`（`1+1` 得 `number`/2） | 缺参错误、成功响应 |
| `upload` | 本次未探测（会改页面状态）；已有声明依据 `selector`、`files` | 未取证 |
| `screenshot`、`save_as_pdf` | 本次未探测（卡面不截图；两者会写文件） | 未取证 |
| `close_session` | 本次未探测；归还租约时由节点自动执行 | 未取证 |

没有标签页时，除 `list_tabs`、`find_tab`、`navigate` 外的动作返回 HTTP 502（节点包成 `INTERNAL: WebBridge HTTP status 502`），上游文案提示先 `navigate` 或 `find_tab`。

## 对后续补 `decl.go` properties 的含义

可直接补的属性（均有真实响应依据）：`find_tab.url`、`click.selector`、`fill.selector/value`、`send_keys.keys`、`find.query`、`evaluate.code`、`wait.{text,text_gone,selector,frame,timeout_ms}`。`click`、`fill`、`wait` 在上游可能还有其他可选字段（本次只读取证不会触发），补 schema 时应保持 `additionalProperties: true` 并把必填限制在已证实的字段上。
