package gateway

import (
	"testing"

	"github.com/zlxlabs/agent-remote-use/adapter/agentdevice/decl"
	"github.com/zlxlabs/agent-remote-use/proto"
)

// TestValidateResourceAdaptersSameAdapterMultipleResources：同一适配器名
// 下多份无冒号资源声明都要通过校验。C2 加 android-emu 时不再改这一处。
// 改回「按 Name 命中第一条就 break」会让 android-emu 子断言红。
func TestValidateResourceAdaptersSameAdapterMultipleResources(t *testing.T) {
	t.Parallel()
	g := &Gateway{decls: []proto.AdapterDecl{
		{Name: "agentdevice", Resource: "ios-sim", Actions: decl.Declaration.Actions},
		{Name: "agentdevice", Resource: "android-emu", Actions: decl.Declaration.Actions},
	}}
	err := g.validateResourceAdapters(map[string]string{
		"ios-sim":     "agentdevice",
		"android-emu": "agentdevice",
	})
	if err != nil {
		t.Fatalf("same adapter two resources: %v", err)
	}
	err = g.validateResourceAdapters(map[string]string{"not-declared": "agentdevice"})
	if err == nil {
		t.Fatal("undeclared resource must not match adapter agentdevice")
	}
}

func TestAgentDeviceDeclarationsIncludeAndroidResources(t *testing.T) {
	t.Parallel()
	found := map[string]bool{}
	for _, d := range declRegistry {
		if d.Name != "agentdevice" {
			continue
		}
		found[d.Resource] = true
	}
	for _, name := range []string{decl.ResourceIOSSim, decl.ResourceAndroidEmu, decl.ResourceAndroidPhone} {
		if !found[name] {
			t.Fatalf("gateway registry missing %s declaration", name)
		}
	}
	if found["agentdevice"] {
		t.Fatal("gateway registry still declares resource agentdevice")
	}
}
