package decl

import "github.com/zlxlabs/agent-remote-use/proto"

// Declaration uses a resource template; the gateway matches
// browser:webbridge:<profile> against this shared action contract.
func webInputSchema(properties map[string]any, required []string) map[string]any {
	return proto.ObjectSchema(properties, required, true)
}

func emptyInputSchema() map[string]any { return webInputSchema(map[string]any{}, nil) }

var Declaration = proto.AdapterDecl{
	Name: "webbridge", Resource: "browser:webbridge:*",
	Actions: []proto.ActionDecl{
		{Name: "navigate", Capability: "ui", InputSchema: webInputSchema(map[string]any{"url": map[string]any{"type": "string"}}, []string{"url"}), AuditPlainFields: []string{"url"}},
		{Name: "click", Capability: "ui", InputSchema: emptyInputSchema()},
		{Name: "fill", Capability: "ui", InputSchema: emptyInputSchema()},
		{Name: "send_keys", Capability: "ui", InputSchema: emptyInputSchema()},
		{Name: "snapshot", Capability: "ui", InputSchema: emptyInputSchema()},
		{Name: "read_page", Capability: "ui", InputSchema: emptyInputSchema()},
		{Name: "find", Capability: "ui", InputSchema: emptyInputSchema()},
		{Name: "find_tab", Capability: "ui", InputSchema: emptyInputSchema()},
		{Name: "list_tabs", Capability: "ui", InputSchema: emptyInputSchema()},
		{Name: "screenshot", Capability: "ui", InputSchema: emptyInputSchema(), FileFields: proto.FileFieldDecl{Output: []string{"path"}}},
		{Name: "save_as_pdf", Capability: "ui", InputSchema: emptyInputSchema(), FileFields: proto.FileFieldDecl{Output: []string{"path"}}},
		{Name: "upload", Capability: "ui", InputSchema: webInputSchema(map[string]any{"files": map[string]any{"type": "array", "items": map[string]any{"type": "string"}}}, nil), FileFields: proto.FileFieldDecl{Input: []string{"files"}}, AuditPlainFields: []string{"files"}},
		{Name: "evaluate", Capability: "raw", InputSchema: emptyInputSchema(), Abortable: true},
		{Name: "wait", Capability: "ui", InputSchema: emptyInputSchema(), Abortable: true},
		{Name: "close_session", Capability: "ui", InputSchema: emptyInputSchema()},
	},
}
