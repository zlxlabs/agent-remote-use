package decl

import (
	"reflect"
	"testing"

	"github.com/zlxlabs/agent-remote-use/proto"
)

func TestRunScriptOutputSchemaAllowsNodeAllocationRequest(t *testing.T) {
	properties := Declaration.Actions[0].InputSchema["properties"].(map[string]any)
	output, exists := properties["output"].(map[string]any)
	if !exists {
		t.Fatal("Agent-facing schema omits the output allocation request")
	}
	if output["type"] != "null" {
		t.Fatalf("output schema type=%v, want null", output["type"])
	}
	if output["description"] != "传 null 时节点分配输出路径，脚本写到 aru.output" {
		t.Fatalf("output schema description=%v", output["description"])
	}
	if Declaration.Actions[0].InputSchema["additionalProperties"] != false {
		t.Fatal("output property is not declared under a closed input schema")
	}
}

func TestDeclarationIsExecOnlyRunScript(t *testing.T) {
	want := proto.AdapterDecl{
		Name: "ego", Resource: "browser:ego:*",
		Actions: []proto.ActionDecl{{
			Description: runScriptDescription,
			Name:        "run_script", Capability: "exec", Abortable: true, AuditPlainFields: []string{"timeout_seconds"},
			InputSchema: proto.ObjectSchema(map[string]any{
				"script":          map[string]any{"type": "string", "minLength": 1},
				"files":           map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
				"output":          map[string]any{"type": "null", "description": "传 null 时节点分配输出路径，脚本写到 aru.output"},
				"timeout_seconds": map[string]any{"type": "integer"},
			}, []string{"script"}, false),
			FileFields: proto.FileFieldDecl{Input: []string{"files"}, Output: []string{"output", "stdout_overflow", "stderr_overflow", "stdout_file", "stderr_file"}},
		}},
	}
	if !reflect.DeepEqual(Declaration, want) {
		t.Fatalf("declaration=%+v, want %+v", Declaration, want)
	}
}
