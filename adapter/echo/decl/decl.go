package decl

import "github.com/zlxlabs/agent-remote-use/proto"

var Declaration = proto.AdapterDecl{
	Name: "echo", Resource: "echo",
	Actions: []proto.ActionDecl{{
		Name:       "echo",
		Capability: "ui",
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
