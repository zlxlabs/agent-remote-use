package decl

import "github.com/zlxlabs/agent-remote-use/proto"

func toolSchema(fields map[string]string, required ...string) map[string]any {
	properties := make(map[string]any, len(fields))
	for name, kind := range fields {
		properties[name] = map[string]any{"type": kind}
	}
	return proto.ObjectSchema(properties, required, false)
}

var Declaration = proto.AdapterDecl{
	Name: "desktop", Resource: "desktop:agent-desktop",
	Actions: []proto.ActionDecl{
		{Name: "list-windows", Capability: "ui", InputSchema: toolSchema(map[string]string{"app": "string"}), AuditPlainFields: []string{"app"}},
		{Name: "list-displays", Capability: "ui", InputSchema: toolSchema(map[string]string{})},
		{Name: "list-apps", Capability: "ui", InputSchema: toolSchema(map[string]string{})},
		{Name: "snapshot", Capability: "ui", InputSchema: toolSchema(map[string]string{"window-id": "string", "app": "string", "max-depth": "string", "i": "boolean"}), AuditPlainFields: []string{"window-id", "app", "max-depth", "i"}},
		{Name: "screenshot", Capability: "ui", InputSchema: toolSchema(map[string]string{"window-id": "string", "app": "string"}), FileFields: proto.FileFieldDecl{Output: []string{"path"}}, AuditPlainFields: []string{"window-id", "app"}},
		{Name: "set-value", Capability: "ui", InputSchema: toolSchema(map[string]string{"headed": "boolean", "ref": "string", "value": "string"}, "ref", "value"), AuditPlainFields: []string{"headed", "ref"}},
		{Name: "get", Capability: "ui", InputSchema: toolSchema(map[string]string{"property": "string", "ref": "string"}, "ref"), AuditPlainFields: []string{"property", "ref"}},
		{Name: "press", Capability: "ui", InputSchema: toolSchema(map[string]string{"app": "string", "window-id": "string", "headed": "boolean", "keys": "string"}, "keys"), AuditPlainFields: []string{"app", "window-id", "headed"}},
		{Name: "type", Capability: "ui", InputSchema: toolSchema(map[string]string{"headed": "boolean", "ref": "string", "text": "string"}, "ref", "text"), AuditPlainFields: []string{"headed", "ref"}},
		{Name: "clear", Capability: "ui", InputSchema: toolSchema(map[string]string{"ref": "string"}, "ref"), AuditPlainFields: []string{"ref"}},
		{Name: "click", Capability: "ui", InputSchema: toolSchema(map[string]string{"headed": "boolean", "ref": "string"}, "ref"), AuditPlainFields: []string{"headed", "ref"}},
	},
}
