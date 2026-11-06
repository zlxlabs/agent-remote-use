package echo

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	echodecl "github.com/zlxlabs/agent-remote-use/adapter/echo/decl"
)

func TestDeclaredInputSchemaMatchesTransferFields(t *testing.T) {
	action := echodecl.Declaration.Actions[0]
	properties, ok := action.InputSchema["properties"].(map[string]any)
	if !ok || action.InputSchema["additionalProperties"] != false || len(properties) != 2 {
		t.Fatalf("echo input schema=%v", action.InputSchema)
	}
	path, ok := properties["path"].(map[string]any)
	if !ok || path["type"] != "string" {
		t.Fatalf("path schema=%v want string", properties["path"])
	}
	message, ok := properties["message"].(map[string]any)
	if !ok || message["type"] != "string" {
		t.Fatalf("message schema=%v want string", properties["message"])
	}
	if len(action.FileFields.Input) != 1 || action.FileFields.Input[0] != "path" || len(action.FileFields.Output) != 1 || action.FileFields.Output[0] != "out_path" {
		t.Fatalf("echo file field declaration=%+v", action.FileFields)
	}
	in, out := filepath.Join(t.TempDir(), "in.txt"), filepath.Join(t.TempDir(), "out.txt")
	if err := os.WriteFile(in, []byte("echo-file"), 0o600); err != nil {
		t.Fatal(err)
	}
	params, err := json.Marshal(map[string]string{"path": in, "out_path": out})
	if err != nil {
		t.Fatal(err)
	}
	if got, err := transferFile(params); err != nil || got != out {
		t.Fatalf("transferFile path=%q err=%v want=%q", got, err, out)
	}
	if got, err := os.ReadFile(out); err != nil || string(got) != "echo-file" {
		t.Fatalf("transfer output=%q err=%v", got, err)
	}
}
