package decl

import "github.com/zlxlabs/agent-remote-use/proto"

var Declaration = proto.AdapterDecl{
	Name: "echo", Resource: "echo", Schema: map[string]any{"type": "object", "properties": map[string]any{}, "additionalProperties": true},
	Actions: []proto.ActionDecl{{
		Name:       "echo",
		Capability: "ui",
		// path 只接受 aru-file: 占位符；out_path 由节点填租约目录路径，
		// 执行后回传网关换成文件 ID。
		FileFields: proto.FileFieldDecl{
			Input:  []string{"path"},
			Output: []string{"out_path"},
		},
	}},
}
