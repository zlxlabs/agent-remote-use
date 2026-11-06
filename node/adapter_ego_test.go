package node

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zlxlabs/agent-remote-use/adapter/ego"
	egodecl "github.com/zlxlabs/agent-remote-use/adapter/ego/decl"
	"github.com/zlxlabs/agent-remote-use/adapter/webbridge"
	"github.com/zlxlabs/agent-remote-use/proto"
)

func TestEgoAttachesOnlyWithExecAndRejectsWebBridgeNameCollision(t *testing.T) {
	dir := t.TempDir()
	writeEgoNodeConfigs(t, dir, "ego-only", "work")
	withoutExec, err := New(Config{GatewayURL: "http://127.0.0.1:1", Token: "t", Device: "mac1", DataDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	if declarer, ok := withoutExec.inv["browser:work"].(declSource); !ok || declarer.Decl().Name != "webbridge" {
		t.Fatalf("exec-disabled WebBridge adapter=%T", withoutExec.inv["browser:work"])
	}
	if _, ok := withoutExec.inv["browser:ego-only"]; ok {
		t.Fatal("ego profile registered when exec is disabled")
	}
	writeEgoNodeConfigs(t, dir, "work", "work")
	if _, err := New(Config{GatewayURL: "http://127.0.0.1:1", Token: "t", Device: "mac1", DataDir: dir}); err == nil {
		t.Fatal("same-name profiles did not fail when ego exec is disabled")
	}
	if _, err := New(Config{GatewayURL: "http://127.0.0.1:1", Token: "t", Device: "mac1", DataDir: dir, AllowExec: true}); err == nil {
		t.Fatal("same-name ego and WebBridge profiles did not fail node startup")
	}
}

func TestEgoRunScriptTraversesNodePipelineWithoutSessionInjection(t *testing.T) {
	dir := t.TempDir()
	writeEgoNodeConfigs(t, dir, "work", "")
	app, _ := filepath.Abs("../adapter/ego/testdata/fake_app.sh")
	cli, _ := filepath.Abs("../adapter/ego/testdata/fake_cli.sh")
	for _, path := range []string{app, cli} {
		if err := os.Chmod(path, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	paths := map[string]string{
		"app": filepath.Join(dir, "app.argv"), "cli": filepath.Join(dir, "cli.argv"),
		"stdin": filepath.Join(dir, "cli.stdin"),
	}
	t.Setenv("EGO_APP_ARGV", paths["app"])
	t.Setenv("EGO_CLI_ARGV", paths["cli"])
	t.Setenv("EGO_CLI_STDIN", paths["stdin"])
	t.Setenv("EGO_READY_MARKER", filepath.Join(dir, "ready.marker"))
	t.Setenv("EGO_FAKE_PROFILE_DIR", filepath.Join(dir, ego.ProfilesDir, "work"))
	outputPath := filepath.Join(dir, "leases", "L1", "out", "output")
	t.Setenv("EGO_FAKE_OUTPUT_PATH", outputPath)
	t.Setenv("EGO_CLI_MODE", "")
	if err := os.MkdirAll(filepath.Join(dir, ego.TemplateDir), 0o700); err != nil {
		t.Fatal(err)
	}
	fg := newFakeGateway(t)
	fg.setFile([]byte("uploaded-ego-file"), "asset.bin")
	n, err := New(Config{GatewayURL: fg.srv.URL, Token: "t", Device: "mac1", DataDir: dir, AllowExec: true})
	if err != nil {
		t.Fatal(err)
	}
	adapter, ok := n.inv["browser:work"].(*ego.Adapter)
	if !ok {
		t.Fatalf("attached browser adapter=%T, want ego", n.inv["browser:work"])
	}
	n.applyLease(proto.WSMessage{Type: proto.WSLeaseUpdate, Op: "grant", Lease: &proto.LeaseWire{
		ID: "L1", Device: "mac1", Resources: []string{"browser:work"}, RemainingSeconds: 60,
	}})
	got := n.handleCall(proto.WSMessage{
		CallID: "call-ego", DispatchID: "dispatch-ego", LeaseID: "L1", Resource: "browser:work",
		Tool: "run_script", Params: json.RawMessage(`{"script":"console.log('node pipeline')","files":["aru-file:f_test"],"output":null}`),
	})
	if got.Status != proto.CallSucceeded {
		t.Fatalf("run_script result=%+v", got)
	}
	stdin, err := os.ReadFile(paths["stdin"])
	if err != nil {
		t.Fatal(err)
	}
	inputPath := filepath.Join(dir, "leases", "L1", "files", "f_test", "asset.bin")
	if !strings.Contains(string(stdin), `"files":["`+inputPath+`"]`) || !strings.Contains(string(stdin), `"output":"`+outputPath+`"`) || strings.Contains(string(stdin), `"session"`) || !strings.HasSuffix(string(stdin), "console.log('node pipeline')") {
		t.Fatalf("actual ego stdin=%q", stdin)
	}
	fg.mu.Lock()
	artifacts := append([]artifactReq(nil), fg.artifacts...)
	fg.mu.Unlock()
	if len(artifacts) != 1 || artifacts[0].name != "output" || string(artifacts[0].body) != "ego-output-bytes" {
		t.Fatalf("ego output artifact=%+v", artifacts)
	}
	var result struct {
		Output string `json:"output"`
	}
	if err := json.Unmarshal(got.Result, &result); err != nil || result.Output != "f_art_1" {
		t.Fatalf("output result=%q err=%v raw=%s", result.Output, err, got.Result)
	}
	bad := n.handleCall(proto.WSMessage{
		CallID: "call-ego-output-reject", DispatchID: "dispatch-ego-output-reject", LeaseID: "L1", Resource: "browser:work",
		Tool: "run_script", Params: json.RawMessage(`{"script":"do not run","output":"/tmp/agent-controlled"}`),
	})
	if bad.Status != proto.CallFailed || !strings.HasPrefix(bad.Error, proto.INVALID_FILE_REF) {
		t.Fatalf("Agent-supplied output path was not rejected: %+v", bad)
	}
	if err := adapter.CleanupSession("L1", "browser:work"); err != nil {
		t.Fatal(err)
	}
}

func TestEgoCleanupFailureQuarantinesBrowserResource(t *testing.T) {
	n, err := New(Config{
		GatewayURL: "http://127.0.0.1:1", Token: "t", Device: "mac1",
		Adapters: map[string]Invoker{"browser:work": egoCleanupFailureInvoker{}},
	})
	if err != nil {
		t.Fatal(err)
	}
	n.applyLease(proto.WSMessage{Type: proto.WSLeaseUpdate, Op: "grant", Lease: &proto.LeaseWire{
		ID: "L1", Device: "mac1", Resources: []string{"browser:work"}, RemainingSeconds: 60,
	}})
	result := make(chan proto.WSMessage, 1)
	n.runReclaim(proto.WSMessage{Type: proto.WSReclaim, LeaseID: "L1", Device: "mac1",
		Resources: []string{"browser:work"}, Reason: proto.ReclaimRelease}, func(msg proto.WSMessage) error {
		result <- msg
		return nil
	})
	if got := <-result; got.Status != proto.ReclaimOK || len(got.FailedResources) != 1 || got.FailedResources[0] != "browser:work" || !strings.Contains(got.Error, "cleanup failed") {
		t.Fatalf("ego cleanup result=%+v, want browser failure reported for quarantine", got)
	}
}

type egoCleanupFailureInvoker struct{}

func (egoCleanupFailureInvoker) Invoke(string, []byte) ([]byte, error) { return nil, nil }
func (egoCleanupFailureInvoker) Decl() proto.AdapterDecl {
	decl := egodecl.Declaration
	decl.Resource = "browser:work"
	return decl
}
func (egoCleanupFailureInvoker) CleanupSession(string, string) error {
	return errors.New("cleanup failed")
}

func TestSessionBinderFollowsActualAdapterDeclaration(t *testing.T) {
	dir := t.TempDir()
	app, _ := filepath.Abs("../adapter/ego/testdata/fake_app.sh")
	cli, _ := filepath.Abs("../adapter/ego/testdata/fake_cli.sh")
	egoAdapter, err := ego.New(ego.Config{DataDir: dir, Profile: ego.Profile{Name: "work", App: app, CLI: cli}})
	if err != nil {
		t.Fatal(err)
	}
	params := []byte(`{"script":"1"}`)
	bound, err := bindSession(egoAdapter, "browser:work", params, "L1")
	if err != nil || string(bound) != string(params) {
		t.Fatalf("ego params were session-bound: %s err=%v", bound, err)
	}
	webAdapter, err := webbridge.New(webbridge.Config{DataDir: dir, Profile: webbridge.Profile{Name: "work", Command: "/bin/true"}})
	if err != nil {
		t.Fatal(err)
	}
	bound, err = bindSession(webAdapter, "browser:work", []byte(`{}`), "L1")
	if err != nil || !strings.Contains(string(bound), `"session":"L1:work"`) {
		t.Fatalf("WebBridge session was not injected: %s err=%v", bound, err)
	}
}

func writeEgoNodeConfigs(t *testing.T, dir, egoName, webName string) {
	t.Helper()
	app, _ := filepath.Abs("../adapter/ego/testdata/fake_app.sh")
	cli, _ := filepath.Abs("../adapter/ego/testdata/fake_cli.sh")
	profiles := []ego.Profile{}
	if egoName != "" {
		profiles = append(profiles, ego.Profile{Name: egoName, App: app, CLI: cli})
	}
	b, err := json.Marshal(profiles)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ego.ConfigFile), b, 0o600); err != nil {
		t.Fatal(err)
	}
	if webName != "" {
		b, err = json.Marshal(map[string]any{"profiles": []webbridge.Profile{{Name: webName, Port: 0, Command: "/bin/true"}}})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, webbridge.ConfigFile), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
}
