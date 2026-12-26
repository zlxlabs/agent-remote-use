package gateway

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
)

func TestAdminCallsListFiltersOrdersAndRedacts(t *testing.T) {
	t.Parallel()
	h := startGateway(t)
	agent := h.createAgent(t, "mac1:echo", "mac2:echo")
	agentID, err := h.g.lookupToken(agent)
	if err != nil {
		t.Fatal(err)
	}
	node := h.addDevice(t, "mac1")
	fixtures := []struct {
		id, tokenID, device string
		created             int64
	}{
		{id: "c_old", tokenID: agentID.tokenID, device: "mac1", created: 10},
		{id: "c_new", tokenID: agentID.tokenID, device: "mac1", created: 30},
	}
	for i := 0; i < 51; i++ {
		fixtures = append(fixtures, struct {
			id, tokenID, device string
			created             int64
		}{id: fmt.Sprintf("c_fill_%02d", i), tokenID: agentID.tokenID, device: "mac2", created: int64(100 + i)})
	}
	for _, call := range fixtures {
		_, err := h.g.db.Exec(`INSERT INTO calls(token_id, call_id, dispatch_id, params_hash, lease_id, device, resource, tool, params, status, result, error, created_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			call.tokenID, call.id, "dispatch", "sha256:test", "lease", call.device, "echo", "echo",
			`{"message":"SYNTHETIC_AUDIT_SECRET"}`, "SUCCEEDED", `{"message":"SYNTHETIC_AUDIT_SECRET"}`, "raw error", call.created)
		if err != nil {
			t.Fatal(err)
		}
	}

	for _, token := range []string{agent, node} {
		h.do(t, token, "GET", "/v1/admin/calls", nil, http.StatusUnauthorized)
	}

	raw := h.do(t, h.admin, "GET", "/v1/admin/calls", nil, http.StatusOK)
	var result struct {
		Calls []map[string]any `json:"calls"`
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		t.Fatal(err)
	}
	if len(result.Calls) != 50 {
		t.Fatalf("default result count=%d want 50", len(result.Calls))
	}
	if result.Calls[0]["call_id"] != "c_fill_50" || result.Calls[1]["call_id"] != "c_fill_49" {
		t.Fatalf("not newest-first: first two records=%v %v", result.Calls[0]["call_id"], result.Calls[1]["call_id"])
	}
	for _, call := range result.Calls {
		for _, field := range []string{"params", "result", "error"} {
			if _, exists := call[field]; exists {
				t.Fatalf("response contains forbidden %q field: %s", field, raw)
			}
		}
		for _, field := range []string{"call_id", "lease_id", "device", "resource", "tool", "status", "created_at", "holder_user", "params_hash"} {
			if _, exists := call[field]; !exists {
				t.Fatalf("response missing %q field: %s", field, raw)
			}
		}
	}
	if strings.Contains(string(raw), "SYNTHETIC_AUDIT_SECRET") || strings.Contains(string(raw), "raw error") {
		t.Fatalf("response leaked stored call data: %s", raw)
	}
	if got := result.Calls[0]["holder_user"]; got != "u1" {
		t.Fatalf("holder_user=%v want u1", got)
	}
	if got := result.Calls[0]["params_hash"]; got != "sha256:test" {
		t.Fatalf("params_hash=%v", got)
	}

	filtered := h.do(t, h.admin, "GET", "/v1/admin/calls?device=mac1&since=25&limit=5", nil, http.StatusOK)
	if err := json.Unmarshal(filtered, &result); err != nil {
		t.Fatal(err)
	}
	if len(result.Calls) != 1 || result.Calls[0]["call_id"] != "c_new" {
		t.Fatalf("device/since filtering=%s want only c_new", filtered)
	}
	max := h.do(t, h.admin, "GET", "/v1/admin/calls?limit=500", nil, http.StatusOK)
	if err := json.Unmarshal(max, &result); err != nil {
		t.Fatal(err)
	}
	if len(result.Calls) != len(fixtures) {
		t.Fatalf("limit 500 returned %d records want %d", len(result.Calls), len(fixtures))
	}
	for _, path := range []string{"?limit=0", "?limit=501", "?limit=nope", "?since=not-a-timestamp"} {
		h.do(t, h.admin, "GET", "/v1/admin/calls"+path, nil, http.StatusBadRequest)
	}
}

func TestAdminCallsListNoRowsIsJSONArray(t *testing.T) {
	t.Parallel()
	h := startGateway(t)
	raw := h.do(t, h.admin, "GET", "/v1/admin/calls", nil, http.StatusOK)
	var result struct {
		Calls []json.RawMessage `json:"calls"`
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		t.Fatal(err)
	}
	if result.Calls == nil || len(result.Calls) != 0 {
		t.Fatalf("empty call list must be an empty array: %s", raw)
	}
}

func TestAdminCallsListRejectsRepeatedQueryParameters(t *testing.T) {
	t.Parallel()
	h := startGateway(t)
	for _, path := range []string{
		"?device=mac1&device=mac2",
		"?since=1&since=2",
		"?limit=1&limit=2",
	} {
		h.do(t, h.admin, "GET", "/v1/admin/calls"+path, nil, http.StatusBadRequest)
	}
}
