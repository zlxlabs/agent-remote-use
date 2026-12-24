package webbridge

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zlxlabs/agent-remote-use/proto"
)

// 2026-12-20 macOS 真机实测夹具（kimi-webbridge v2.0.39 + Chrome 扩展 2.0.42）：
// activate_tab({}) 与 activate_tab({tabId:<本会话 tabId>}) 均将
// document.visibilityState 从 hidden 切为 visible；跨会话 tabId 被上游
// tool_error 拒绝；激活后 close_session(mode:"explicit") 正常关闭标签页。
func TestInvokeActivateTabPassesArgsAndTracksWorkID(t *testing.T) {
	requests := make(chan []byte, 2)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/status" {
			writeDaemonStatus(w, r)
			return
		}
		if r.URL.Path != "/command" {
			http.NotFound(w, r)
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if _, _, _, err := decodeDaemonCommand(body); err != nil {
			http.Error(w, "invalid WebBridge command", http.StatusBadRequest)
			return
		}
		requests <- append([]byte(nil), body...)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"ok":true,"data":{"success":true,"tabId":123,"windowId":1,"active":true,"workId":"work-activate"}}`)
	}))
	defer server.Close()
	adapter := startParkedAdapter(t, server, 1, server.Client())
	params, err := BindSession([]byte(`{}`), "lease-activate", "work")
	if err != nil {
		t.Fatal(err)
	}

	for _, wantTabID := range []int{0, 123} {
		callParams := params
		if wantTabID != 0 {
			callParams = []byte(`{"session":"lease-activate:work","tabId":123}`)
		}
		if _, err := adapter.Invoke("activate_tab", callParams); err != nil {
			t.Fatalf("activate_tab tabId=%d: %v", wantTabID, err)
		}
		body := <-requests
		var payload struct {
			Action  string                     `json:"action"`
			Args    map[string]json.RawMessage `json:"args"`
			Session string                     `json:"session"`
		}
		if err := json.Unmarshal(body, &payload); err != nil {
			t.Fatalf("actual activate_tab payload %s: %v", body, err)
		}
		if payload.Action != "activate_tab" || payload.Session != "lease-activate:work" {
			t.Fatalf("activate_tab payload action=%q session=%q body=%s", payload.Action, payload.Session, body)
		}
		if wantTabID == 0 {
			if len(payload.Args) != 0 {
				t.Fatalf("activate_tab({}) payload=%s want args {}", body)
			}
		} else if string(payload.Args["tabId"]) != "123" {
			t.Fatalf("activate_tab tabId args=%s want 123", body)
		}
	}
	track := trackOf(t, adapter, "lease-activate:work")
	if track == nil || track.firstWorkID != "work-activate" || track.workIdChanged {
		t.Fatalf("activate_tab workId tracking=%+v", track)
	}
}

func TestBindSessionUsesLeaseAndProfile(t *testing.T) {
	got, err := BindSession([]byte(`{"url":"https://example.org"}`), "lease-1", "work")
	if err != nil {
		t.Fatal(err)
	}
	var params map[string]json.RawMessage
	if err := json.Unmarshal(got, &params); err != nil {
		t.Fatal(err)
	}
	var session string
	if err := json.Unmarshal(params["session"], &session); err != nil {
		t.Fatal(err)
	}
	if session != "lease-1:work" {
		t.Fatalf("session=%q want lease-1:work", session)
	}
	if _, err := BindSession([]byte(`{"session":"forged"}`), "lease-1", "work"); !proto.Is(err, proto.BAD_REQUEST) {
		t.Fatalf("caller-provided session error=%v want BAD_REQUEST", err)
	}
	if _, err := BindSession([]byte(`[]`), "lease-1", "work"); !proto.Is(err, proto.BAD_REQUEST) {
		t.Fatalf("non-object params error=%v want BAD_REQUEST", err)
	}
}

func TestWebBridgeFileFieldDeclarations(t *testing.T) {
	adapter, err := New(Config{DataDir: t.TempDir(), Profile: Profile{Name: "work", Command: "fake"}})
	if err != nil {
		t.Fatal(err)
	}
	decl := adapter.Decl()
	fields := make(map[string]proto.FileFieldDecl, len(decl.Actions))
	for _, action := range decl.Actions {
		fields[action.Name] = action.FileFields
	}
	if got := fields["upload"].Input; len(got) != 1 || got[0] != "files" {
		t.Fatalf("upload input file fields=%v want [files]", got)
	}
	for _, action := range []string{"screenshot", "save_as_pdf"} {
		if got := fields[action].Output; len(got) != 1 || got[0] != "path" {
			t.Errorf("%s output file fields=%v want [path]", action, got)
		}
	}
	for _, name := range []string{"evaluate", "wait"} {
		action, ok := declaredAction(name)
		if !ok || !action.Abortable {
			t.Errorf("%s must be declared abortable, action=%+v found=%v", name, action, ok)
		}
	}
	for _, name := range []string{"fill", "send_keys", "snapshot", "read_page", "find", "find_tab", "list_tabs"} {
		action, ok := declaredAction(name)
		if !ok || action.Capability != "ui" {
			t.Errorf("%s declaration=%+v found=%v; want ui action", name, action, ok)
		}
	}
	for _, action := range []string{"type", "press", "attach_tab", "list_browser_tabs", "cdp", "network", "close_tab"} {
		if _, ok := declaredAction(action); ok {
			t.Errorf("action %q must not be declared", action)
		}
	}
}

func TestInvokeNavigateReturnsInvalidURL(t *testing.T) {
	adapter, err := New(Config{DataDir: t.TempDir(), Profile: Profile{Name: "work", Command: "not-started", Args: []string{"--addr", "127.0.0.1:{port}"}}})
	if err != nil {
		t.Fatal(err)
	}
	_, err = adapter.Invoke("navigate", []byte(`{"session":"L1:work","url":"http://127.0.0.1/"}`))
	if !proto.Is(err, proto.INVALID_URL) {
		t.Fatalf("navigate loopback error=%v want INVALID_URL", err)
	}
}

func TestInvokeNavigateUnspecifiedAddresses(t *testing.T) {
	var requests atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/status" {
			_, _ = io.WriteString(w, `{"extension_connected":true,"running":true,"version":"v2.0.32"}`)
		} else {
			_, _ = io.WriteString(w, `{"ok":true,"data":{"success":true}}`)
		}
	}))
	defer server.Close()
	port := server.Listener.Addr().(*net.TCPAddr).Port
	adapter, err := New(Config{DataDir: t.TempDir(), Profile: Profile{Name: "work", Port: port, Command: "unused", Args: []string{"--addr", "127.0.0.1:{port}"}}, Client: server.Client(), LookupIP: func(_ context.Context, _, host string) ([]net.IP, error) {
		switch host {
		case "unspecified.example":
			return []net.IP{net.ParseIP("203.0.113.8"), net.ParseIP("::")}, nil
		default:
			return []net.IP{net.ParseIP("203.0.113.8")}, nil
		}
	}})
	if err != nil {
		t.Fatal(err)
	}
	adapter.process = &daemonProcess{port: port, ctx: adapter.stop}
	adapter.ready = true
	for _, raw := range []string{"http://0.0.0.0/", "http://[::]/", "http://[::ffff:0.0.0.0]/", "http://unspecified.example/"} {
		t.Run(raw, func(t *testing.T) {
			before := requests.Load()
			params, err := json.Marshal(map[string]string{"session": "L1:work", "url": raw})
			if err != nil {
				t.Fatal(err)
			}
			_, err = adapter.Invoke("navigate", params)
			if !proto.Is(err, proto.INVALID_URL) {
				t.Errorf("error=%v want INVALID_URL", err)
			}
			if got := requests.Load() - before; got != 0 {
				t.Errorf("upstream requests=%d want 0", got)
			}
		})
	}
	for _, raw := range []string{"http://203.0.113.8/", "http://public.example/"} {
		t.Run(raw, func(t *testing.T) {
			before := requests.Load()
			params, err := json.Marshal(map[string]string{"session": "L1:work", "url": raw})
			if err != nil {
				t.Fatal(err)
			}
			_, err = adapter.Invoke("navigate", params)
			if err != nil || requests.Load() <= before {
				t.Errorf("error=%v requests=%d want successful upstream call", err, requests.Load()-before)
			}
		})
	}
}

func TestProfileFromResource(t *testing.T) {
	for _, c := range []struct {
		resource string
		profile  string
		ok       bool
	}{
		{resource: "browser:webbridge:work", profile: "work", ok: true},
		{resource: "browser:webbridge:", ok: false},
		{resource: "browser:webbridge:bad/name", ok: false},
		{resource: "browser:work", ok: false},
		{resource: "browser:ego:work", ok: false},
		{resource: "desktop:agent-desktop", ok: false},
	} {
		got, ok := ProfileFromResource(c.resource)
		if got != c.profile || ok != c.ok {
			t.Errorf("ProfileFromResource(%q)=(%q,%v) want (%q,%v)", c.resource, got, ok, c.profile, c.ok)
		}
	}
}

func TestNavigateRejectsUnsafeURLs(t *testing.T) {
	lookup := func(_ context.Context, _, host string) ([]net.IP, error) {
		switch host {
		case "loopback.example":
			return []net.IP{net.ParseIP("127.0.0.1")}, nil
		case "linklocal.example":
			return []net.IP{net.ParseIP("169.254.10.2")}, nil
		case "public.example":
			return []net.IP{net.ParseIP("203.0.113.8")}, nil
		default:
			return nil, os.ErrNotExist
		}
	}
	for _, raw := range []string{
		"file:///etc/passwd",
		"http://127.0.0.1/",
		"https://[::1]/",
		"http://169.254.1.1/",
		"http://localhost/",
		"http://loopback.example/",
		"https://linklocal.example/",
		"http://user@public.example/",
		"not a URL",
	} {
		if err := validateURL(context.Background(), raw, lookup); !proto.Is(err, proto.INVALID_URL) {
			t.Errorf("validateURL(%q) error=%v want INVALID_URL", raw, err)
		}
	}
	if err := validateURL(context.Background(), "https://public.example/path", lookup); err != nil {
		t.Fatalf("public URL rejected: %v", err)
	}
	if err := validateURL(context.Background(), "https://unknown.example/", lookup); !proto.Is(err, proto.INVALID_URL) {
		t.Fatalf("unresolved host error=%v want INVALID_URL", err)
	}
}

func TestDaemonLivenessAndExtensionHealthAreSeparate(t *testing.T) {
	for _, tc := range []struct {
		running   bool
		connected bool
	}{
		{running: true, connected: false},
		{running: true, connected: true},
		{running: false, connected: false},
		{running: false, connected: true},
	} {
		t.Run(fmt.Sprintf("running=%t_connected=%t", tc.running, tc.connected), func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/status" {
					http.NotFound(w, r)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = fmt.Fprintf(w, `{"extension_connected":%t,"extension_id":"","extension_version":"","port":10187,"running":%t,"skills":[],"tab_id_arg":true,"uptime_seconds":1,"version":"v2.0.32"}`, tc.connected, tc.running)
			}))
			defer server.Close()
			adapter := startParkedAdapter(t, server, 1, server.Client())
			_, readyErr := adapter.probe(t.Context(), adapter.process, false)
			if gotReady, wantReady := readyErr == nil, tc.running; gotReady != wantReady {
				t.Fatalf("daemon probe ready=%t error=%v want ready=%t", gotReady, readyErr, wantReady)
			}
			healthErr := adapter.Health()
			wantHealthy := tc.running && tc.connected
			if gotHealthy := healthErr == nil; gotHealthy != wantHealthy {
				t.Fatalf("Health healthy=%t error=%v want healthy=%t", gotHealthy, healthErr, wantHealthy)
			}
			if !wantHealthy && !proto.Is(healthErr, proto.TOOL_UNAVAILABLE) {
				t.Fatalf("Health error=%v want TOOL_UNAVAILABLE", healthErr)
			}
		})
	}
}

func TestAdapterPostsActualCommandPayloadToProfileDaemon(t *testing.T) {
	capture := filepath.Join(t.TempDir(), "request.json")
	argvCapture := filepath.Join(t.TempDir(), "argv.json")
	t.Setenv("ARU_TEST_WEBBRIDGE_HELPER", "1")
	t.Setenv("ARU_TEST_WEBBRIDGE_CAPTURE", capture)
	t.Setenv("ARU_TEST_WEBBRIDGE_ARGV_CAPTURE", argvCapture)
	adapter, err := New(Config{
		DataDir: t.TempDir(),
		Profile: Profile{Name: "work", Port: 0, Command: os.Args[0], Args: webBridgeFakeArgs()},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := adapter.Close(); err != nil {
			t.Errorf("stop fake WebBridge: %v", err)
		}
	})
	if err := adapter.Start(); err != nil {
		t.Fatal(err)
	}
	waitAdapterAvailable(t, adapter)
	argvBytes, err := os.ReadFile(argvCapture)
	if err != nil {
		t.Fatal(err)
	}
	var actualArgv []string
	if err := json.Unmarshal(argvBytes, &actualArgv); err != nil {
		t.Fatal(err)
	}
	process, err := adapter.readyProcess()
	if err != nil {
		t.Fatal(err)
	}
	port := process.port
	wantArgv := []string{"-test.run=^TestWebBridgeFakeDaemonProcess$", "--", "--addr", fmt.Sprintf("127.0.0.1:%d", port)}
	if !slices.Equal(actualArgv, wantArgv) {
		t.Fatalf("actual WebBridge argv=%q want %q", actualArgv, wantArgv)
	}

	params, err := BindSession([]byte(`{"files":"/lease/L1/file.bin"}`), "L1", "work")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := adapter.Invoke("upload", params); err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(capture)
	if err != nil {
		t.Fatal(err)
	}
	var received struct {
		Action  string                     `json:"action"`
		Args    map[string]json.RawMessage `json:"args"`
		Session string                     `json:"session"`
	}
	if err := json.Unmarshal(body, &received); err != nil {
		t.Fatalf("actual POST /command body=%s: %v", body, err)
	}
	if received.Action != "upload" || received.Session != "L1:work" {
		t.Fatalf("actual upstream body action=%q session=%q want action=upload session=L1:work", received.Action, received.Session)
	}
	var files string
	if err := json.Unmarshal(received.Args["files"], &files); err != nil {
		t.Fatalf("body args.files: %v", err)
	}
	if files != "/lease/L1/file.bin" {
		t.Fatalf("actual upstream args.files=%q want /lease/L1/file.bin", files)
	}
	if _, ok := received.Args["session"]; ok {
		t.Fatal("session leaked into upstream args")
	}
	badRequest, err := http.NewRequest(http.MethodPost, process.address()+"/command", bytes.NewReader([]byte(`{"command":"upload","session":"L1:work"}`)))
	if err != nil {
		t.Fatal(err)
	}
	badResponse, err := adapter.client.Do(badRequest)
	if err != nil {
		t.Fatal(err)
	}
	_ = badResponse.Body.Close()
	if badResponse.StatusCode != http.StatusBadRequest {
		t.Fatalf("fake upstream accepted legacy request shape: HTTP %d want 400", badResponse.StatusCode)
	}
	if _, err := adapter.Invoke("attach_tab", params); !proto.Is(err, proto.BAD_REQUEST) {
		t.Fatalf("undeclared attach_tab error=%v want BAD_REQUEST", err)
	}
	if _, err := adapter.Invoke("list_browser_tabs", params); !proto.Is(err, proto.BAD_REQUEST) {
		t.Fatalf("undeclared list_browser_tabs error=%v want BAD_REQUEST", err)
	}
	if _, err := adapter.Invoke("cdp", params); !proto.Is(err, proto.BAD_REQUEST) {
		t.Fatalf("undeclared cdp error=%v want BAD_REQUEST", err)
	}
}

func TestInvokeFailsOnFalseOrMissingUpstreamOK(t *testing.T) {
	capture := filepath.Join(t.TempDir(), "request.json")
	t.Setenv("ARU_TEST_WEBBRIDGE_HELPER", "1")
	t.Setenv("ARU_TEST_WEBBRIDGE_CAPTURE", capture)
	t.Setenv("ARU_TEST_WEBBRIDGE_FAIL_ACTION", "snapshot")
	t.Setenv("ARU_TEST_WEBBRIDGE_MISSING_OK_ACTION", "find")
	t.Setenv("ARU_TEST_WEBBRIDGE_ERROR_MESSAGE", strings.Repeat("x", 512))
	adapter, err := New(Config{DataDir: t.TempDir(), Profile: Profile{Name: "work", Port: 0, Command: os.Args[0], Args: webBridgeFakeArgs()}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := adapter.Close(); err != nil {
			t.Errorf("stop fake WebBridge: %v", err)
		}
	})
	if err := adapter.Start(); err != nil {
		t.Fatal(err)
	}
	waitAdapterAvailable(t, adapter)
	for _, tc := range []struct{ tool, want string }{{"snapshot", "FAKE_UPSTREAM_FAILURE"}, {"find", "missing ok"}} {
		params, err := BindSession([]byte(`{}`), "L1", "work")
		if err != nil {
			t.Fatal(err)
		}
		result, err := adapter.Invoke(tc.tool, params)
		if result != nil || !proto.Is(err, proto.INTERNAL) || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("Invoke(%s) result=%s error=%v; want INTERNAL containing %q", tc.tool, result, err, tc.want)
		}
		if tc.tool == "snapshot" && (!strings.Contains(err.Error(), strings.Repeat("x", 256)+"…") || strings.Contains(err.Error(), strings.Repeat("x", 257))) {
			t.Fatalf("upstream message was not truncated: %q", err)
		}
	}
}

func TestDaemonCommandEnvUsesProfileHome(t *testing.T) {
	t.Setenv("ARU_TEST_WEBBRIDGE_HELPER", "1")
	t.Setenv("HOME", "parent-home")
	t.Setenv("USERPROFILE", "parent-userprofile")
	adapter, err := New(Config{
		DataDir: t.TempDir(),
		Profile: Profile{Name: "work", Command: os.Args[0], Args: webBridgeFakeArgs()},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := adapter.Close(); err != nil {
			t.Errorf("stop env capture child: %v", err)
		}
	})
	if err := adapter.Start(); err != nil {
		t.Fatal(err)
	}
	waitAdapterAvailable(t, adapter)
	adapter.mu.Lock()
	env := append([]string(nil), adapter.process.cmd.Env...)
	adapter.mu.Unlock()
	assertProfileHomeEnv(t, env, adapter.homePath())
}

func assertProfileHomeEnv(t *testing.T, env []string, home string) {
	t.Helper()
	for _, key := range []string{"HOME", "USERPROFILE"} {
		count, value := 0, ""
		for _, item := range env {
			name, current, ok := strings.Cut(item, "=")
			if ok && strings.EqualFold(name, key) {
				count, value = count+1, current
			}
		}
		if count != 1 || value != home {
			t.Errorf("exec.Cmd.Env %s has %d entries and value %q; want one entry with %q", key, count, value, home)
		}
	}
}

func TestDaemonEnvOverwritesHomeVariablesCaseInsensitively(t *testing.T) {
	for _, tc := range []struct {
		name     string
		parent   []string
		preserve []string
	}{
		{
			name:     "standard names",
			parent:   []string{"HOME=/old-home", "USERPROFILE=C:\\old-profile", "PATH=/bin", "CUSTOM=value"},
			preserve: []string{"PATH=/bin", "CUSTOM=value"},
		},
		{
			name:     "mixed-case duplicates",
			parent:   []string{"hOmE=/old-home", "USERprofile=C:\\old-profile", "Home=/another-home", "uSeRpRoFiLe=C:\\another-profile", "OTHER=value"},
			preserve: []string{"OTHER=value"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := exec.Command("unused")
			cmd.Env = daemonEnv(tc.parent, "/profile/home", 1234, "work")
			assertProfileHomeEnv(t, cmd.Env, "/profile/home")
			joined := "\n" + strings.Join(cmd.Env, "\n") + "\n"
			for _, item := range tc.preserve {
				if !strings.Contains(joined, "\n"+item+"\n") {
					t.Errorf("exec.Cmd.Env missing preserved variable %q: %v", item, cmd.Env)
				}
			}
		})
	}
}

func TestWebBridgeFakeDaemonProcess(t *testing.T) {
	if os.Getenv("ARU_TEST_WEBBRIDGE_HELPER") != "1" {
		return
	}
	if path := os.Getenv("ARU_TEST_WEBBRIDGE_ARGV_CAPTURE"); path != "" {
		argv, err := json.Marshal(os.Args[1:])
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, argv, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	port := os.Getenv("ARU_WEBBRIDGE_PORT")
	if port == "" {
		t.Fatal("ARU_WEBBRIDGE_PORT missing")
	}
	capture := os.Getenv("ARU_TEST_WEBBRIDGE_CAPTURE")
	mux := http.NewServeMux()
	mux.HandleFunc("GET /status", func(w http.ResponseWriter, _ *http.Request) {
		if gate := os.Getenv("ARU_TEST_WEBBRIDGE_STATUS_GATE"); gate != "" {
			if _, err := os.Stat(gate); err != nil {
				http.Error(w, "status gate closed", http.StatusServiceUnavailable)
				return
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"extension_connected":true,"extension_id":"","extension_version":"","port":10187,"running":true,"skills":[],"tab_id_arg":true,"uptime_seconds":1,"version":"v2.0.32"}`))
	})
	mux.HandleFunc("POST /command", func(w http.ResponseWriter, r *http.Request) {
		defer r.Body.Close()
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatal(err)
		}
		var request struct {
			Action  string                     `json:"action"`
			Args    map[string]json.RawMessage `json:"args"`
			Session string                     `json:"session"`
		}
		decoder := json.NewDecoder(bytes.NewReader(body))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&request); err != nil || request.Action == "" || request.Args == nil || request.Session == "" {
			http.Error(w, "invalid WebBridge command", http.StatusBadRequest)
			return
		}
		if err := os.WriteFile(capture, body, 0o600); err != nil {
			t.Fatal(err)
		}
		w.Header().Set("Content-Type", "application/json")
		if os.Getenv("ARU_TEST_WEBBRIDGE_REJECT_CLOSE") == "1" && request.Action == "close_session" {
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": map[string]string{"code": "FAKE_CLOSE_FAILURE", "message": "close_session rejected by fake daemon"}})
			return
		}
		if request.Action == os.Getenv("ARU_TEST_WEBBRIDGE_FAIL_ACTION") {
			message := os.Getenv("ARU_TEST_WEBBRIDGE_ERROR_MESSAGE")
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": map[string]string{"code": "FAKE_UPSTREAM_FAILURE", "message": message}})
			return
		}
		if request.Action == os.Getenv("ARU_TEST_WEBBRIDGE_MISSING_OK_ACTION") {
			_, _ = io.WriteString(w, `{"data":{"success":true}}`)
			return
		}
		_, _ = io.WriteString(w, `{"ok":true,"data":{"success":true}}`)
	})
	if err := http.ListenAndServe("127.0.0.1:"+port, mux); err != nil {
		t.Fatal(err)
	}
}

func TestDaemonLossReportsLeaseAndRequiresAdminClear(t *testing.T) {
	capture := filepath.Join(t.TempDir(), "request.json")
	t.Setenv("ARU_TEST_WEBBRIDGE_HELPER", "1")
	t.Setenv("ARU_TEST_WEBBRIDGE_CAPTURE", capture)
	lost := make(chan struct {
		resource string
		leaseID  string
	}, 1)
	adapter, err := New(Config{
		DataDir:       t.TempDir(),
		Profile:       Profile{Name: "work", Port: 0, Command: os.Args[0], Args: webBridgeFakeArgs()},
		CheckInterval: 10 * time.Millisecond,
		OnLost: func(resource, leaseID string) {
			lost <- struct {
				resource string
				leaseID  string
			}{resource, leaseID}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := adapter.Close(); err != nil {
			t.Errorf("stop fake WebBridge: %v", err)
		}
	})
	if err := adapter.Start(); err != nil {
		t.Fatal(err)
	}
	waitAdapterAvailable(t, adapter)
	adapter.LeaseGranted("L-lost")
	adapter.mu.Lock()
	process := adapter.process.cmd.Process
	adapter.mu.Unlock()
	if err := process.Kill(); err != nil {
		t.Fatal(err)
	}
	select {
	case event := <-lost:
		if event.resource != "browser:webbridge:work" || event.leaseID != "L-lost" {
			t.Fatalf("loss event=(%q,%q) want (browser:webbridge:work,L-lost)", event.resource, event.leaseID)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("daemon loss was not reported")
	}
	waitAdapterAvailable(t, adapter)
	params, err := BindSession([]byte(`{}`), "L-lost", "work")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := adapter.Invoke("screenshot", params); !proto.Is(err, proto.LEASE_EXPIRED) {
		t.Fatalf("lost session invoke error=%v want LEASE_EXPIRED", err)
	}
	if err := adapter.CleanupSession("L-lost", "browser:webbridge:work"); !proto.Is(err, proto.TOOL_UNAVAILABLE) {
		t.Fatalf("lost session cleanup error=%v want TOOL_UNAVAILABLE", err)
	}
	if _, err := os.Stat(capture); !os.IsNotExist(err) {
		t.Fatalf("lost lease sent /command before admin clear: %v", err)
	}
	select {
	case event := <-lost:
		t.Fatalf("duplicate OnLost for %+v", event)
	default:
	}
	if err := adapter.ClearSession("L-lost", "browser:webbridge:work"); err != nil {
		t.Fatalf("admin clear after healthy restart: %v", err)
	}
}

func waitAdapterAvailable(t *testing.T, adapter *Adapter) {
	t.Helper()
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for {
		if err := adapter.Health(); err == nil {
			return
		}
		select {
		case <-deadline.C:
			t.Fatal("WebBridge daemon did not become available again")
		case <-tick.C:
		}
	}
}

func TestLoadProfilesValidatesUniqueNames(t *testing.T) {
	dir := t.TempDir()
	configPath := filepath.Join(dir, ConfigFile)
	if err := os.WriteFile(configPath, []byte(`{"profiles":[{"name":"work","port":0,"command":"fake"}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	profiles, err := LoadProfiles(dir)
	if err != nil || len(profiles) != 1 || profiles[0].Name != "work" {
		t.Fatalf("profiles=%+v err=%v", profiles, err)
	}
	if err := os.WriteFile(configPath, []byte(`{"profiles":[{"name":"work","port":0,"command":"fake"},{"name":"work","port":10086,"command":"fake"}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadProfiles(dir); !proto.Is(err, proto.BAD_REQUEST) {
		t.Fatalf("duplicate profile error=%v want BAD_REQUEST", err)
	}
	if _, err := LoadProfiles(filepath.Join(dir, "missing")); err != nil {
		t.Fatalf("missing optional config error=%v", err)
	}
}

func TestIndependentHomesAndPorts(t *testing.T) {
	root := t.TempDir()
	var homes []string
	for _, name := range []string{"work", "personal"} {
		adapter, err := New(Config{DataDir: root, Profile: Profile{Name: name, Port: 0, Command: "/unused"}})
		if err != nil {
			t.Fatal(err)
		}
		homes = append(homes, adapter.homePath())
	}
	if homes[0] == homes[1] {
		t.Fatalf("profile HOME directories collide: %q", homes)
	}
}

func TestManagerChecksHealthAtFiveSecondCadence(t *testing.T) {
	adapter, err := New(Config{DataDir: t.TempDir(), Profile: Profile{Name: "work", Command: "fake"}})
	if err != nil {
		t.Fatal(err)
	}
	if adapter.cfg.CheckInterval != 5*time.Second {
		t.Fatalf("health check interval=%v want 5s", adapter.cfg.CheckInterval)
	}
}

// reliability-monitor-dead-after-restart-failure：守护进程重启失败一次后
// monitor 不得退出——下一轮探活继续尝试，失败写日志；否则该 profile 永远
// 无法恢复。脚本用两个旗标控制：ARM 让下一次重启失败（留下 FAIL），移除
// 两个旗标后必须能自行恢复。改坏 monitor 的失败分支（失败即 return）会红。
func TestMonitorSurvivesFailedRestartAndRetries(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("sh script harness is unix-only")
	}
	dir := t.TempDir()
	failFlag := filepath.Join(dir, "restart-fail")
	armFlag := filepath.Join(dir, "restart-arm")
	script := fmt.Sprintf(`if [ -f %s ]; then exit 1; fi; if [ -f %s ]; then touch %s; exit 1; fi; exec "$0" "$@"`,
		quoteShell(failFlag), quoteShell(armFlag), quoteShell(failFlag))
	t.Setenv("ARU_TEST_WEBBRIDGE_HELPER", "1")
	adapter, err := New(Config{
		DataDir:       dir,
		Profile:       Profile{Name: "work", Port: 0, Command: "sh", Args: []string{"-c", script, os.Args[0], "-test.run=^TestWebBridgeFakeDaemonProcess$", "--", "--addr", "127.0.0.1:{port}"}},
		CheckInterval: 10 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := adapter.Close(); err != nil {
			t.Errorf("stop fake WebBridge: %v", err)
		}
	})
	if err := adapter.Start(); err != nil {
		t.Fatal(err)
	}
	waitAdapterAvailable(t, adapter)
	// 预置 ARM 并杀掉守护进程：supervisor 下一轮重启必然失败一次（脚本留下 FAIL）。
	if err := os.WriteFile(armFlag, []byte("1"), 0o600); err != nil {
		t.Fatal(err)
	}
	adapter.mu.Lock()
	process := adapter.process.cmd.Process
	adapter.mu.Unlock()
	if err := process.Kill(); err != nil {
		t.Fatal(err)
	}
	// 等 restart 1 失败落地（FAIL 旗标由失败的那次启动留下）。
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(failFlag); err == nil {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if _, err := os.Stat(failFlag); err != nil {
		t.Fatalf("controlled restart failure did not happen: %v", err)
	}
	// 解除旗标：monitor 必须在后续探活轮里自行恢复（Health 返回 nil）。
	_ = os.Remove(armFlag)
	_ = os.Remove(failFlag)
	waitAdapterAvailable(t, adapter)
}

func quoteShell(path string) string {
	return "'" + strings.ReplaceAll(path, "'", `'\''`) + "'"
}

// correctness-clear-session-drops-lease-without-cleanup：守护进程丢失后的
// 旧 session，admin clear 必须向当前守护进程执行 close_session 并如实上报
// 结果；不能仅凭新守护进程健康就删本地记录放回。假守护进程以
// ARU_TEST_WEBBRIDGE_REJECT_CLOSE=1 拒绝 close_session，clear 必须失败
// （资源仍隔离），而不是返回 nil。改坏 ClearSession 的健康即放回逻辑会红。
func TestClearSessionReportsUpstreamResultAfterDaemonLoss(t *testing.T) {
	t.Setenv("ARU_TEST_WEBBRIDGE_HELPER", "1")
	t.Setenv("ARU_TEST_WEBBRIDGE_CAPTURE", filepath.Join(t.TempDir(), "request.json"))
	t.Setenv("ARU_TEST_WEBBRIDGE_REJECT_CLOSE", "1")
	adapter, err := New(Config{
		DataDir:       t.TempDir(),
		Profile:       Profile{Name: "work", Port: 0, Command: os.Args[0], Args: webBridgeFakeArgs()},
		CheckInterval: 10 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := adapter.Close(); err != nil {
			t.Errorf("stop fake WebBridge: %v", err)
		}
	})
	if err := adapter.Start(); err != nil {
		t.Fatal(err)
	}
	waitAdapterAvailable(t, adapter)
	adapter.LeaseGranted("L-reject")
	adapter.mu.Lock()
	process := adapter.process.cmd.Process
	adapter.mu.Unlock()
	if err := process.Kill(); err != nil {
		t.Fatal(err)
	}
	waitAdapterAvailable(t, adapter)

	err = adapter.ClearSession("L-reject", "browser:webbridge:work")
	if err == nil {
		t.Fatal("clear must report the upstream close_session result, got nil (session returned while the daemon cannot clean it)")
	}
	adapter.mu.Lock()
	_, stillLost := adapter.lost["L-reject:work"]
	adapter.mu.Unlock()
	if !stillLost {
		t.Fatal("session must stay marked lost when the daemon cannot confirm cleanup")
	}
}

// close_session 被守护进程确认时（默认假守护进程），clear 成功并清掉记录
// （既有行为保持，与失败路径对照）。
func TestClearSessionSucceedsWhenDaemonConfirmsClose(t *testing.T) {
	t.Setenv("ARU_TEST_WEBBRIDGE_HELPER", "1")
	t.Setenv("ARU_TEST_WEBBRIDGE_CAPTURE", filepath.Join(t.TempDir(), "request.json"))
	adapter, err := New(Config{
		DataDir:       t.TempDir(),
		Profile:       Profile{Name: "work", Port: 0, Command: os.Args[0], Args: webBridgeFakeArgs()},
		CheckInterval: 10 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := adapter.Close(); err != nil {
			t.Errorf("stop fake WebBridge: %v", err)
		}
	})
	if err := adapter.Start(); err != nil {
		t.Fatal(err)
	}
	waitAdapterAvailable(t, adapter)
	adapter.LeaseGranted("L-ok")
	adapter.mu.Lock()
	process := adapter.process.cmd.Process
	adapter.mu.Unlock()
	if err := process.Kill(); err != nil {
		t.Fatal(err)
	}
	waitAdapterAvailable(t, adapter)
	if err := adapter.ClearSession("L-ok", "browser:webbridge:work"); err != nil {
		t.Fatalf("clear with confirmed close_session: %v", err)
	}
	adapter.mu.Lock()
	_, lost := adapter.lost["L-ok:work"]
	_, held := adapter.sessions["L-ok:work"]
	adapter.mu.Unlock()
	if lost || held {
		t.Fatalf("cleared session records must be removed, lost=%v held=%v", lost, held)
	}
}
