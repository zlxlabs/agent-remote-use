package node

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zlxlabs/agent-remote-use/adapter/agentdevice/agentdevicefake"
	"github.com/zlxlabs/agent-remote-use/adapter/agentdevice/decl"
	"github.com/zlxlabs/agent-remote-use/proto"
)

// agentdevice 节点注册的测试：照 adapter_cua_test.go 的写法挂在真实 attacher
// 注册表上。子进程路径（Start 版本闸）用 agentdevicefake 的 helper 进程模式
// （包装脚本 exec 本测试二进制，TestMain 命中标记环境变量后跑假 CLI）。

const agentdeviceTestdata = "../adapter/agentdevice/testdata/0.21.37"

func writeAgentDeviceJSON(t *testing.T, dir string, body any) {
	t.Helper()
	cfg, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "agentdevice.json"), cfg, 0o600); err != nil {
		t.Fatal(err)
	}
}

func iosSimConfig(lk agentdevicefake.Layout) map[string]any {
	return map[string]any{
		"bin": lk.Bin, "state_dir": lk.StateDir, "claims_dir": lk.ClaimsDir,
		"targets": []map[string]string{{
			"resource": decl.ResourceIOSSim, "platform": "ios", "udid": lk.Udid,
		}},
	}
}

// newAgentDeviceNode 构造一个挂在真实 attacher 注册表上的节点：dataDir 是
// 临时目录，agentdevice.json 按 opts 写入（nil 表示不写）。
func newAgentDeviceNode(t *testing.T, lk *agentdevicefake.Layout) *Node {
	t.Helper()
	dir := t.TempDir()
	if lk != nil {
		writeAgentDeviceJSON(t, dir, iosSimConfig(*lk))
	}
	n, err := New(Config{GatewayURL: "http://127.0.0.1:1", Token: "t", Device: "mac1", DataDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// startFakeVersion 布一套只应答 --version 的假 CLI，返回其安装位置。
func startFakeVersion(t *testing.T, fault string) agentdevicefake.Layout {
	t.Helper()
	return agentdevicefake.Start(t, agentdevicefake.Opts{
		Recordings: agentdeviceTestdata,
		Udid:       "UDIDTEST0001",
		StateDir:   filepath.Join(t.TempDir(), "state"),
		Steps:      []agentdevicefake.Step{{Dir: "00-version", Fault: fault}},
	})
}

func TestAttachAgentDeviceWhenConfigured(t *testing.T) {
	lk := startFakeVersion(t, "")
	n := newAgentDeviceNode(t, &lk)
	inv, ok := n.inv[decl.ResourceIOSSim]
	if !ok {
		t.Fatal("ios-sim invoker missing with agentdevice.json")
	}
	declarer, ok := inv.(declSource)
	if !ok || declarer.Decl().Name != "agentdevice" || declarer.Decl().Resource != decl.ResourceIOSSim {
		t.Fatalf("decl=%+v", declarer)
	}
	adapters := resourceAdaptersOf(n.inv)
	if adapters[decl.ResourceIOSSim] != "agentdevice" {
		t.Fatalf("resource_adapters=%v", adapters)
	}
	found := false
	for _, d := range n.cfg.Decls {
		if d.Resource == decl.ResourceIOSSim {
			found = true
		}
		if d.Resource == "agentdevice" {
			t.Fatalf("old resource name still declared: %+v", d)
		}
	}
	if !found {
		t.Fatalf("ios-sim decl missing from node cfg: %+v", n.cfg.Decls)
	}
}

func TestAttachAgentDeviceAbsentStaysUnmounted(t *testing.T) {
	n := newAgentDeviceNode(t, nil)
	if _, ok := n.inv[decl.ResourceIOSSim]; ok {
		t.Fatal("ios-sim must stay unmounted without agentdevice.json")
	}
	if _, ok := n.inv["agentdevice"]; ok {
		t.Fatal("agentdevice must stay unmounted without agentdevice.json")
	}
	adapters := resourceAdaptersOf(n.inv)
	if _, ok := adapters[decl.ResourceIOSSim]; ok {
		t.Fatalf("hello must not list ios-sim without agentdevice.json: %v", adapters)
	}
	for _, d := range n.cfg.Decls {
		if d.Resource == decl.ResourceIOSSim || d.Resource == "agentdevice" {
			t.Fatalf("agentdevice resource present: %+v", d)
		}
	}
}

func TestAttachAgentDeviceFailsFastOnBadConfig(t *testing.T) {
	dir := t.TempDir()
	writeAgentDeviceJSON(t, dir, map[string]any{
		"bin": "./relative", "state_dir": "/s", "claims_dir": "/c",
		"targets": []map[string]string{{"resource": "ios-sim", "platform": "ios", "udid": "u"}},
	})
	_, err := New(Config{GatewayURL: "http://127.0.0.1:1", Token: "t", Device: "mac1", DataDir: dir})
	if !proto.Is(err, proto.BAD_REQUEST) {
		t.Fatalf("relative bin err=%v want BAD_REQUEST", err)
	}
}

func TestAttachAgentDeviceRejectsOldConfigShape(t *testing.T) {
	dir := t.TempDir()
	writeAgentDeviceJSON(t, dir, map[string]string{
		"bin": "/opt/agent-device", "udid": "u", "state_dir": "/s", "claims_dir": "/c",
	})
	_, err := New(Config{GatewayURL: "http://127.0.0.1:1", Token: "t", Device: "mac1", DataDir: dir})
	if !proto.Is(err, proto.BAD_REQUEST) {
		t.Fatalf("old shape err=%v want BAD_REQUEST", err)
	}
}

// TestAgentDeviceStartVersionGate：节点启动经适配器生命周期跑版本闸——
// --version 等于钉死版本才通过；不符时节点仍可启动，但该资源报 TOOL_UNAVAILABLE。
// 改坏 attachAgentDevice 的挂载或 startAdapters 对 Start 错误的资源标记会让测试红。
func TestAgentDeviceStartVersionGate(t *testing.T) {
	t.Run("pinned version passes", func(t *testing.T) {
		lk := startFakeVersion(t, "")
		n := newAgentDeviceNode(t, &lk)
		if err := n.startAdapters(); err != nil {
			t.Fatalf("startAdapters: %v", err)
		}
		if err := n.closeAdapters(); err != nil {
			t.Fatalf("closeAdapters: %v", err)
		}
	})
	t.Run("version mismatch limits failure to resource", func(t *testing.T) {
		lk := startFakeVersion(t, "wrong-version")
		n := newAgentDeviceNode(t, &lk)
		if err := n.startAdapters(); err != nil {
			t.Fatalf("startAdapters: %v", err)
		}
		err := n.checkDeviceReady(decl.ResourceIOSSim)
		if !proto.Is(err, proto.TOOL_UNAVAILABLE) || !strings.Contains(err.Error(), "agent-device version mismatch") {
			t.Fatalf("resource readiness err=%v want TOOL_UNAVAILABLE with version mismatch", err)
		}
		items := n.statusMessage().ResourceReadiness
		if len(items) != 1 || items[0].Resource != decl.ResourceIOSSim || items[0].Ready || !strings.Contains(items[0].Reason, "version mismatch") {
			t.Fatalf("status during cooldown=%+v; want ios-sim unready", items)
		}
		caps := agentdevicefake.ReadCaptures(t, lk)
		if len(caps) != 1 || len(caps[0].Argv) != 1 || caps[0].Argv[0] != "--version" {
			t.Fatalf("startup, call admission and status spawned extra checks: %+v", caps)
		}
	})
}

// TestAgentDeviceSessionBinderInjectsLeaseSession：调用方传入
// session/udid/state-dir 被拒；正常参数注入 aru-<租约ID>。
func TestAgentDeviceSessionBinderInjectsLeaseSession(t *testing.T) {
	lk := startFakeVersion(t, "")
	n := newAgentDeviceNode(t, &lk)
	inv, ok := n.inv[decl.ResourceIOSSim]
	if !ok {
		t.Fatal("ios-sim invoker missing")
	}
	for _, p := range []string{
		`{"session":"stolen"}`, `{"udid":"evil"}`, `{"serial":"evil"}`,
		`{"platform":"android"}`, `{"state-dir":"/tmp/evil"}`,
	} {
		if _, err := bindSession(inv, decl.ResourceIOSSim, []byte(p), "l_9"); !proto.Is(err, proto.BAD_REQUEST) {
			t.Fatalf("bindSession(%s) err=%v want BAD_REQUEST", p, err)
		}
	}
	bound, err := bindSession(inv, decl.ResourceIOSSim, []byte(`{"ms":10}`), "l_9")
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
