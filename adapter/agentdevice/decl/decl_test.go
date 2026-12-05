package decl

import "testing"

// TestDeclarationShape 锁声明形状：动作集合恰好 11 个且无 close（会话生命
// 周期归节点）；全部 Abortable=false；只有 screenshot 声明文件输出字段；
// 审计明文白名单只含枚举/ref/数值字段，text/selector/bundle_id 必须保持
// HMAC。给任何动作加 close、开 Abortable 或把 text 加进白名单都会红。
func TestDeclarationShape(t *testing.T) {
	want := []string{"open", "snapshot", "get", "is", "press", "fill", "type", "scroll", "back", "wait", "screenshot"}
	got := make([]string, 0, len(Declaration.Actions))
	for _, a := range Declaration.Actions {
		got = append(got, a.Name)
		if a.Abortable {
			t.Errorf("action %s: Abortable must stay false (killing the CLI does not cancel the daemon action)", a.Name)
		}
		if a.Name == "screenshot" {
			if len(a.FileFields.Output) != 1 || a.FileFields.Output[0] != "path" || len(a.FileFields.Input) != 0 {
				t.Errorf("screenshot FileFields=%+v want Output [path]", a.FileFields)
			}
		} else if a.FileFields.Input != nil || a.FileFields.Output != nil {
			t.Errorf("action %s declares FileFields %+v, want zero", a.Name, a.FileFields)
		}
		for _, f := range a.AuditPlainFields {
			switch f {
			case "text", "selector", "bundle_id":
				t.Errorf("action %s: audit plain field %s must stay HMAC", a.Name, f)
			}
			props, _ := a.InputSchema["properties"].(map[string]any)
			if _, ok := props[f]; !ok {
				t.Errorf("action %s: audit plain field %s is not a declared parameter", a.Name, f)
			}
		}
	}
	for _, name := range want {
		found := false
		for _, g := range got {
			if g == name {
				found = true
			}
		}
		if !found {
			t.Errorf("declared action %s missing", name)
		}
	}
	if len(got) != len(want) {
		t.Fatalf("declared actions=%v want exactly %v", got, want)
	}
	for _, g := range got {
		if g == "close" {
			t.Error("close must not be declared: session lifecycle belongs to the node")
		}
	}
}

// TestResourceNameIsIOSSim：资源名是 ios-sim，agentdevice 不再被声明。
// 改回 Resource:"agentdevice" 或往 Declarations 加别名会红。
func TestResourceNameIsIOSSim(t *testing.T) {
	if Declaration.Resource != "ios-sim" {
		t.Fatalf("Declaration.Resource=%q want ios-sim", Declaration.Resource)
	}
	if Declaration.Name != "agentdevice" {
		t.Fatalf("Declaration.Name=%q want agentdevice", Declaration.Name)
	}
	if KnownResource("agentdevice") {
		t.Fatal("resource name agentdevice must not stay declared")
	}
	want := []string{"ios-sim", "android-emu", "android-phone", "ios-device"}
	if len(Declarations) != len(want) {
		t.Fatalf("Declarations len=%d want %d", len(Declarations), len(want))
	}
	for i, name := range want {
		if Declarations[i].Resource != name {
			t.Fatalf("Declarations[%d]=%q want %s", i, Declarations[i].Resource, name)
		}
		if !KnownResource(name) {
			t.Fatalf("%s must be declared", name)
		}
	}
}
