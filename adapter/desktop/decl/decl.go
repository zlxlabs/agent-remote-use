package decl

import "github.com/zlxlabs/agent-remote-use/proto"

var Declaration = proto.AdapterDecl{
	Name: "desktop", Resource: "desktop", Schema: map[string]any{"type": "object", "properties": map[string]any{}, "additionalProperties": true},
	Actions: []proto.ActionDecl{
		{Name: "list-windows", Capability: "ui"},
		{Name: "list-displays", Capability: "ui"},
		{Name: "list-apps", Capability: "ui"},
		{Name: "snapshot", Capability: "ui"},
		{Name: "screenshot", Capability: "ui", FileFields: proto.FileFieldDecl{Output: []string{"path"}}},
		{Name: "set-value", Capability: "ui"},
		{Name: "get", Capability: "ui"},
		{Name: "press", Capability: "ui"},
		{Name: "type", Capability: "ui"},
		{Name: "clear", Capability: "ui"},
		{Name: "click", Capability: "ui"},
	},
}
