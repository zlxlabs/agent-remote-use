package client

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestOpsTable(t *testing.T) {
	want := []string{
		"admin.alert.test",
		"admin.token.create",
		"admin.token.list",
		"admin.token.revoke",
		"admin.audit.list",
		"admin.device.add",
		"admin.device.clear",
		"admin.device.disable",
		"admin.device.enable",
		"admin.device.retoken",
		"admin.device.remove",
		"lease.acquire",
		"lease.release",
		"lease.get",
		"call",
		"status",
	}
	got := map[string]bool{}
	for _, op := range Table() {
		got[op.Name] = true
		if op.Use == "" || op.Run == nil || strings.TrimSpace(op.Summary) == "" {
			t.Fatalf("op %s missing use, run, or summary", op.Name)
		}
		if op.Positional != "" && strings.TrimSpace(op.PositionalHelp) == "" {
			t.Fatalf("op %s missing positional help", op.Name)
		}
		for _, p := range op.Params {
			if strings.TrimSpace(p.Help) == "" {
				t.Fatalf("op %s param %s missing help", op.Name, p.Name)
			}
		}
	}
	for _, name := range want {
		if !got[name] {
			t.Fatalf("missing op %s", name)
		}
	}
}

func TestAdminAuditListSendsEncodedQueryAndPrintsJSON(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/v1/admin/calls" {
			t.Errorf("request=%s %s", r.Method, r.URL.String())
		}
		if got := r.Header.Get("Authorization"); got != "Bearer admin-token" {
			t.Errorf("authorization=%q", got)
		}
		want := map[string]string{"device": "mac 1", "since": "1700000000", "limit": "5"}
		if got := r.URL.Query(); got.Get("device") != want["device"] || got.Get("since") != want["since"] || got.Get("limit") != want["limit"] || len(got) != len(want) {
			t.Errorf("query=%v want=%v", got, want)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"calls":[]}`))
	}))
	defer server.Close()
	var stdout bytes.Buffer
	op := mustOp(t, "admin.audit.list")
	args := map[string]string{"device": "mac 1", "since": "1700000000", "limit": "5"}
	if err := op.Run(&Env{Gateway: server.URL, Token: "admin-token", Stdout: &stdout}, args); err != nil {
		t.Fatal(err)
	}
	if stdout.String() != "{\"calls\":[]}\n" {
		t.Fatalf("stdout=%q", stdout.String())
	}
}

func TestAdminAlertTestOperationCallsEndpoint(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/admin/alert/test" {
			t.Errorf("request=%s %s", r.Method, r.URL.Path)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer admin-token" {
			t.Errorf("authorization=%q", got)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer server.Close()
	op := mustOp(t, "admin.alert.test")
	var stdout bytes.Buffer
	if err := op.Run(&Env{Gateway: server.URL, Token: "admin-token", Stdout: &stdout}, nil); err != nil {
		t.Fatal(err)
	}
	if stdout.String() != "{\"ok\":true}\n" {
		t.Fatalf("stdout=%q", stdout.String())
	}
}

func TestAdminDeviceToggleOperationsSendTargets(t *testing.T) {
	for _, tc := range []struct {
		action string
		args   map[string]string
		want   map[string]any
	}{
		{action: "disable", args: map[string]string{"name": "mac1"}, want: map[string]any{"name": "mac1"}},
		{action: "enable", args: map[string]string{"all": "1"}, want: map[string]any{"name": "", "all": true}},
	} {
		t.Run(tc.action, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPost || r.URL.Path != "/v1/admin/devices/"+tc.action {
					t.Errorf("request=%s %s", r.Method, r.URL.Path)
				}
				if got := r.Header.Get("Authorization"); got != "Bearer admin-token" {
					t.Errorf("authorization=%q", got)
				}
				body, err := io.ReadAll(r.Body)
				if err != nil {
					t.Fatal(err)
				}
				var got map[string]any
				if err := json.Unmarshal(body, &got); err != nil {
					t.Fatal(err)
				}
				if !reflect.DeepEqual(got, tc.want) {
					t.Errorf("HTTP payload=%s want fields=%v", body, tc.want)
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"updated":[]}`))
			}))
			defer server.Close()
			var stdout bytes.Buffer
			var op *Op
			for _, candidate := range Table() {
				if candidate.Name == "admin.device."+tc.action {
					op = &candidate
					break
				}
			}
			if op == nil {
				t.Fatalf("operation admin.device.%s missing", tc.action)
			}
			if err := op.Run(&Env{Gateway: server.URL, Token: "admin-token", Stdout: &stdout}, tc.args); err != nil {
				t.Fatal(err)
			}
			if stdout.String() != "{\"updated\":[]}\n" {
				t.Fatalf("stdout=%q", stdout.String())
			}
		})
	}
}

func TestAdminDeviceRemoveSendsName(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/admin/devices/remove" {
			t.Errorf("request=%s %s", r.Method, r.URL.Path)
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatal(err)
		}
		if string(body) != `{"name":"device-x"}` {
			t.Errorf("request body=%s want exact device name", body)
		}
		_, _ = w.Write([]byte(`{"removed":"device-x"}`))
	}))
	defer server.Close()
	var stdout bytes.Buffer
	if err := mustOp(t, "admin.device.remove").Run(&Env{Gateway: server.URL, Token: "admin-token", Stdout: &stdout}, map[string]string{"name": "device-x"}); err != nil {
		t.Fatal(err)
	}
	if stdout.String() != "{\"removed\":\"device-x\"}\n" {
		t.Fatalf("stdout=%q", stdout.String())
	}
}

func TestFillEnvDefaultsLeasePriority(t *testing.T) {
	t.Setenv("ARU_LEASE", "l_from_env")
	filled := map[string]string{"lease": ""}
	fillEnvDefaults(filled)
	if filled["lease"] != "l_from_env" {
		t.Fatalf("empty flag should take ARU_LEASE, got %q", filled["lease"])
	}
	explicit := map[string]string{"lease": "l_flag"}
	fillEnvDefaults(explicit)
	if explicit["lease"] != "l_flag" {
		t.Fatalf("explicit --lease must win, got %q", explicit["lease"])
	}
	untouched := map[string]string{"device": ""}
	fillEnvDefaults(untouched)
	if _, ok := untouched["lease"]; ok {
		t.Fatal("ops without lease param must not grow a lease key")
	}
}

func TestCoerceArgsFillsARULease(t *testing.T) {
	t.Setenv("ARU_LEASE", "l_from_env")
	op := Op{
		Name: "call",
		Params: []Param{
			{Name: "lease", Flag: "lease", Required: true, Schema: "string"},
			{Name: "resource", Flag: "resource", Required: true, Schema: "string"},
		},
	}
	got, re := coerceArgs(op, []byte(`{"resource":"echo"}`))
	if re != nil {
		t.Fatalf("coerce: %s", re.Message)
	}
	if got["lease"] != "l_from_env" {
		t.Fatalf("mcp omitted lease should take ARU_LEASE, got %q", got["lease"])
	}
	got, re = coerceArgs(op, []byte(`{"lease":"l_arg","resource":"echo"}`))
	if re != nil {
		t.Fatalf("coerce explicit: %s", re.Message)
	}
	if got["lease"] != "l_arg" {
		t.Fatalf("mcp explicit lease must win, got %q", got["lease"])
	}
	t.Setenv("ARU_LEASE", "")
	_, re = coerceArgs(op, []byte(`{"resource":"echo"}`))
	if re == nil {
		t.Fatal("missing lease without ARU_LEASE must fail")
	}
}

func runCLICaptured(t *testing.T, args []string) (stdout, stderr string, code int) {
	t.Helper()
	or, ow, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	er, ew, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	oldOut, oldErr := os.Stdout, os.Stderr
	os.Stdout, os.Stderr = ow, ew
	code = RunCLI(args)
	_ = ow.Close()
	_ = ew.Close()
	os.Stdout, os.Stderr = oldOut, oldErr
	outb, _ := io.ReadAll(or)
	errb, _ := io.ReadAll(er)
	_ = or.Close()
	_ = er.Close()
	return string(outb), string(errb), code
}

func TestRunCLIHelpOmitsEnvSentinels(t *testing.T) {
	const tokenSentinel = "sentinel-token-88"
	const gatewaySentinel = "http://sentinel-gw-88:1"
	t.Setenv("ARU_TOKEN", tokenSentinel)
	t.Setenv("ARU_GATEWAY", gatewaySentinel)

	stdout, stderr, code := runCLICaptured(t, []string{"admin", "token", "create", "--help"})
	if code != 0 {
		t.Fatalf("help exit=%d want 0, stdout=%q stderr=%q", code, stdout, stderr)
	}
	if strings.Contains(stdout, tokenSentinel) || strings.Contains(stdout, gatewaySentinel) ||
		strings.Contains(stderr, tokenSentinel) || strings.Contains(stderr, gatewaySentinel) {
		t.Fatalf("help leaked env sentinel, stdout=%q stderr=%q", stdout, stderr)
	}
	if !strings.Contains(stdout, "--token") || !strings.Contains(stdout, "--gateway") {
		t.Fatalf("help missing flags, stdout=%q", stdout)
	}
	op := mustOp(t, "admin.token.create")
	if !strings.Contains(stdout, op.Summary) {
		t.Fatalf("help missing summary, stdout=%q", stdout)
	}
}

func TestRunCLIFilePutFlagOrder(t *testing.T) {
	path := filepath.Join(t.TempDir(), "a.txt")
	if err := os.WriteFile(path, []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}
	var queries []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		queries = append(queries, r.URL.RawQuery)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"file_id":"f_1","sha256":"x","size":5}`))
	}))
	defer srv.Close()
	for _, rest := range [][]string{
		{"file", "put", "--lease", "L1", path, "--resource", "echo"},
		{"file", "put", path, "--lease", "L1", "--resource", "echo"},
	} {
		queries = nil
		args := append(append([]string{}, rest...), "--gateway", srv.URL, "--token", "t")
		stdout, stderr, code := runCLICaptured(t, args)
		if code != 0 {
			t.Fatalf("args=%v exit=%d stdout=%q stderr=%q", args, code, stdout, stderr)
		}
		if len(queries) != 1 || !strings.Contains(queries[0], "lease=L1") || !strings.Contains(queries[0], "resource=echo") {
			t.Fatalf("args=%v query=%v", args, queries)
		}
	}
}

func TestRunCLIExtraPositional(t *testing.T) {
	path := filepath.Join(t.TempDir(), "a.txt")
	if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, stderr, code := runCLICaptured(t, []string{"file", "put", "--lease", "L1", path, "extra", "--resource", "echo"})
	if code == 0 || !strings.Contains(stderr, "BAD_REQUEST") {
		t.Fatalf("extra positional exit=%d stderr=%q", code, stderr)
	}
}

func TestRunCLITokenFromEnv(t *testing.T) {
	const sentinel = "sentinel-token-88"
	t.Setenv("ARU_TOKEN", sentinel)
	got := runCLIListAgainstGateway(t, nil)
	if got != "Bearer "+sentinel {
		t.Fatalf("authorization=%q", got)
	}
}

func TestRunCLITokenFlagOverridesEnv(t *testing.T) {
	t.Setenv("ARU_TOKEN", "sentinel-token-88")
	got := runCLIListAgainstGateway(t, []string{"--token", "explicit-token-88"})
	if got != "Bearer explicit-token-88" {
		t.Fatalf("authorization=%q", got)
	}
}

func runCLIListAgainstGateway(t *testing.T, extra []string) string {
	t.Helper()
	var gotAuth string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		if r.Method != http.MethodGet || r.URL.Path != "/v1/admin/tokens" {
			t.Errorf("request=%s %s", r.Method, r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"tokens":[]}`))
	}))
	defer server.Close()
	t.Setenv("ARU_GATEWAY", server.URL)
	args := append([]string{"admin", "token", "list"}, extra...)
	if code := RunCLI(args); code != 0 {
		t.Fatalf("exit=%d", code)
	}
	return gotAuth
}

func mustOp(t *testing.T, name string) Op {
	t.Helper()
	for _, op := range Table() {
		if op.Name == name {
			return op
		}
	}
	t.Fatalf("missing op %s", name)
	return Op{}
}
