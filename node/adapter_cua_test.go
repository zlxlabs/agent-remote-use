package node

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/zlxlabs/agent-remote-use/proto"
)

// newCuaNode 构造一个挂在真实 attacher 注册表上的节点：dataDir 是临时目录，
// cuaBody 为空表示不写 cua.json。
func newCuaNode(t *testing.T, cuaBody string) *Node {
	t.Helper()
	dir := t.TempDir()
	bin := filepath.Join(t.TempDir(), "cua-driver")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if cuaBody != "" {
		body := cuaBody
		if body == "ok" {
			body = `{"bin":"` + bin + `","socket":"/tmp/cua.sock","version":"0.41.2"}`
		}
		if err := os.WriteFile(filepath.Join(dir, "cua.json"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	n, err := New(Config{GatewayURL: "http://127.0.0.1:1", Token: "t", Device: "mac1", DataDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func TestAttachCuaTakesDesktopWhenConfigured(t *testing.T) {
	n := newCuaNode(t, "ok")
	inv, ok := n.inv["desktop"]
	if !ok {
		t.Fatal("desktop invoker missing with cua.json")
	}
	declarer, ok := inv.(declSource)
	if !ok || declarer.Decl().Name != "cua" || declarer.Decl().Resource != "desktop" {
		t.Fatalf("decl=%+v", declarer)
	}
	if n.cfg.Probe == nil || n.cfg.Probe.DesktopHealth == nil {
		t.Fatal("probe must carry cua desktop health")
	}
	adapters := resourceAdaptersOf(n.inv)
	if adapters["desktop"] != "cua" {
		t.Fatalf("resource_adapters=%v", adapters)
	}
	// Decls 汇总（回收中止分支读它）应带 cua 声明且只有 desktop 一份资源。
	resources := make(map[string]bool)
	for _, decl := range n.cfg.Decls {
		resources[decl.Resource] = true
	}
	if len(n.cfg.Decls) != len(resources) {
		t.Fatalf("decls=%v", n.cfg.Decls)
	}
}

func TestAttachCuaAbsentLeavesDesktopUnmounted(t *testing.T) {
	n := newCuaNode(t, "")
	if _, ok := n.inv["desktop"]; ok {
		t.Fatal("desktop must stay unmounted without cua.json and without agent-desktop binary")
	}
	for _, decl := range n.cfg.Decls {
		if decl.Resource == "desktop" {
			t.Fatalf("desktop decl present: %+v", decl)
		}
	}
}

func TestAttachCuaFailsFastOnBadConfig(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "cua.json"), []byte(`{"bin":"./relative","version":"0.41.2"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := New(Config{GatewayURL: "http://127.0.0.1:1", Token: "t", Device: "mac1", DataDir: dir})
	if !proto.Is(err, proto.BAD_REQUEST) {
		t.Fatalf("relative bin err=%v", err)
	}
}

func TestCuaSessionBinderInjectsLeaseSession(t *testing.T) {
	n := newCuaNode(t, "ok")
	inv, ok := n.inv["desktop"]
	if !ok {
		t.Fatal("desktop invoker missing")
	}
	if _, err := bindSession(inv, "desktop", []byte(`{"session":"stolen","pid":1}`), "l_9"); !proto.Is(err, proto.BAD_REQUEST) {
		t.Fatalf("agent session err=%v", err)
	}
	bound, err := bindSession(inv, "desktop", []byte(`{"pid":1}`), "l_9")
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(bound, &m); err != nil {
		t.Fatal(err)
	}
	if string(m["session"]) != `"aru-l_9"` {
		t.Fatalf("session=%s", m["session"])
	}
}
