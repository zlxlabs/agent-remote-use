package client

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
)

func TestAdminPairingCreateSendsExplicitReplaceDevice(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/admin/pairings" {
			t.Errorf("request=%s %s", r.Method, r.URL.Path)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer admin-token" {
			t.Errorf("authorization=%q", got)
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatal(err)
		}
		var payload map[string]any
		if err := json.Unmarshal(body, &payload); err != nil {
			t.Fatal(err)
		}
		want := map[string]any{"grant_token_id": "agent-id", "ttl_seconds": float64(600), "replace_device": "device-x"}
		if !reflect.DeepEqual(payload, want) {
			t.Errorf("HTTP payload=%s want=%v", body, want)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"pairing_id":"p_test","secret":"secret"}`))
	}))
	defer server.Close()
	var stdout bytes.Buffer
	if err := mustOp(t, "admin.pairing.create").Run(&Env{Gateway: server.URL, Token: "admin-token", Stdout: &stdout}, map[string]string{
		"grant_token_id": "agent-id", "ttl_seconds": "600", "replace_device": "device-x",
	}); err != nil {
		t.Fatal(err)
	}
	if stdout.String() != "{\"pairing_id\":\"p_test\",\"secret\":\"secret\"}\n" {
		t.Fatalf("stdout=%q", stdout.String())
	}
}
