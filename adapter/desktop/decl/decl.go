package decl

import "github.com/zlxlabs/agent-remote-use/proto"

func toolSchema(fields map[string]string, required ...string) map[string]any {
	properties := make(map[string]any, len(fields))
	for name, kind := range fields {
		properties[name] = map[string]any{"type": kind}
	}
	return proto.ObjectSchema(properties, required, false)
}

// desktopSessionNote 是各动作共有的 ARU 差异：会话由节点按租约注入，
// 参数走白名单校验（节点拒绝 schema 外的参数）。
const desktopSessionNote = "session 由节点按租约注入、传入被拒；只接受 schema 声明的参数，其余参数节点拒绝（BAD_REQUEST）。"

var Declaration = proto.AdapterDecl{
	Name: "desktop", Resource: "desktop:agent-desktop",
	Actions: []proto.ActionDecl{
		{Name: "list-windows", Capability: "ui", InputSchema: toolSchema(map[string]string{"app": "string"}), AuditPlainFields: []string{"app"},
			Description: "列出设备上的窗口（可按 app 过滤），返回窗口 ID 与应用信息，先列窗口再操作目标。ARU 差异：" + desktopSessionNote + " app 必须用返回的应用显示名，不要猜。"},
		{Name: "list-displays", Capability: "ui", InputSchema: toolSchema(map[string]string{}),
			Description: "列出设备的显示器。ARU 差异：" + desktopSessionNote},
		{Name: "list-apps", Capability: "ui", InputSchema: toolSchema(map[string]string{}),
			Description: "列出设备上的应用。ARU 差异：" + desktopSessionNote},
		{Name: "snapshot", Capability: "ui", InputSchema: toolSchema(map[string]string{"window-id": "string", "app": "string", "max-depth": "string", "i": "boolean"}), AuditPlainFields: []string{"window-id", "app", "max-depth", "i"},
			Description: "读取窗口的可访问性树，返回带 ref 的元素列表，供 click/type/get/set-value/clear 引用。ARU 差异：" + desktopSessionNote + " window-id 先用 list-windows 取得；返回的 ref（如 @snapshot:e1）只在本租约快照内有效，原样传入，不要编造或复用旧租约的 ref。"},
		{Name: "screenshot", Capability: "ui", InputSchema: toolSchema(map[string]string{"window-id": "string", "app": "string"}), FileFields: proto.FileFieldDecl{Output: []string{"path"}}, AuditPlainFields: []string{"window-id", "app"},
			Description: "截取窗口或整屏截图。ARU 差异：" + desktopSessionNote + " 结果里的 path 是 ARU 文件 ID（节点写入租约目录后换成 ID），用 aru file get 取回；不接受字面路径参数。"},
		{Name: "set-value", Capability: "ui", InputSchema: toolSchema(map[string]string{"headed": "boolean", "ref": "string", "value": "string"}, "ref", "value"), AuditPlainFields: []string{"headed", "ref"},
			Description: "直接设置元素的值。ARU 差异：" + desktopSessionNote + " ref 来自本租约 snapshot；headed 为 true 会抢占前台、打断设备当前使用者，仅在需要交互焦点时使用。"},
		{Name: "get", Capability: "ui", InputSchema: toolSchema(map[string]string{"property": "string", "ref": "string"}, "ref"), AuditPlainFields: []string{"property", "ref"},
			Description: "读取元素的属性。ARU 差异：" + desktopSessionNote + " ref 来自本租约 snapshot。"},
		{Name: "press", Capability: "ui", InputSchema: toolSchema(map[string]string{"app": "string", "window-id": "string", "headed": "boolean", "keys": "string"}, "keys"), AuditPlainFields: []string{"app", "window-id", "headed"},
			Description: "向窗口发送按键字符串。ARU 差异：" + desktopSessionNote + " Mac 无头模式实测 press 不稳定，需要交互焦点时才考虑 headed（会抢前台）。"},
		{Name: "type", Capability: "ui", InputSchema: toolSchema(map[string]string{"headed": "boolean", "ref": "string", "text": "string"}, "ref", "text"), AuditPlainFields: []string{"headed", "ref"},
			Description: "向元素键入文本。ARU 差异：" + desktopSessionNote + " ref 来自本租约 snapshot；headed 为 true 会抢前台，仅在需要交互焦点时使用。"},
		{Name: "clear", Capability: "ui", InputSchema: toolSchema(map[string]string{"ref": "string"}, "ref"), AuditPlainFields: []string{"ref"},
			Description: "清空元素的内容。ARU 差异：" + desktopSessionNote + " ref 来自本租约 snapshot。"},
		{Name: "click", Capability: "ui", InputSchema: toolSchema(map[string]string{"headed": "boolean", "ref": "string"}, "ref"), AuditPlainFields: []string{"headed", "ref"},
			Description: "点击元素。ARU 差异：" + desktopSessionNote + " ref 来自本租约 snapshot；Mac 无头实测可能被上游拒绝（POLICY_DENIED），headed 为 true 会抢前台，仅在必要时使用。"},
	},
}
