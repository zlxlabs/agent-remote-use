package decl

import (
	"reflect"
	"testing"

	"github.com/zlxlabs/agent-remote-use/proto"
)

func TestDeclarationIsExecOnlyRunScript(t *testing.T) {
	want := proto.AdapterDecl{
		Name: "ego", Resource: "browser:*",
		Actions: []proto.ActionDecl{{
			Name: "run_script", Capability: "exec", Abortable: true,
			InputSchema: proto.ObjectSchema(map[string]any{
				"script":          map[string]any{"type": "string", "minLength": 1},
				"files":           map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
				"output":          map[string]any{"type": "string"},
				"timeout_seconds": map[string]any{"type": "integer"},
			}, []string{"script"}, false),
			FileFields: proto.FileFieldDecl{Input: []string{"files"}, Output: []string{"output", "stdout_overflow", "stderr_overflow"}},
		}},
	}
	if !reflect.DeepEqual(Declaration, want) {
		t.Fatalf("declaration=%+v, want %+v", Declaration, want)
	}
}
