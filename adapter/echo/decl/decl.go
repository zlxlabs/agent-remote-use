package decl

import "github.com/zlxlabs/agent-remote-use/proto"

var Declaration = proto.AdapterDecl{
	Name: "echo", Resource: "echo",
	Actions: []proto.ActionDecl{{
		Name: "echo",
		// Description 面向 Agent：动作用途加 ARU 与上游的差异，经 device_tools 下发。
		Description: "回显适配器（联调用）：原样返回 message。ARU 差异：path 必须是 aru-file:<文件ID>，不接受设备上的字面路径；结果里的 out_path 是 ARU 文件 ID，用 aru file get 取回。",
		Capability:  "ui",
		InputSchema: proto.ObjectSchema(map[string]any{
			"message": map[string]any{"type": "string"},
			"path":    map[string]any{"type": "string"},
		}, nil, false),
		// path 只接受 aru-file: 占位符；out_path 由节点填租约目录路径，
		// 执行后回传网关换成文件 ID。
		FileFields: proto.FileFieldDecl{
			Input:  []string{"path"},
			Output: []string{"out_path"},
		},
	}},
}
