package decl

import "github.com/zlxlabs/agent-remote-use/proto"

var Declaration = proto.AdapterDecl{
	Name: "ego", Resource: "browser:ego:*",
	Actions: []proto.ActionDecl{{
		Name: "run_script", Capability: "exec", Abortable: true, AuditPlainFields: []string{"files", "output", "timeout_seconds"},
		InputSchema: proto.ObjectSchema(map[string]any{
			"script":          map[string]any{"type": "string", "minLength": 1},
			"files":           map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
			"output":          map[string]any{"type": "null", "description": "传 null 时节点分配输出路径，脚本写到 aru.output"},
			"timeout_seconds": map[string]any{"type": "integer"},
		}, []string{"script"}, false),
		FileFields: proto.FileFieldDecl{Input: []string{"files"}, Output: []string{"output", "stdout_overflow", "stderr_overflow"}},
	}},
}
