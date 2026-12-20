package decl

import "github.com/zlxlabs/agent-remote-use/proto"

// Declaration uses a resource template; the gateway matches
// browser:webbridge:<profile> against this shared action contract.
func webInputSchema(properties map[string]any, required []string) map[string]any {
	return proto.ObjectSchema(properties, required, true)
}

func emptyInputSchema() map[string]any { return webInputSchema(map[string]any{}, nil) }

// webSessionNote 是各动作共有的 ARU 差异：会话与动作名由节点按租约填写，
// 其余字段 ARU 不校验、原样透传上游。
const webSessionNote = "session 与 action 由节点按租约填写、传入被拒；ARU 不校验其余字段，参数原样透传上游。"

var Declaration = proto.AdapterDecl{
	Name: "webbridge", Resource: "browser:webbridge:*",
	Actions: []proto.ActionDecl{
		{Name: "navigate", Capability: "ui", InputSchema: webInputSchema(map[string]any{
			"url":    map[string]any{"type": "string", "description": "URL to open."},
			"newTab": map[string]any{"type": "boolean", "description": "Open the URL in a new tab."},
		}, []string{"url"}), AuditPlainFields: []string{"url"},
			Description: "打开 URL；可用 newTab 指定是否在新标签页打开。ARU 差异：" + webSessionNote + " url 只接受 http/https，拒绝回环与链路本地地址（INVALID_URL）。"},
		{Name: "click", Capability: "ui", InputSchema: webInputSchema(map[string]any{
			"selector": map[string]any{"type": "string", "description": "CSS selector or @e ref"},
		}, []string{"selector"}),
			Description: "点击页面元素；selector 必填（CSS selector or @e ref）。ARU 差异：" + webSessionNote},
		{Name: "fill", Capability: "ui", InputSchema: webInputSchema(map[string]any{
			"selector": map[string]any{"type": "string", "description": "CSS selector or @e ref"},
			"value":    map[string]any{"type": "string", "description": "Value to fill."},
		}, []string{"selector", "value"}),
			Description: "填充表单元素；selector（CSS selector or @e ref）与 value 均必填。ARU 差异：" + webSessionNote},
		{Name: "send_keys", Capability: "ui", InputSchema: webInputSchema(map[string]any{
			"keys": map[string]any{"type": "string", "description": `Keys to send, e.g. "Enter" or "Mod+A" or "Shift+Tab" or "Enter Escape".`},
		}, []string{"keys"}),
			Description: "向页面发送按键；keys 必填字符串，例如 Enter、Mod+A、Shift+Tab 或 Enter Escape。ARU 差异：" + webSessionNote},
		{Name: "snapshot", Capability: "ui", InputSchema: emptyInputSchema(),
			Description: "截取页面可访问性树，返回带元素标识的结构；录制中无需参数。ARU 差异：" + webSessionNote},
		{Name: "read_page", Capability: "ui", InputSchema: emptyInputSchema(),
			Description: "读取页面内容；录制中无需参数。ARU 差异：" + webSessionNote},
		{Name: "find", Capability: "ui", InputSchema: webInputSchema(map[string]any{
			"query": map[string]any{"type": "string", "description": "Text to search for on the page."},
		}, []string{"query"}),
			Description: "在页面中查找元素；query 必填。ARU 差异：" + webSessionNote},
		{Name: "find_tab", Capability: "ui", InputSchema: webInputSchema(map[string]any{
			"url": map[string]any{"type": "string", "description": "URL to find."},
		}, []string{"url"}),
			Description: "按 URL 查找标签页；url 必填。ARU 差异：" + webSessionNote},
		{Name: "list_tabs", Capability: "ui", InputSchema: emptyInputSchema(),
			Description: "列出本租约会话打开的标签页；录制中无需参数。ARU 差异：" + webSessionNote},
		{Name: "activate_tab", Capability: "ui", InputSchema: webInputSchema(map[string]any{
			"tabId": map[string]any{"type": "integer"},
		}, nil),
			Description: "将本租约打开的标签页切到前台，使 document.visibilityState 变为 visible；仅限本租约标签页，无法接管其他会话或用户既有标签页。ARU 差异：" + webSessionNote},
		{Name: "screenshot", Capability: "ui", InputSchema: emptyInputSchema(), FileFields: proto.FileFieldDecl{Output: []string{"path"}},
			Description: "截取页面截图。ARU 差异：" + webSessionNote + " 结果里的 path 是 ARU 文件 ID（节点写入租约目录后换成 ID），用 aru file get 取回；其余参数见上游 WebBridge 文档。"},
		{Name: "save_as_pdf", Capability: "ui", InputSchema: emptyInputSchema(), FileFields: proto.FileFieldDecl{Output: []string{"path"}},
			Description: "把页面保存为 PDF。ARU 差异：" + webSessionNote + " 结果里的 path 是 ARU 文件 ID，用 aru file get 取回；其余参数见上游 WebBridge 文档。"},
		{
			// selector 与 files 的形状依据：internal/testfake/webbridge/webbridge.go 的 upload
			// 校验（selector 非空、files 数组）、cmd/aru/webbridge_e2e_test.go 的
			// 真实链路断言（selector 为 CSS 选择器、files 元素经文件通道换本机路径）。
			Name: "upload", Capability: "ui",
			InputSchema: webInputSchema(map[string]any{
				"selector": map[string]any{"type": "string"},
				"files":    map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
			}, []string{"selector", "files"}),
			FileFields:  proto.FileFieldDecl{Input: []string{"files"}},
			Description: "向页面文件输入框上传文件。ARU 差异：" + webSessionNote + " selector 是页面文件输入元素的 CSS 选择器（如 #files）；files 是字符串数组，元素必须用 aru-file:<文件ID>，节点换成设备本机路径，字面路径传不到页面。",
		},
		{Name: "evaluate", Capability: "raw", InputSchema: webInputSchema(map[string]any{
			"code": map[string]any{"type": "string", "description": "JavaScript code to execute in the page context."},
		}, []string{"code"}), Abortable: true,
			Description: "在页面上下文执行任意 JS；code 必填，且需令牌带 raw 能力。ARU 差异：" + webSessionNote},
		{Name: "wait", Capability: "ui", InputSchema: webInputSchema(map[string]any{
			"text":       map[string]any{"type": "string", "description": "Text that appears."},
			"text_gone":  map[string]any{"type": "string", "description": "Text that disappears."},
			"selector":   map[string]any{"type": "string", "description": "Selector that becomes visible."},
			"frame":      map[string]any{"description": "Wait until an embedded document shows up. Type not verified by recording."},
			"timeout_ms": map[string]any{"type": "integer", "description": "Timeout in milliseconds; retry with a longer timeout_ms if it expires."},
		}, nil), Abortable: true,
			Description: "等待页面条件满足；至少提供 text（出现）、text_gone（消失）、selector（变为可见）或 frame（内嵌文档出现）之一。timeout_ms 可选，单位毫秒。ARU 差异：" + webSessionNote},
		{Name: "close_session", Capability: "ui", InputSchema: emptyInputSchema(),
			Description: "结束本租约的浏览器会话（关闭租约打开的标签页）。ARU 差异：" + webSessionNote + " 归还租约时节点自动执行，一般无需手动调用。"},
	},
}
