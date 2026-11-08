package gateway

import (
	"context"
	"encoding/json"
	"net/http"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/zlxlabs/agent-remote-use/proto"
)

func TestDeviceToolsAndCallsUsePerDeviceDeclarations(t *testing.T) {
	h := startGateway(t)
	declA := proto.AdapterDecl{Name: "test-adapter-a", Resource: "browser:webbridge:*", Actions: []proto.ActionDecl{
		{Name: "alpha", Capability: "ui", FileFields: proto.FileFieldDecl{Input: []string{"source_a"}}},
		{Name: "shared", Capability: "raw"},
		{Name: "long", Capability: "exec"},
	}}
	declB := proto.AdapterDecl{Name: "test-adapter-b", Resource: "browser:webbridge:*", Actions: []proto.ActionDecl{
		{Name: "beta", Capability: "ui", FileFields: proto.FileFieldDecl{Output: []string{"result_b"}}},
		{Name: "shared", Capability: "ui"},
		{Name: "long", Capability: "ui", AuditPlainFields: []string{"argv"}},
	}}
	h.g.decls = append(h.g.decls, declA, declB)
	nodeA := h.addDevice(t, "device-a")
	nodeB := h.addDevice(t, "device-b")
	startFakeDeclarationNode(t, h, "device-a", nodeA, map[string]string{"browser:webbridge:work": declA.Name})
	startFakeDeclarationNode(t, h, "device-b", nodeB, map[string]string{"browser:webbridge:work": declB.Name})

	agentA := h.createAgentWithCaps(t, "", "device-a:browser:webbridge:work")
	agentB := h.createAgentWithCaps(t, "", "device-b:browser:webbridge:work")
	leaseA := h.insertLeaseForToken(t, agentA, "device-a", "browser:webbridge:work")
	leaseB := h.insertLeaseForToken(t, agentB, "device-b", "browser:webbridge:work")
	h.bindResourceAdapter(t, "device-a", "browser:webbridge:work", declA.Name)
	h.bindResourceAdapter(t, "device-b", "browser:webbridge:work", declB.Name)
	aru := buildAruForTest(t)

	for _, tc := range []struct {
		device, token, adapter, own, other, lease string
	}{
		{"device-a", agentA, declA.Name, "alpha", "beta", leaseA.ID},
		{"device-b", agentB, declB.Name, "beta", "alpha", leaseB.ID},
	} {
		out, err := runAruForTest(aru, "device", "tools", "--device", tc.device, "--resource", "browser:webbridge:work", "--gateway", h.url, "--token", tc.token)
		if err != nil {
			t.Fatalf("device tools %s: %v: %s", tc.device, err, out)
		}
		var listed struct {
			Adapter string `json:"adapter"`
			Tools   []struct {
				Name string `json:"name"`
			} `json:"tools"`
		}
		if err := json.Unmarshal(out, &listed); err != nil {
			t.Fatalf("device tools response %s: %v: %s", tc.device, err, out)
		}
		names := make(map[string]bool, len(listed.Tools))
		for _, tool := range listed.Tools {
			names[tool.Name] = true
		}
		if listed.Adapter != tc.adapter || !names[tc.own] || names[tc.other] {
			t.Fatalf("device tools %s=%s, adapter=%q own=%q other=%q", tc.device, out, listed.Adapter, tc.own, tc.other)
		}
		denied, err := runAruForTest(aru, "call", "--lease", tc.lease,
			"--resource", "browser:webbridge:work", "--tool", tc.other, "--params", `{}`, "--call-id", "other-"+tc.device,
			"--gateway", h.url, "--token", tc.token)
		if err == nil || !strings.Contains(string(denied), "unknown tool") {
			t.Fatalf("device %s accepted the other adapter's action: err=%v response=%s", tc.device, err, denied)
		}
	}

	if h.g.capabilityOf("device-a", "browser:webbridge:work", "shared") != "raw" || h.g.capabilityOf("device-b", "browser:webbridge:work", "shared") != "ui" {
		t.Fatal("same action did not retain its device-specific capability")
	}
	fieldsA, okA := h.g.fileFields("device-a", "browser:webbridge:work", "alpha")
	fieldsB, okB := h.g.fileFields("device-b", "browser:webbridge:work", "beta")
	if !okA || len(fieldsA.Input) != 1 || fieldsA.Input[0] != "source_a" || !okB || len(fieldsB.Output) != 1 || fieldsB.Output[0] != "result_b" {
		t.Fatalf("device-scoped file declarations: A=%+v/%v B=%+v/%v", fieldsA, okA, fieldsB, okB)
	}
	timeoutA, err := h.g.callTimeoutFor("device-a", "browser:webbridge:work", "long")
	if err != nil || timeoutA != proto.ExecCallTimeout {
		t.Fatalf("device-a call timeout=%s err=%v, want exec timeout %s", timeoutA, err, proto.ExecCallTimeout)
	}
	timeoutB, err := h.g.callTimeoutFor("device-b", "browser:webbridge:work", "long")
	if err != nil || timeoutB != h.g.callTimeout {
		t.Fatalf("device-b call timeout=%s err=%v, want default %s", timeoutB, err, h.g.callTimeout)
	}
	secretParams := json.RawMessage(`{"argv":["run"],"secrets":{"key":"sensitive"}}`)
	masked, err := h.g.auditParams("device-a", "browser:webbridge:work", "long", secretParams)
	if err != nil || strings.Contains(masked, "sensitive") || strings.Contains(masked, `"run"`) {
		t.Fatalf("device-a exec audit was not masked: err=%v params=%s", err, masked)
	}
	var deviceAFields map[string]json.RawMessage
	if err := json.Unmarshal([]byte(masked), &deviceAFields); err != nil {
		t.Fatalf("decode device-a audit params: %v: %s", err, masked)
	}
	var deviceAArgv string
	if err := json.Unmarshal(deviceAFields["argv"], &deviceAArgv); err != nil || !strings.HasPrefix(deviceAArgv, "hmac:") {
		t.Fatalf("device-a argv audit value=%q err=%v, want HMAC", deviceAArgv, err)
	}
	var deviceASecrets map[string]string
	if err := json.Unmarshal(deviceAFields["secrets"], &deviceASecrets); err != nil || len(deviceASecrets) != 1 || !strings.HasPrefix(deviceASecrets["key"], "hmac:") {
		t.Fatalf("device-a secrets audit values=%v err=%v, want per-value HMAC", deviceASecrets, err)
	}
	deviceB, err := h.g.auditParams("device-b", "browser:webbridge:work", "long", secretParams)
	if err != nil || strings.Contains(deviceB, "sensitive") {
		t.Fatalf("device-b UI audit did not honor its whitelist: err=%v params=%s", err, deviceB)
	}
	var deviceBFields map[string]json.RawMessage
	if err := json.Unmarshal([]byte(deviceB), &deviceBFields); err != nil {
		t.Fatalf("decode device-b audit params: %v: %s", err, deviceB)
	}
	var deviceBArgv []string
	if err := json.Unmarshal(deviceBFields["argv"], &deviceBArgv); err != nil || len(deviceBArgv) != 1 || deviceBArgv[0] != "run" {
		t.Fatalf("device-b whitelisted argv=%v err=%v, want [run]", deviceBArgv, err)
	}
	var deviceBSecret string
	if err := json.Unmarshal(deviceBFields["secrets"], &deviceBSecret); err != nil || !strings.HasPrefix(deviceBSecret, "hmac:") {
		t.Fatalf("device-b non-whitelisted secrets audit value=%q err=%v, want HMAC", deviceBSecret, err)
	}
}

func startFakeDeclarationNode(t *testing.T, h *harness, device, token string, resourceAdapters map[string]string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	wsURL := "ws" + strings.TrimPrefix(h.url, "http") + "/v1/node/ws"
	header := http.Header{"Authorization": []string{"Bearer " + token}}
	conn, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{HTTPHeader: header})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close(websocket.StatusNormalClosure, "test finished") })
	hello, err := json.Marshal(proto.WSMessage{
		Type: "hello", ProtocolVersion: proto.ProtocolVersion, Device: device,
		BootID: "boot_" + device, ResourceAdapters: resourceAdapters,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := conn.Write(ctx, websocket.MessageText, hello); err != nil {
		t.Fatal(err)
	}
	_, raw, err := conn.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var reply proto.WSMessage
	if err := json.Unmarshal(raw, &reply); err != nil {
		t.Fatal(err)
	}
	if reply.Type != "hello_ok" {
		t.Fatalf("node %s hello rejected: %+v", device, reply)
	}
}

func buildAruForTest(t *testing.T) string {
	t.Helper()
	binary := filepath.Join(t.TempDir(), "aru")
	cmd := exec.Command("go", "build", "-o", binary, "./cmd/aru")
	cmd.Dir = ".."
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build real aru binary: %v: %s", err, output)
	}
	return binary
}

func runAruForTest(binary string, args ...string) ([]byte, error) {
	return exec.Command(binary, args...).CombinedOutput()
}
