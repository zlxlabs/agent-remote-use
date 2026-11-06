package decl

import (
	"reflect"
	"testing"

	"github.com/zlxlabs/agent-remote-use/proto"
)

func TestRunScriptOutputIsNodeOwned(t *testing.T) {
	properties := Declaration.Actions[0].InputSchema["properties"].(map[string]any)
	if _, exists := properties["output"]; exists {
		t.Fatal("Agent-facing schema exposes the node-owned output path")
	}
}

func TestDeclarationIsExecOnlyRunScript(t *testing.T) {
	want := proto.AdapterDecl{
		Name: "ego", Resource: "browser:*",
		Actions: []proto.ActionDecl{{
			Name: "run_script", Capability: "exec", Abortable: true, AuditHMACFields: []string{"script"},
			InputSchema: proto.ObjectSchema(map[string]any{
				"script":          map[string]any{"type": "string", "minLength": 1},
				"files":           map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
				"timeout_seconds": map[string]any{"type": "integer"},
			}, []string{"script"}, false),
			FileFields: proto.FileFieldDecl{Input: []string{"files"}, Output: []string{"output", "stdout_overflow", "stderr_overflow"}},
		}},
	}
	if !reflect.DeepEqual(Declaration, want) {
		t.Fatalf("declaration=%+v, want %+v", Declaration, want)
	}
}
