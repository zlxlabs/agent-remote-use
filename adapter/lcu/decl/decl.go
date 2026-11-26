package decl

import "github.com/zlxlabs/agent-remote-use/proto"

var Declaration = proto.AdapterDecl{
	Name: "lcu", Resource: "desktop:lcu",
	Actions: []proto.ActionDecl{
		{
			Name: "instructions", Capability: "ui", Abortable: false,
			Description: "读取当前 LCU 运行时提供的官方 Computer Use 指令与工具摘要。",
			InputSchema: proto.ObjectSchema(map[string]any{}, nil, false),
		},
		{
			Name: "js", Capability: "ui", Abortable: false,
			Description: "在租约专属 LCU JavaScript REPL 中执行代码；timeout_ms 受设备 max_timeout_ms 限制，图片经 image_1..image_4 文件槽位返回。",
			InputSchema: proto.ObjectSchema(map[string]any{
				"code":       map[string]any{"type": "string"},
				"timeout_ms": map[string]any{"type": "integer", "minimum": 1},
				"title":      map[string]any{"type": "string", "minLength": 1, "maxLength": 80},
			}, []string{"code"}, false),
			FileFields:       proto.FileFieldDecl{Output: []string{"image_1", "image_2", "image_3", "image_4"}},
			AuditPlainFields: []string{"timeout_ms"},
		},
		{
			Name: "js_reset", Capability: "ui", Abortable: false,
			Description: "清空本租约的 LCU JavaScript REPL；不会撤销已在 App 界面产生的改动。",
			InputSchema: proto.ObjectSchema(map[string]any{}, nil, false),
		},
	},
}
