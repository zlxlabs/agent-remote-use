package main

import (
	"archive/tar"
	"bytes"
	"database/sql"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	_ "modernc.org/sqlite"
)

const syntheticAuditSecret = "SYNTHETIC_AUDIT_SECRET"

func sqliteCallParams(t *testing.T, dataDir, callID string) string {
	t.Helper()
	abs, err := filepath.Abs(filepath.Join(dataDir, "aru.db"))
	if err != nil {
		t.Fatal(err)
	}
	p := filepath.ToSlash(abs)
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	dsn := (&url.URL{Scheme: "file", Path: p, RawQuery: "mode=ro&_pragma=busy_timeout(5000)"}).String()
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var params string
	if err := db.QueryRow(`SELECT params FROM calls WHERE call_id = ?`, callID).Scan(&params); err != nil {
		t.Fatal(err)
	}
	return params
}

func evidenceJSONFromHTTPTar(t *testing.T, gwURL, leaseID, token string) []byte {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, gwURL+"/v1/leases/"+url.PathEscape(leaseID)+"/evidence", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("evidence export status=%d body=%s", resp.StatusCode, raw)
	}
	tr := tar.NewReader(bytes.NewReader(raw))
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			t.Fatal("evidence.json missing from tar")
		}
		if err != nil {
			t.Fatal(err)
		}
		if hdr.Name == "evidence.json" {
			b, err := io.ReadAll(tr)
			if err != nil {
				t.Fatal(err)
			}
			return b
		}
	}
}

func assertAuditRedacted(t *testing.T, label, stored string) {
	t.Helper()
	if strings.Contains(stored, syntheticAuditSecret) {
		t.Fatalf("%s leaked %s: %s", label, syntheticAuditSecret, stored)
	}
	if !strings.Contains(stored, `"hmac:`) {
		t.Fatalf("%s missing HMAC form: %s", label, stored)
	}
}

// TestE2EAuditRedactsEchoParams 经真实 CLI → 网关 → echo 节点发起调用，
// 断言 SQLite calls.params 与证据导出 HTTP tar 里的 evidence.json 都不含
// 合成秘密值，且都能看到 HMAC。改坏 auditParams 默认放行会红。
func TestE2EAuditRedactsEchoParams(t *testing.T) {
	dir := t.TempDir()
	admin := strings.TrimSpace(string(runCLI(t, aruBin, "gateway", "init", "--data-dir", dir)))
	gw := exec.Command(aruBin, "gateway", "run", "--listen", "127.0.0.1:0", "--data-dir", dir)
	gwURL := "http://" + startAndWait(t, gw, "listening on ")
	agent := mustAgentToken(t, gwURL, admin, "u1", "mac1:echo", "")
	stop, _ := startNodeProc(t, gwURL, mustDeviceToken(t, gwURL, admin, "mac1"), "mac1", t.TempDir())
	defer stop()
	waitCLIStatus(t, gwURL, admin, "mac1", "online")

	var lease struct {
		LeaseID string `json:"lease_id"`
	}
	if err := json.Unmarshal(runCLI(t, aruBin, "lease", "acquire", "--device", "mac1", "--resource", "echo", "--gateway", gwURL, "--token", agent), &lease); err != nil {
		t.Fatal(err)
	}
	params := `{"message":"` + syntheticAuditSecret + `"}`
	callRaw := runCLI(t, aruBin, "call",
		"--lease", lease.LeaseID, "--resource", "echo", "--tool", "echo",
		"--params", params, "--call-id", "c_audit_redact_echo",
		"--gateway", gwURL, "--token", agent)
	var callOut struct {
		Status string `json:"status"`
	}
	if err := json.Unmarshal(callRaw, &callOut); err != nil {
		t.Fatal(err, string(callRaw))
	}
	if callOut.Status != "SUCCEEDED" {
		t.Fatalf("status=%s body=%s", callOut.Status, callRaw)
	}

	stored := sqliteCallParams(t, dir, "c_audit_redact_echo")
	assertAuditRedacted(t, "calls.params", stored)

	evidenceJSON := evidenceJSONFromHTTPTar(t, gwURL, lease.LeaseID, agent)
	assertAuditRedacted(t, "evidence.json", string(evidenceJSON))
}
