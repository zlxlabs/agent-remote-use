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

func TestAttachCuaTakesDesktopCuaWhenConfigured(t *testing.T) {
	n := newCuaNode(t, "ok")
	inv, ok := n.inv["desktop:cua"]
	if !ok {
		t.Fatal("desktop:cua invoker missing with cua.json")
	}
	declarer, ok := inv.(declSource)
	if !ok || declarer.Decl().Name != "cua" || declarer.Decl().Resource != "desktop:cua" {
		t.Fatalf("decl=%+v", declarer)
	}
	if _, ok := n.inv["desktop:agent-desktop"]; ok {
		t.Fatal("cua must not occupy desktop")
	}
	if n.cfg.Probe != nil && n.cfg.Probe.DesktopHealth != nil {
		t.Fatal("cua must not write device-level DesktopHealth")
	}
	adapters := resourceAdaptersOf(n.inv)
	if adapters["desktop:cua"] != "cua" {
		t.Fatalf("resource_adapters=%v", adapters)
	}
	if _, ok := adapters["desktop:agent-desktop"]; ok {
		t.Fatalf("desktop must stay off hello without agent-desktop: %v", adapters)
	}
}

func TestAttachCuaAbsentLeavesDesktopUnmounted(t *testing.T) {
	n := newCuaNode(t, "")
	if _, ok := n.inv["desktop:agent-desktop"]; ok {
		t.Fatal("desktop must stay unmounted without cua.json and without agent-desktop binary")
	}
	if _, ok := n.inv["desktop:cua"]; ok {
		t.Fatal("desktop:cua must stay unmounted without cua.json")
	}
	adapters := resourceAdaptersOf(n.inv)
	if _, ok := adapters["desktop:cua"]; ok {
		t.Fatalf("hello must not list desktop:cua without cua.json: %v", adapters)
	}
	for _, decl := range n.cfg.Decls {
		if decl.Resource == "desktop:agent-desktop" || decl.Resource == "desktop:cua" {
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
	inv, ok := n.inv["desktop:cua"]
	if !ok {
		t.Fatal("desktop:cua invoker missing")
	}
	if _, err := bindSession(inv, "desktop:cua", []byte(`{"session":"stolen","pid":1}`), "l_9"); !proto.Is(err, proto.BAD_REQUEST) {
		t.Fatalf("agent session err=%v", err)
	}
	bound, err := bindSession(inv, "desktop:cua", []byte(`{"pid":1}`), "l_9")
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

func TestAttachCuaAndDesktopCoexist(t *testing.T) {
	dir := t.TempDir()
	cuaBin := filepath.Join(t.TempDir(), "cua-driver")
	if err := os.WriteFile(cuaBin, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	desktopBin := filepath.Join(t.TempDir(), "agent-desktop")
	if err := os.WriteFile(desktopBin, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	body := `{"bin":"` + cuaBin + `","socket":"/tmp/cua.sock","version":"0.41.2"}`
	if err := os.WriteFile(filepath.Join(dir, "cua.json"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	n, err := New(Config{
		GatewayURL: "http://127.0.0.1:1", Token: "t", Device: "mac1",
		DataDir: dir, DesktopBin: desktopBin,
	})
	if err != nil {
		t.Fatal(err)
	}
	adapters := resourceAdaptersOf(n.inv)
	if adapters["desktop:agent-desktop"] != "desktop" || adapters["desktop:cua"] != "cua" {
		t.Fatalf("resource_adapters=%v", adapters)
	}
	if n.cfg.Probe == nil || n.cfg.Probe.DesktopHealth == nil {
		t.Fatal("coexist must keep agent-desktop DesktopHealth")
	}
}

type cuaHealthInv struct{ err error }

func (c cuaHealthInv) Invoke(string, []byte) ([]byte, error) { return nil, nil }
func (c cuaHealthInv) Health() error                         { return c.err }
func (c cuaHealthInv) Decl() proto.AdapterDecl {
	return proto.AdapterDecl{Name: "cua", Resource: "desktop:cua"}
}

func TestDesktopBackendHealthIsIndependent(t *testing.T) {
	cuaFail := proto.NewError(proto.TOOL_UNAVAILABLE, "cua-driver version mismatch")
	n, err := New(Config{
		GatewayURL: "http://127.0.0.1:1", Token: "t", Device: "mac1",
		Probe:    &Probe{DesktopHealth: func() error { return proto.NewError(proto.TOOL_UNAVAILABLE, "surface_read") }},
		Adapters: map[string]Invoker{"desktop:cua": cuaHealthInv{}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := n.checkDeviceReady("desktop:agent-desktop"); err == nil || !proto.Is(err, proto.TOOL_UNAVAILABLE) {
		t.Fatalf("desktop err=%v", err)
	}
	if err := n.checkDeviceReady("desktop:cua"); err != nil {
		t.Fatalf("desktop:cua should stay ready when only agent-desktop fails: %v", err)
	}

	n2, err := New(Config{
		GatewayURL: "http://127.0.0.1:1", Token: "t", Device: "mac1",
		Probe:    &Probe{SessionState: func() (sessionState, error) { return sessionState{ID: 1, Interactive: true}, nil }},
		Adapters: map[string]Invoker{"desktop:cua": cuaHealthInv{err: cuaFail}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := n2.checkDeviceReady("desktop:agent-desktop"); err != nil {
		t.Fatalf("desktop should stay ready when only cua fails: %v", err)
	}
	if err := n2.checkDeviceReady("desktop:cua"); err == nil || !proto.Is(err, proto.TOOL_UNAVAILABLE) {
		t.Fatalf("desktop:cua err=%v", err)
	}
}
