package node

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/zlxlabs/agent-remote-use/adapter/ego"
	egodecl "github.com/zlxlabs/agent-remote-use/adapter/ego/decl"
	execdecl "github.com/zlxlabs/agent-remote-use/adapter/exec/decl"
	"github.com/zlxlabs/agent-remote-use/adapter/webbridge"
	"github.com/zlxlabs/agent-remote-use/proto"
)

func TestEgoOutputFilesRoundTripViaNode(t *testing.T) {
	dir := t.TempDir()
	app, err := filepath.Abs("../adapter/ego/testdata/fake_app.sh")
	if err != nil {
		t.Fatal(err)
	}
	originalCLI, err := filepath.Abs("../adapter/ego/testdata/fake_cli.sh")
	if err != nil {
		t.Fatal(err)
	}
	cli := filepath.Join(dir, "cli")
	script := `#!/bin/sh
if [ "$1" = "--version" ]; then exec "$EGO_ORIGINAL_CLI" "$@"; fi
input=$(cat)
case "$input" in
  *OUTPUT_BYTES_FIXTURE*) cat "$EGO_TEST_STDOUT"; cat "$EGO_TEST_STDERR" >&2 ;;
  *) printf '%s' "$input" | "$EGO_ORIGINAL_CLI" "$@" ;;
esac
`
	if err := os.WriteFile(cli, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	stdout := append(bytes.Repeat([]byte{'a'}, execdecl.StreamCap-1), []byte("测-out")...)
	stderr := append(bytes.Repeat([]byte{'b'}, execdecl.StreamCap-1), []byte("测-err")...)
	for name, payload := range map[string][]byte{"stdout": stdout, "stderr": stderr} {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, payload, 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("EGO_TEST_"+strings.ToUpper(name), path)
	}
	t.Setenv("EGO_ORIGINAL_CLI", originalCLI)
	t.Setenv("EGO_APP_ARGV", filepath.Join(dir, "app.argv"))
	t.Setenv("EGO_CLI_ARGV", filepath.Join(dir, "cli.argv"))
	t.Setenv("EGO_CLI_STDIN", filepath.Join(dir, "cli.stdin"))
	t.Setenv("EGO_FAKE_PROFILE_DIR", filepath.Join(dir, ego.ProfilesDir, "work"))
	t.Setenv("EGO_CLI_MODE", "")
	if err := os.MkdirAll(filepath.Join(dir, ego.TemplateDir), 0o700); err != nil {
		t.Fatal(err)
	}
	profiles, err := json.Marshal([]ego.Profile{{Name: "work", App: app, CLI: cli}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ego.ConfigFile), profiles, 0o600); err != nil {
		t.Fatal(err)
	}
	fg := newFakeGateway(t)
	n, err := New(Config{GatewayURL: fg.srv.URL, Token: "t", Device: "mac1", DataDir: dir, AllowExec: true})
	if err != nil {
		t.Fatal(err)
	}
	const resource = "browser:ego:work"
	slot := n.inv[resource].(*ego.Slot)
	t.Cleanup(func() {
		if err := slot.CleanupSession("L1", resource); err != nil {
			t.Error(err)
		}
	})
	n.applyLease(proto.WSMessage{Op: "grant", Lease: &proto.LeaseWire{ID: "L1", Device: "mac1", Resources: []string{resource}, RemainingMillis: 60_000, Seq: 1}})
	got := n.handleCall(proto.WSMessage{CallID: "c_bytes", DispatchID: "d_bytes", LeaseID: "L1", Resource: resource, Tool: "run_script", Params: json.RawMessage(`{"script":"OUTPUT_BYTES_FIXTURE"}`)})
	if got.Status != proto.CallSucceeded {
		t.Fatalf("call=%+v", got)
	}
	fg.mu.Lock()
	artifacts := append([]artifactReq(nil), fg.artifacts...)
	results := append([][]byte(nil), fg.results...)
	fg.mu.Unlock()
	var ref struct {
		ResultFile string `json:"result_file"`
	}
	if err := json.Unmarshal(got.Result, &ref); err != nil || ref.ResultFile != "f_res_1" {
		t.Fatalf("large result reference=%s err=%v", got.Result, err)
	}
	if len(results) != 1 {
		t.Fatalf("result upload count=%d", len(results))
	}
	var result map[string]any
	if err := json.Unmarshal(results[0], &result); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(results[0]), dir) {
		t.Fatal("result exposed local path")
	}
	want := map[string][]byte{"stdout_overflow": stdout[execdecl.StreamCap:], "stderr_overflow": stderr[execdecl.StreamCap:], "stdout_file": stdout, "stderr_file": stderr}
	if len(artifacts) != len(want) {
		t.Fatalf("artifact count=%d want=%d", len(artifacts), len(want))
	}
	for i, artifact := range artifacts {
		field := strings.TrimPrefix(artifact.name, "ego_")
		payload, ok := want[field]
		if !ok || !bytes.Equal(artifact.body, payload) {
			t.Errorf("artifact %q bytes mismatch", artifact.name)
		}
		if result[field] != fmt.Sprintf("f_art_%d", i+1) {
			t.Errorf("result %s=%v", field, result[field])
		}
		delete(want, field)
	}
	if len(want) != 0 {
		t.Errorf("missing artifact count: %d", len(want))
	}
}

func TestEgoAttachesOnlyWithExecAndSharesProfileNameWithWebBridge(t *testing.T) {
	dir := t.TempDir()
	writeEgoNodeConfigs(t, dir, "ego-only", "work")
	withoutExec, err := New(Config{GatewayURL: "http://127.0.0.1:1", Token: "t", Device: "mac1", DataDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	if declarer, ok := withoutExec.inv["browser:webbridge:work"].(declSource); !ok || declarer.Decl().Name != "webbridge" {
		t.Fatalf("exec-disabled WebBridge adapter=%T", withoutExec.inv["browser:webbridge:work"])
	}
	if _, ok := withoutExec.inv["browser:ego:ego-only"]; ok {
		t.Fatal("ego profile registered when exec is disabled")
	}
	writeEgoNodeConfigs(t, dir, "work", "work")
	same, err := New(Config{GatewayURL: "http://127.0.0.1:1", Token: "t", Device: "mac1", DataDir: dir, AllowExec: true})
	if err != nil {
		t.Fatal(err)
	}
	web, ok := same.inv["browser:webbridge:work"].(declSource)
	if !ok || web.Decl().Name != "webbridge" {
		t.Fatalf("shared profile WebBridge adapter=%T", same.inv["browser:webbridge:work"])
	}
	egoSlot, ok := same.inv["browser:ego:work"].(declSource)
	if !ok || egoSlot.Decl().Name != "ego" {
		t.Fatalf("shared profile ego adapter=%T", same.inv["browser:ego:work"])
	}
}

func TestEgoRunScriptTraversesNodePipelineWithoutSessionInjection(t *testing.T) {
	dir := t.TempDir()
	writeEgoNodeConfigs(t, dir, "work", "")
	paths := map[string]string{
		"app": filepath.Join(dir, "app.argv"), "cli": filepath.Join(dir, "cli.argv"),
		"stdin": filepath.Join(dir, "cli.stdin"),
	}
	t.Setenv("EGO_APP_ARGV", paths["app"])
	t.Setenv("EGO_CLI_ARGV", paths["cli"])
	t.Setenv("EGO_CLI_STDIN", paths["stdin"])
	t.Setenv("EGO_READY_MARKER", filepath.Join(dir, "ready.marker"))
	t.Setenv("EGO_FAKE_PROFILE_DIR", filepath.Join(dir, ego.ProfilesDir, "work"))
	outputPath := filepath.Join(dir, "leases", "L1", "out", "dispatch-ego", "output")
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
	adapter, ok := n.inv["browser:ego:work"].(*ego.Slot)
	if !ok {
		t.Fatalf("attached browser adapter=%T, want ego", n.inv["browser:ego:work"])
	}
	n.applyLease(proto.WSMessage{Type: proto.WSLeaseUpdate, Op: "grant", Lease: &proto.LeaseWire{
		ID: "L1", Device: "mac1", Resources: []string{"browser:ego:work"}, RemainingMillis: 60_000, Seq: 1,
	}})
	got := n.handleCall(proto.WSMessage{
		CallID: "call-ego", DispatchID: "dispatch-ego", LeaseID: "L1", Resource: "browser:ego:work",
		Tool: "run_script", Params: json.RawMessage(`{"script":"console.log('node pipeline')","files":["aru-file:f_test"],"output":null,"lease_id":"forged-lease","dispatch_id":"forged-dispatch","lease_dir":"/tmp/forged"}`),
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
		CallID: "call-ego-output-reject", DispatchID: "dispatch-ego-output-reject", LeaseID: "L1", Resource: "browser:ego:work",
		Tool: "run_script", Params: json.RawMessage(`{"script":"do not run","output":"/tmp/agent-controlled"}`),
	})
	if bad.Status != proto.CallFailed || !strings.HasPrefix(bad.Error, proto.INVALID_FILE_REF) {
		t.Fatalf("Agent-supplied output path was not rejected: %+v", bad)
	}
	if err := adapter.CleanupSession("L1", "browser:ego:work"); err != nil {
		t.Fatal(err)
	}
}

func TestEgoStartupFailureLogsNodeCallIdentity(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("Unix PID record recovery")
	}
	dir := t.TempDir()
	writeEgoNodeConfigs(t, dir, "work", "")
	profileDir := filepath.Join(dir, ego.ProfilesDir, "work")
	t.Setenv("EGO_APP_ARGV", filepath.Join(dir, "app.argv"))
	t.Setenv("EGO_CLI_ARGV", filepath.Join(dir, "cli.argv"))
	t.Setenv("EGO_CLI_STDIN", filepath.Join(dir, "cli.stdin"))
	t.Setenv("EGO_FAKE_PROFILE_DIR", profileDir)
	t.Setenv("EGO_CLI_MODE", "")
	if err := os.MkdirAll(filepath.Join(dir, ego.TemplateDir), 0o700); err != nil {
		t.Fatal(err)
	}
	const resource = "browser:ego:work"
	cfg := Config{GatewayURL: "http://127.0.0.1:1", Token: "t", Device: "actual-device", DataDir: dir, AllowExec: true}
	grant := proto.WSMessage{Op: "grant", Lease: &proto.LeaseWire{ID: "L1", Device: cfg.Device, Resources: []string{resource}, RemainingMillis: 60_000, Seq: 1}}
	producer, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := producer.inv[resource].(*ego.Slot).Close(); err != nil {
			t.Error(err)
		}
	})
	producer.applyLease(grant)
	msg := proto.WSMessage{CallID: "warm", DispatchID: "d_warm", LeaseID: "L1", Resource: resource, Tool: "run_script",
		Params: json.RawMessage(`{"script":"console.log('warm')"}`)}
	if got := producer.handleCall(msg); got.Status != proto.CallSucceeded {
		t.Fatalf("PID record producer: %+v", got)
	}
	pidPath := filepath.Join(profileDir, "aru-ego.pid")
	record, err := os.ReadFile(pidPath)
	if err != nil {
		t.Fatal(err)
	}
	fields := strings.Fields(string(record))
	if len(fields) != 2 {
		t.Fatalf("producer PID record = %q, want PID and start time", record)
	}
	// Keep the real producer's live PID and argv, but model a stale start time.
	if err := os.WriteFile(pidPath, []byte(fields[0]+" stale-start\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	n, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	n.applyLease(grant)
	msg.CallID, msg.DispatchID, msg.Device = "actual-call", "d_startup", "frame-device"
	msg.Params = json.RawMessage(`{"script":"must not run","call_id":"forged-call","device":"forged-device"}`)

	var logs bytes.Buffer
	oldOutput := log.Writer()
	log.SetOutput(&logs)
	defer log.SetOutput(oldOutput)
	got := n.handleCall(msg)
	const reason = "orphan process start time does not match record"
	if got.Status != proto.CallFailed || got.Error != "TOOL_UNAVAILABLE: ego orphan PID recovery failed: "+reason {
		t.Errorf("startup result=%+v, want only the fixed startup reason", got)
	}
	wantLog := `call_id=actual-call lease_id=L1 device=actual-device ego_process_startup_failed dispatch_id="d_startup" pid=` + fields[0] + ` error="` + reason + `"`
	if !strings.Contains(logs.String(), wantLog+"\n") {
		t.Errorf("missing startup diagnostic %q in %q", wantLog, logs.String())
	}
}

func TestEgoCancelBetweenStartGateAndHandleRegistration(t *testing.T) {
	dir := t.TempDir()
	writeEgoNodeConfigs(t, dir, "work", "")
	cliArgv := filepath.Join(dir, "cli.argv")
	t.Setenv("EGO_APP_ARGV", filepath.Join(dir, "app.argv"))
	t.Setenv("EGO_CLI_ARGV", cliArgv)
	t.Setenv("EGO_CLI_STDIN", filepath.Join(dir, "cli.stdin"))
	t.Setenv("EGO_READY_MARKER", filepath.Join(dir, "ready.marker"))
	t.Setenv("EGO_FAKE_PROFILE_DIR", filepath.Join(dir, ego.ProfilesDir, "work"))
	t.Setenv("EGO_CLI_MODE", "")
	if err := os.MkdirAll(filepath.Join(dir, ego.TemplateDir), 0o700); err != nil {
		t.Fatal(err)
	}
	n, err := New(Config{GatewayURL: "http://127.0.0.1:1", Token: "t", Device: "mac1", DataDir: dir, AllowExec: true})
	if err != nil {
		t.Fatal(err)
	}
	const resource = "browser:ego:work"
	slot := n.inv[resource].(*ego.Slot)
	t.Cleanup(func() {
		if err := slot.CleanupSession("L1", resource); err != nil {
			t.Error(err)
		}
	})
	n.applyLease(proto.WSMessage{Op: "grant", Lease: &proto.LeaseWire{ID: "L1", Device: "mac1", Resources: []string{resource}, RemainingMillis: 60_000, Seq: 1}})
	msg := proto.WSMessage{CallID: "warm", DispatchID: "d_warm", LeaseID: "L1", Resource: resource, Tool: "run_script",
		Params: json.RawMessage(`{"script":"console.log('node cancellation test')"}`)}
	// 正对照：同一个真实 CLI 替身在未取消时确实记录 argv。
	if got := n.handleCall(msg); got.Status != proto.CallSucceeded {
		t.Fatalf("warmup: %+v", got)
	}
	argv, err := os.ReadFile(cliArgv)
	if err != nil || string(argv) != "--ego-server-name=aru-work\nnodejs\n" {
		t.Fatalf("upstream fixture argv=%q err=%v", argv, err)
	}
	if err := os.Remove(cliArgv); err != nil {
		t.Fatal(err)
	}
	pause := &pausedEgoInvoke{Slot: slot, entered: make(chan struct{}), resume: make(chan struct{}), found: make(chan bool, 1)}
	n.inv[resource] = pause
	msg.CallID, msg.DispatchID = "cancel", "d_cancel"
	done := make(chan proto.WSMessage, 1)
	go func() { done <- n.handleCall(msg) }()
	awaitGate(t, pause.entered, "EGO after startup gate, before registering the adapter handle")
	if err := n.handleCallCancel(proto.WSMessage{Type: proto.WSCallCancel, DispatchID: msg.DispatchID, CallID: msg.CallID}); err != nil {
		t.Error(err)
	}
	if awaitGate(t, pause.found, "EGO CancelCall") {
		t.Error("adapter handle must not yet exist at the cancellation point")
	}
	close(pause.resume)
	got := awaitGate(t, done, "EGO result")
	if got.Status != proto.CallFailed || !errorCodeMatches(got.Error, "CANCELED") {
		t.Errorf("result=%+v, want FAILED/CANCELED", got)
	}
	if _, err := os.Stat(cliArgv); !os.IsNotExist(err) {
		t.Errorf("canceled script reached the real CLI substitute: argv stat=%v", err)
	}
}

type pausedEgoInvoke struct {
	*ego.Slot
	entered, resume chan struct{}
	found           chan bool
}

func (p *pausedEgoInvoke) Invoke(tool string, raw []byte) ([]byte, error) {
	close(p.entered)
	<-p.resume
	return p.Slot.Invoke(tool, raw)
}

func (p *pausedEgoInvoke) InvokeContext(ctx context.Context, tool string, raw []byte) ([]byte, error) {
	close(p.entered)
	<-p.resume
	return p.Slot.InvokeContext(ctx, tool, raw)
}

func (p *pausedEgoInvoke) CancelCall(id string) bool {
	found := p.Slot.CancelCall(id)
	p.found <- found
	return found
}

func TestEgoAuthorizationPrecedesPrepareAndLeavesCallerParams(t *testing.T) {
	for _, tc := range []struct {
		name      string
		allowExec bool
		params    string
		wantCode  string
	}{
		{
			name: "capability denied before download", allowExec: false,
			params: `{"script":"valid","files":["aru-file:f_test"]}`, wantCode: proto.CAPABILITY_DENIED,
		},
		{
			name: "invalid script before download", allowExec: true,
			params: `{"script":"","files":["aru-file:f_test"]}`, wantCode: proto.BAD_REQUEST,
		},
		{
			name: "valid call stays caller params until prepare", allowExec: true,
			params: `{"script":"valid","files":["aru-file:f_test"]}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			writeEgoNodeConfigs(t, dir, "", "")
			fg := newFakeGateway(t)
			fg.setFile([]byte("unused"), "asset.bin")
			probe := &egoCallProbe{}
			n, err := New(Config{
				GatewayURL: fg.srv.URL, Token: "t", Device: "mac1", DataDir: dir,
				AllowExec: tc.allowExec, Adapters: map[string]Invoker{"browser:ego:work": probe},
			})
			if err != nil {
				t.Fatal(err)
			}
			n.applyLease(proto.WSMessage{Type: proto.WSLeaseUpdate, Op: "grant", Lease: &proto.LeaseWire{
				ID: "L1", Device: "mac1", Resources: []string{"browser:ego:work"}, RemainingMillis: 60_000, Seq: 1,
			}})
			env := &callEnv{
				CallID: "call-ego-auth", DispatchID: "dispatch-ego-auth", LeaseID: "L1",
				Device: "mac1", Resource: "browser:ego:work", Tool: "run_script", Params: []byte(tc.params), n: n,
			}
			err = (authorizeStage{}).run(env)
			if tc.wantCode != "" {
				if err == nil || !strings.HasPrefix(err.Error(), tc.wantCode) {
					t.Fatalf("error=%v, want %s", err, tc.wantCode)
				}
			} else {
				if err != nil {
					t.Fatalf("authorize valid call: %v", err)
				}
				if string(env.Params) != tc.params {
					t.Fatalf("authorize changed caller params before prepare: %s", env.Params)
				}
				n.finishInflight(env.DispatchID)
			}
			if got := fg.fetchCount(); got != 0 {
				t.Fatalf("authorization fetched files %d times", got)
			}
			if probe.invokes != 0 {
				t.Fatalf("authorization invoked upstream %d times", probe.invokes)
			}
		})
	}
}

type egoCallProbe struct {
	invokes int
}

func (p *egoCallProbe) Invoke(string, []byte) ([]byte, error) {
	p.invokes++
	return []byte(`{}`), nil
}

func (p *egoCallProbe) Decl() proto.AdapterDecl {
	decl := egodecl.Declaration
	decl.Resource = "browser:ego:work"
	return decl
}

func TestEgoCleanupFailureQuarantinesBrowserResource(t *testing.T) {
	n, err := New(Config{
		GatewayURL: "http://127.0.0.1:1", Token: "t", Device: "mac1",
		Adapters: map[string]Invoker{"browser:ego:work": egoCleanupFailureInvoker{}},
	})
	if err != nil {
		t.Fatal(err)
	}
	n.applyLease(proto.WSMessage{Type: proto.WSLeaseUpdate, Op: "grant", Lease: &proto.LeaseWire{
		ID: "L1", Device: "mac1", Resources: []string{"browser:ego:work"}, RemainingMillis: 60_000, Seq: 1,
	}})
	result := make(chan proto.WSMessage, 1)
	n.runReclaim(proto.WSMessage{Type: proto.WSReclaim, LeaseID: "L1", Device: "mac1",
		Resources: []string{"browser:ego:work"}, Reason: proto.ReclaimRelease}, func(msg proto.WSMessage) error {
		result <- msg
		return nil
	})
	if got := <-result; got.Status != proto.ReclaimOK || len(got.FailedResources) != 1 || got.FailedResources[0] != "browser:ego:work" || !strings.Contains(got.Error, "cleanup failed") {
		t.Fatalf("ego cleanup result=%+v, want browser failure reported for quarantine", got)
	}
}

type egoCleanupFailureInvoker struct{}

func (egoCleanupFailureInvoker) Invoke(string, []byte) ([]byte, error) { return nil, nil }
func (egoCleanupFailureInvoker) Decl() proto.AdapterDecl {
	decl := egodecl.Declaration
	decl.Resource = "browser:ego:work"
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
	bound, err := bindSession(egoAdapter, "browser:ego:work", params, "L1")
	if err != nil || string(bound) != string(params) {
		t.Fatalf("ego params were session-bound: %s err=%v", bound, err)
	}
	webAdapter, err := webbridge.New(webbridge.Config{DataDir: dir, Profile: webbridge.Profile{Name: "work", Command: "/bin/true"}})
	if err != nil {
		t.Fatal(err)
	}
	bound, err = bindSession(webAdapter, "browser:webbridge:work", []byte(`{}`), "L1")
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
