package decl

import "github.com/zlxlabs/agent-remote-use/proto"

// Declaration uses a resource template; the gateway matches browser:<profile>
// against this shared action contract.
var Declaration = proto.AdapterDecl{
	Name: "webbridge", Resource: "browser:*", Schema: map[string]any{"type": "object", "properties": map[string]any{}, "additionalProperties": true},
	Actions: []proto.ActionDecl{
		{Name: "navigate", Capability: "ui"},
		{Name: "click", Capability: "ui"},
		{Name: "fill", Capability: "ui"},
		{Name: "send_keys", Capability: "ui"},
		{Name: "snapshot", Capability: "ui"},
		{Name: "read_page", Capability: "ui"},
		{Name: "find", Capability: "ui"},
		{Name: "find_tab", Capability: "ui"},
		{Name: "list_tabs", Capability: "ui"},
		{Name: "screenshot", Capability: "ui", FileFields: proto.FileFieldDecl{Output: []string{"path"}}},
		{Name: "save_as_pdf", Capability: "ui", FileFields: proto.FileFieldDecl{Output: []string{"path"}}},
		{Name: "upload", Capability: "ui", FileFields: proto.FileFieldDecl{Input: []string{"files"}}},
		{Name: "evaluate", Capability: "raw", Abortable: true},
		{Name: "wait", Capability: "ui", Abortable: true},
		{Name: "close_session", Capability: "ui"},
	},
}
