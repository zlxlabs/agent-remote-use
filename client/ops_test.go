package client

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"testing"
)

func TestOpsTable(t *testing.T) {
	want := []string{
		"admin.token.create",
		"admin.token.list",
		"admin.token.revoke",
		"admin.device.add",
		"admin.device.clear",
		"admin.device.disable",
		"admin.device.enable",
		"admin.device.retoken",
		"lease.acquire",
		"lease.release",
		"lease.get",
		"call",
		"status",
	}
	got := map[string]bool{}
	for _, op := range Table() {
		got[op.Name] = true
		if op.Use == "" || op.Run == nil {
			t.Fatalf("op %s missing use or run", op.Name)
		}
	}
	for _, name := range want {
		if !got[name] {
			t.Fatalf("missing op %s", name)
		}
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

func TestRunCLIHelpOmitsEnvSentinels(t *testing.T) {
	const tokenSentinel = "sentinel-token-88"
	const gatewaySentinel = "http://sentinel-gw-88:1"
	t.Setenv("ARU_TOKEN", tokenSentinel)
	t.Setenv("ARU_GATEWAY", gatewaySentinel)

	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	old := os.Stderr
	os.Stderr = w
	code := RunCLI([]string{"admin", "token", "create", "--help"})
	_ = w.Close()
	os.Stderr = old
	out, err := io.ReadAll(r)
	_ = r.Close()
	if err != nil {
		t.Fatal(err)
	}
	stderr := string(out)
	if code != 2 {
		t.Fatalf("help exit=%d want 2, stderr=%q", code, stderr)
	}
	if strings.Contains(stderr, tokenSentinel) || strings.Contains(stderr, gatewaySentinel) {
		t.Fatalf("help leaked env sentinel, stderr=%q", stderr)
	}
	if !strings.Contains(stderr, "-token") || !strings.Contains(stderr, "-gateway") {
		t.Fatalf("help missing flags, stderr=%q", stderr)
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
