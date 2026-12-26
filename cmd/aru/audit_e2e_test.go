package main

import (
	"bytes"
	"encoding/json"
	"testing"
)

func TestE2EAdminAuditListReturnsRedactedCallFromCLI(t *testing.T) {
	t.Parallel()
	gwURL, admin, agent, nodeTok := setupE2E(t, 0)
	stop, _ := startNodeProc(t, gwURL, nodeTok, "mac1", t.TempDir())
	defer stop()
	waitCLIStatus(t, gwURL, admin, "mac1", "online")

	leaseRaw := runCLI(t, aruBin, "lease", "acquire", "--holder", "aru-test", "--device", "mac1", "--resource", "echo", "--gateway", gwURL, "--token", agent)
	var acquired struct {
		LeaseID string `json:"lease"`
	}
	if err := json.Unmarshal(leaseRaw, &acquired); err != nil {
		t.Fatal(err, string(leaseRaw))
	}
	const secret = "SYNTHETIC_ADMIN_AUDIT_PARAMETER"
	const callID = "c_admin_audit_cli"
	callRaw := runCLI(t, aruBin, "call",
		"--lease", acquired.LeaseID, "--resource", "echo", "--tool", "echo",
		"--params", `{"message":"`+secret+`"}`, "--call-id", callID,
		"--gateway", gwURL, "--token", agent)
	var callResult struct {
		Status string `json:"status"`
	}
	if err := json.Unmarshal(callRaw, &callResult); err != nil {
		t.Fatal(err, string(callRaw))
	}
	if callResult.Status != "SUCCEEDED" {
		t.Fatalf("call status=%s body=%s", callResult.Status, callRaw)
	}

	output := runCLI(t, aruBin, "admin", "audit", "list", "--limit", "5", "--gateway", gwURL, "--token", admin)
	if !bytes.Contains(output, []byte(callID)) {
		t.Fatalf("CLI audit output missing call %s: %s", callID, output)
	}
	if bytes.Contains(output, []byte(secret)) {
		t.Fatalf("CLI audit output leaked invocation parameter %q: %s", secret, output)
	}
	var listed struct {
		Calls []struct {
			CallID string `json:"call_id"`
		} `json:"calls"`
	}
	if err := json.Unmarshal(output, &listed); err != nil {
		t.Fatalf("CLI output is not JSON: %v: %s", err, output)
	}
	found := false
	for _, call := range listed.Calls {
		if call.CallID == callID {
			found = true
		}
	}
	if !found {
		t.Fatalf("call %s not present in decoded CLI JSON: %s", callID, output)
	}
}
