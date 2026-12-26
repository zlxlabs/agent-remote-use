package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	echodecl "github.com/zlxlabs/agent-remote-use/adapter/echo/decl"
	webbridgedecl "github.com/zlxlabs/agent-remote-use/adapter/webbridge/decl"
	"github.com/zlxlabs/agent-remote-use/proto"
)

var (
	aruTestOnce sync.Once
	aruTestMu   sync.Mutex
	aruTestDir  string
	aruTestBin  string
	aruTestErr  error
)

func TestMain(m *testing.M) {
	code := m.Run()
	aruTestMu.Lock()
	dir := aruTestDir
	aruTestMu.Unlock()
	if dir != "" {
		_ = os.RemoveAll(dir)
	}
	cleanupGatewayTemplate()
	os.Exit(code)
}

func TestDeviceToolsAndCallsUsePerDeviceDeclarations(t *testing.T) {
	t.Parallel()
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
		{"device-a", agentA, declA.Name, "alpha", "beta", leaseA.ID + ".handle-secret"},
		{"device-b", agentB, declB.Name, "beta", "alpha", leaseB.ID + ".handle-secret"},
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

// declaredToolDescriptions 经 JSON 提取 decl 中每个动作的 description：
// 响应体是序列化边界，字面值比较必须用同一编码两侧的值。
func declaredToolDescriptions(t *testing.T, d proto.AdapterDecl) map[string]string {
	t.Helper()
	raw, err := json.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}
	var decoded struct {
		Actions []struct {
			Name        string `json:"name"`
			Description string `json:"description"`
		} `json:"Actions"`
	}
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	out := make(map[string]string, len(decoded.Actions))
	for _, action := range decoded.Actions {
		out[action.Name] = action.Description
	}
	return out
}

// deviceToolsDescriptions 是 device_tools 的下发契约：HTTP 响应体里每个
// tool 必须带非空 description，且与 decl 中的字面值相等；upload 的 schema
// 必须下发给 selector/files 的形状。改坏 routes_tools.go 的 description
// 输出或漏填某个动作的 decl.Description 都会红。
func TestDeviceToolsDescriptionsPassThroughHTTP(t *testing.T) {
	t.Parallel()
	h := startGateway(t)
	h.declareResources(t, "d1", "echo", "browser:webbridge:work")
	agent := h.createAgent(t, "d1:echo", "d1:browser:webbridge:work")

	for _, tc := range []struct {
		resource  string
		decl      proto.AdapterDecl
		checkName string
	}{
		{resource: "echo", decl: echodecl.Declaration, checkName: "echo"},
		{resource: "browser:webbridge:work", decl: webbridgedecl.Declaration, checkName: "upload"},
	} {
		raw := h.do(t, agent, http.MethodGet, "/v1/tools?device=d1&resource="+url.QueryEscape(tc.resource), nil, http.StatusOK)
		var listed struct {
			Tools []struct {
				Name        string         `json:"name"`
				Description string         `json:"description"`
				InputSchema map[string]any `json:"input_schema"`
			} `json:"tools"`
		}
		if err := json.Unmarshal(raw, &listed); err != nil {
			t.Fatalf("device tools %s response %s: %v", tc.resource, raw, err)
		}
		declared := declaredToolDescriptions(t, tc.decl)
		if len(listed.Tools) != len(declared) {
			t.Fatalf("%s tools=%d want %d (response=%s)", tc.resource, len(listed.Tools), len(declared), raw)
		}
		seen := make(map[string]bool, len(declared))
		for _, tool := range listed.Tools {
			want, ok := declared[tool.Name]
			if !ok {
				t.Fatalf("%s: undeclared tool %q in response %s", tc.resource, tool.Name, raw)
			}
			seen[tool.Name] = true
			if tool.Description == "" || tool.Description != want {
				t.Fatalf("%s/%s description=%q want decl %q", tc.resource, tool.Name, tool.Description, want)
			}
		}
		for name := range declared {
			if !seen[name] {
				t.Fatalf("%s: declared tool %q missing from response %s", tc.resource, name, raw)
			}
		}
		check, ok := declared[tc.checkName]
		if !ok || check == "" {
			t.Fatalf("%s: action %q must have a non-empty declared description, got %q", tc.resource, tc.checkName, check)
		}
	}

	// upload 的参数 schema 经真实 HTTP 响应下发：selector 与 files 都必填。
	raw := h.do(t, agent, http.MethodGet, "/v1/tools?device=d1&resource="+url.QueryEscape("browser:webbridge:work"), nil, http.StatusOK)
	var listed struct {
		Tools []struct {
			Name        string `json:"name"`
			InputSchema struct {
				Required []string `json:"required"`
			} `json:"input_schema"`
		} `json:"tools"`
	}
	if err := json.Unmarshal(raw, &listed); err != nil {
		t.Fatalf("device tools response %s: %v", raw, err)
	}
	for _, tool := range listed.Tools {
		if tool.Name != "upload" {
			continue
		}
		if len(tool.InputSchema.Required) != 2 || tool.InputSchema.Required[0] != "selector" || tool.InputSchema.Required[1] != "files" {
			t.Fatalf("upload input_schema.required=%v want [selector files] (response=%s)", tool.InputSchema.Required, raw)
		}
		break
	}

	// 全量：每个已注册声明的动作都必须填 description（漏填即红）。
	for _, d := range declRegistry {
		for name, description := range declaredToolDescriptions(t, d) {
			if strings.TrimSpace(description) == "" {
				t.Errorf("adapter %s action %s has empty description", d.Name, name)
			}
		}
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
		Type: "hello", ProtocolVersion: proto.ProtocolVersion, Device: device, InflightDispatchIDs: []string{},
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
	aruTestOnce.Do(func() {
		dir, err := os.MkdirTemp("", "aru-bin-")
		if err != nil {
			aruTestErr = err
			return
		}
		aruTestMu.Lock()
		aruTestDir = dir
		aruTestMu.Unlock()
		bin := filepath.Join(dir, "aru")
		cmd := exec.Command("go", "build", "-o", bin, "github.com/zlxlabs/agent-remote-use/cmd/aru")
		cmd.Env = append(os.Environ(), "CGO_ENABLED=0", "GOFLAGS=-buildvcs=false")
		if out, err := cmd.CombinedOutput(); err != nil {
			aruTestErr = fmt.Errorf("%s%w", out, err)
			return
		}
		aruTestBin = bin
	})
	if aruTestErr != nil {
		t.Fatalf("build aru test binary: %v", aruTestErr)
	}
	return aruTestBin
}

func runAruForTest(binary string, args ...string) ([]byte, error) {
	return exec.Command(binary, args...).CombinedOutput()
}
