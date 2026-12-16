package decl

import (
	"reflect"
	"strings"
	"testing"

	"github.com/zlxlabs/agent-remote-use/proto"
)

func TestFSDeclarationContract(t *testing.T) {
	for _, check := range []struct {
		index int
		terms []string
	}{
		{1, []string{"不含内容版本", "stat", "expected_version"}},
		{4, []string{"after_cursor", "修改时间", "文件名", "旧修改时间", "list"}},
	} {
		for _, term := range check.terms {
			if !strings.Contains(Declaration.Actions[check.index].Description, term) {
				t.Errorf("%s description missing %q", Declaration.Actions[check.index].Name, term)
			}
		}
	}
	if Declaration.Name != Name || Declaration.Resource != Resource || Name != "fs" || Resource != "fs" || Capability != "fs" {
		t.Fatalf("fs identity = name %q resource %q capability %q", Declaration.Name, Declaration.Resource, Capability)
	}
	wantNames := []string{"stat", "list", "pull", "push", "wait"}
	if len(Declaration.Actions) != len(wantNames) {
		t.Fatalf("action count=%d want %d", len(Declaration.Actions), len(wantNames))
	}
	wantRequired := map[string][]string{
		"stat": {"path"}, "list": {"path"}, "pull": {"path"}, "push": {"source", "path"}, "wait": {"dir"},
	}
	for i, action := range Declaration.Actions {
		if action.Name != wantNames[i] || action.Capability != Capability {
			t.Fatalf("action[%d]=%+v want name=%q capability=%q", i, action, wantNames[i], Capability)
		}
		if action.InputSchema["type"] != "object" || action.InputSchema["additionalProperties"] != false {
			t.Fatalf("%s schema is not a strict object: %#v", action.Name, action.InputSchema)
		}
		if got := action.InputSchema["required"]; !reflect.DeepEqual(got, wantRequired[action.Name]) {
			t.Fatalf("%s required=%#v want %#v", action.Name, got, wantRequired[action.Name])
		}
	}
	props := func(name string) map[string]any {
		t.Helper()
		for _, action := range Declaration.Actions {
			if action.Name == name {
				return action.InputSchema["properties"].(map[string]any)
			}
		}
		t.Fatalf("missing action %q", name)
		return nil
	}
	if _, ok := props("stat")["path"]; !ok {
		t.Fatal("stat path missing")
	}
	listProps := props("list")
	for _, key := range []string{"path", "glob", "limit", "cursor"} {
		if _, ok := listProps[key]; !ok {
			t.Errorf("list property %q missing", key)
		}
	}
	if listProps["limit"].(map[string]any)["maximum"] != 1000 {
		t.Fatal("list limit schema must cap at 1000")
	}
	if got := Declaration.Actions[2].FileFields; !reflect.DeepEqual(got, proto.FileFieldDecl{Output: []string{"file"}}) {
		t.Fatalf("pull file fields=%+v", got)
	}
	if got := Declaration.Actions[3].FileFields; !reflect.DeepEqual(got, proto.FileFieldDecl{Input: []string{"source"}}) {
		t.Fatalf("push file fields=%+v", got)
	}
	pushProps := props("push")
	if pushProps["if_exists"].(map[string]any)["enum"] == nil {
		t.Fatal("push if_exists must be constrained")
	}
	waitProps := props("wait")
	for _, key := range []string{"dir", "glob", "after_cursor", "stable_ms", "timeout_seconds"} {
		if _, ok := waitProps[key]; !ok {
			t.Errorf("wait property %q missing", key)
		}
	}
	if waitProps["timeout_seconds"].(map[string]any)["maximum"] != 600 {
		t.Fatal("wait timeout schema must cap at 600 seconds")
	}
	if Declaration.Actions[0].AuditPlainFields == nil || Declaration.Actions[1].AuditPlainFields == nil || Declaration.Actions[2].AuditPlainFields == nil || Declaration.Actions[3].AuditPlainFields == nil || Declaration.Actions[4].AuditPlainFields == nil {
		t.Fatal("every action must deliberately declare its audit plaintext whitelist")
	}
}

func TestFSCallerWireTypes(t *testing.T) {
	internal := Internal{
		Params: []byte(`{"path":"/tmp/a"}`), LeaseDir: "/tmp/lease", LeaseID: "L1",
		DispatchID: "D1", DataDir: "/tmp/aru", Roots: []string{"/tmp"},
	}
	if internal.LeaseDir == "" || internal.LeaseID == "" || internal.DispatchID == "" || internal.DataDir == "" || len(internal.Roots) != 1 {
		t.Fatalf("internal context fields lost: %+v", internal)
	}
	if (StatParams{Path: "/tmp/a"}).Path != "/tmp/a" || (ListParams{Path: "/tmp"}).Path != "/tmp" ||
		(PullParams{Path: "/tmp/a"}).Path != "/tmp/a" || (PushParams{Source: "aru-file:id", Path: "/tmp/a"}).Source == "" ||
		(WaitParams{Dir: "/tmp"}).Dir != "/tmp" {
		t.Fatal("caller parameter structs do not expose their action fields")
	}
	if (StatResult{ResolvedPath: "/tmp/a", Version: "1:2"}).ResolvedPath == "" ||
		(ListResult{Entries: []ListEntry{{Name: "a"}}, NextCursor: "1"}).NextCursor == "" ||
		(PullResult{File: "/tmp/file", SHA256: "abc"}).File == "" ||
		(PushResult{Version: "1:2"}).Version == "" ||
		(WaitResult{Candidates: []WaitCandidate{{Name: "a"}}, Cursor: "x"}).Cursor == "" {
		t.Fatal("result structs do not expose their response fields")
	}
}
