package decl

import (
	"slices"
	"strings"
	"testing"

	"github.com/zlxlabs/agent-remote-use/proto"
)

func TestDeclarationInputSchemasMatchRecording(t *testing.T) {
	type property struct {
		typeName    string
		description string
	}
	expectations := map[string]struct {
		properties map[string]property
		required   []string
	}{
		"navigate": {
			properties: map[string]property{
				"url":    {typeName: "string", description: "URL to open."},
				"newTab": {typeName: "boolean", description: "Open the URL in a new tab."},
			},
			required: []string{"url"},
		},
		"click": {
			properties: map[string]property{
				"selector": {typeName: "string", description: "CSS selector or @e ref"},
			},
			required: []string{"selector"},
		},
		"fill": {
			properties: map[string]property{
				"selector": {typeName: "string", description: "CSS selector or @e ref"},
				"value":    {typeName: "string", description: "Value to fill."},
			},
			required: []string{"selector", "value"},
		},
		"send_keys": {
			properties: map[string]property{
				"keys": {typeName: "string", description: `Keys to send, e.g. "Enter" or "Mod+A" or "Shift+Tab" or "Enter Escape".`},
			},
			required: []string{"keys"},
		},
		"find": {
			properties: map[string]property{
				"query": {typeName: "string", description: "Text to search for on the page."},
			},
			required: []string{"query"},
		},
		"find_tab": {
			properties: map[string]property{
				"url": {typeName: "string", description: "URL to find."},
			},
			required: []string{"url"},
		},
		"evaluate": {
			properties: map[string]property{
				"code": {typeName: "string", description: "JavaScript code to execute in the page context."},
			},
			required: []string{"code"},
		},
		"wait": {
			properties: map[string]property{
				"text":       {typeName: "string", description: "Text that appears."},
				"text_gone":  {typeName: "string", description: "Text that disappears."},
				"selector":   {typeName: "string", description: "Selector that becomes visible."},
				"frame":      {description: "Wait until an embedded document shows up. Type not verified by recording."},
				"timeout_ms": {typeName: "integer", description: "Timeout in milliseconds; retry with a longer timeout_ms if it expires."},
			},
		},
		"snapshot":      {properties: map[string]property{}},
		"read_page":     {properties: map[string]property{}},
		"list_tabs":     {properties: map[string]property{}},
		"activate_tab":  {properties: map[string]property{"tabId": {typeName: "integer"}}},
		"screenshot":    {properties: map[string]property{}},
		"save_as_pdf":   {properties: map[string]property{}},
		"close_session": {properties: map[string]property{}},
		// upload 是本次未探测动作，但原有 schema 已声明 selector/files；保持原样而非清空。
		"upload": {
			properties: map[string]property{
				"selector": {typeName: "string"},
				"files":    {typeName: "array"},
			},
			required: []string{"selector", "files"},
		},
	}

	declarations := make(map[string]proto.ActionDecl, len(Declaration.Actions))
	for _, action := range Declaration.Actions {
		if _, duplicate := declarations[action.Name]; duplicate {
			t.Fatalf("duplicate action %q", action.Name)
		}
		declarations[action.Name] = action
	}
	if len(declarations) != len(expectations) {
		t.Fatalf("action count=%d want=%d", len(declarations), len(expectations))
	}

	for name, want := range expectations {
		action, ok := declarations[name]
		if !ok {
			t.Fatalf("missing action %q", name)
		}
		schema := action.InputSchema
		if schema["type"] != "object" {
			t.Errorf("%s schema type=%v want object", name, schema["type"])
		}
		if schema["additionalProperties"] != true {
			t.Errorf("%s additionalProperties=%v want true", name, schema["additionalProperties"])
		}
		gotProperties, ok := schema["properties"].(map[string]any)
		if !ok {
			t.Errorf("%s properties=%T want object", name, schema["properties"])
			continue
		}
		if len(gotProperties) != len(want.properties) {
			t.Errorf("%s property names=%v want %v", name, gotProperties, want.properties)
			continue
		}
		for field, wantProperty := range want.properties {
			gotProperty, ok := gotProperties[field].(map[string]any)
			if !ok {
				t.Errorf("%s.%s schema=%v want object", name, field, gotProperties[field])
				continue
			}
			if wantProperty.typeName == "" {
				if _, hasType := gotProperty["type"]; hasType {
					t.Errorf("%s.%s type=%v want type omitted", name, field, gotProperty["type"])
				}
			} else if gotProperty["type"] != wantProperty.typeName {
				t.Errorf("%s.%s type=%v want %s", name, field, gotProperty["type"], wantProperty.typeName)
			}
			if wantProperty.description != "" && gotProperty["description"] != wantProperty.description {
				t.Errorf("%s.%s description=%v want %q", name, field, gotProperty["description"], wantProperty.description)
			}
			if name == "upload" && field == "files" {
				items, ok := gotProperty["items"].(map[string]any)
				if !ok || items["type"] != "string" {
					t.Errorf("upload.files items=%v want string items", gotProperty["items"])
				}
			}
		}
		gotRequired, _ := schema["required"].([]string)
		if !slices.Equal(gotRequired, want.required) {
			t.Errorf("%s required=%v want exactly %v", name, gotRequired, want.required)
		}
		if _, checkedDescription := map[string]bool{
			"navigate": true, "click": true, "fill": true, "send_keys": true,
			"find": true, "find_tab": true, "evaluate": true, "wait": true,
		}[name]; checkedDescription && strings.Contains(action.Description, "参数见上游 WebBridge 文档") {
			t.Errorf("%s description still defers schema fields to upstream documentation: %q", name, action.Description)
		}
		if name == "activate_tab" {
			if action.Capability != "ui" {
				t.Errorf("%s capability=%q want ui", name, action.Capability)
			}
			if !strings.Contains(action.Description, "visibilityState") || !strings.Contains(action.Description, "本租约") || !strings.Contains(action.Description, webSessionNote) {
				t.Errorf("%s description=%q missing activation scope or web session note", name, action.Description)
			}
		}
	}

}
