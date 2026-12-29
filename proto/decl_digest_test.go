package proto

import (
	"encoding/json"
	"strings"
	"testing"
)

// digestSampleDecl 是覆盖摘要规范化各分支的声明 fixture（形状取自内置
// echo/exec 声明：两动作、无序白名单、文件输入/输出）。
func digestSampleDecl() AdapterDecl {
	return AdapterDecl{
		Name: "echo", Resource: "echo",
		Actions: []ActionDecl{
			{
				Name:        "echo",
				Description: "回显 message",
				Capability:  "ui",
				InputSchema: ObjectSchema(map[string]any{
					"message": map[string]any{"type": "string"},
					"path":    map[string]any{"type": "string"},
				}, nil, false),
				Abortable:        true,
				AuditPlainFields: []string{"message", "path"},
				FileFields: FileFieldDecl{
					Input:      []string{"path", "a_path"},
					MixedInput: []string{"z", "a"},
					Output:     []string{"out_path", "extra"},
				},
			},
			{
				Name:       "ping",
				Capability: "ui",
			},
		},
	}
}

// TestDeclDigestDeterministic 锁死摘要的顺序无关性：同一声明重复计算恒等；
// 动作列表、审计白名单、文件输入/输出列表的顺序重排不改变摘要。
// 改坏 DeclDigest 的规范化（漏做排序副本）或编码（非确定性 map 序列化）
// 时本测试变红。
func TestDeclDigestDeterministic(t *testing.T) {
	d := digestSampleDecl()
	first := DeclDigest(d)
	if first != DeclDigest(d) {
		t.Fatal("same declaration must produce identical digest")
	}
	if len(first) != 64 || strings.ToLower(first) != first {
		t.Fatalf("digest must be 64-char lowercase hex, got %q", first)
	}
	reordered := d
	reordered.Actions = []ActionDecl{d.Actions[1], d.Actions[0]}
	echoIdx := 1 // echo 动作重排后排在第二位，仍只重排其列表内容
	reordered.Actions[echoIdx].AuditPlainFields = []string{"path", "message"}
	reordered.Actions[echoIdx].FileFields = FileFieldDecl{
		Input:      []string{"a_path", "path"},
		MixedInput: []string{"a", "z"},
		Output:     []string{"extra", "out_path"},
	}
	if got := DeclDigest(reordered); got != first {
		t.Fatalf("reordering actions/fields changed digest: %s -> %s", first, got)
	}
}

// TestDeclDigestChangesOnFieldChange 锁死摘要对声明内容的敏感性：任一字段
// 变化必须改变摘要，否则网关察觉不到同名适配器的声明漂移。改坏 DeclDigest
// 的序列化范围（漏字段）时本测试变红。
func TestDeclDigestChangesOnFieldChange(t *testing.T) {
	base := DeclDigest(digestSampleDecl())
	mutations := map[string]func(*AdapterDecl){
		"name":              func(d *AdapterDecl) { d.Name = "echo2" },
		"resource":          func(d *AdapterDecl) { d.Resource = "echo2" },
		"capability":        func(d *AdapterDecl) { d.Actions[0].Capability = "exec" },
		"description":       func(d *AdapterDecl) { d.Actions[0].Description = "changed" },
		"input_schema":      func(d *AdapterDecl) { d.Actions[0].InputSchema["extra"] = map[string]any{"type": "number"} },
		"abortable":         func(d *AdapterDecl) { d.Actions[0].Abortable = false },
		"audit_plain":       func(d *AdapterDecl) { d.Actions[0].AuditPlainFields = []string{"message"} },
		"file_input":        func(d *AdapterDecl) { d.Actions[0].FileFields.Input = nil },
		"file_mixed_input":  func(d *AdapterDecl) { d.Actions[0].FileFields.MixedInput = nil },
		"file_output":       func(d *AdapterDecl) { d.Actions[0].FileFields.Output = []string{"out_path"} },
		"action_removed":    func(d *AdapterDecl) { d.Actions = d.Actions[:1] },
		"action_renamed":    func(d *AdapterDecl) { d.Actions[1].Name = "ping2" },
		"action_capability": func(d *AdapterDecl) { d.Actions[1].Capability = "exec" },
	}
	for name, mutate := range mutations {
		d := digestSampleDecl()
		mutate(&d)
		if got := DeclDigest(d); got == base {
			t.Fatalf("digest unchanged after mutating %s", name)
		}
	}
}

// TestWSMessageAdapterDigestsJSON verifies that v6 can distinguish absent and empty digest maps.
func TestWSMessageAdapterDigestsJSON(t *testing.T) {
	b, err := json.Marshal(WSMessage{Type: "hello", AdapterDigests: map[string]string{"echo": "ab12"}})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `"adapter_digests":{"echo":"ab12"}`) {
		t.Fatalf("hello json must carry adapter_digests, got %s", b)
	}
	var m WSMessage
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	if m.AdapterDigests["echo"] != "ab12" {
		t.Fatalf("round-trip lost digests: %+v", m.AdapterDigests)
	}
	empty, err := json.Marshal(WSMessage{Type: "hello", AdapterDigests: map[string]string{}})
	if err != nil || !strings.Contains(string(empty), `"adapter_digests":{}`) {
		t.Fatalf("empty digest map must be present on the wire, got %s (%v)", empty, err)
	}
	var missing WSMessage
	if err := json.Unmarshal([]byte(`{"type":"hello","resource_adapters":{"echo":"echo"}}`), &missing); err != nil {
		t.Fatal(err)
	}
	if missing.AdapterDigests != nil {
		t.Fatalf("missing digests must decode nil for validation, got %+v", missing.AdapterDigests)
	}
}
