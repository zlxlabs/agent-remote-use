package main

import (
	"database/sql"
	"net/url"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	_ "modernc.org/sqlite"
)

func sqliteLeaseResources(t *testing.T, dataDir, leaseID string) []string {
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
	rows, err := db.Query(`SELECT resource FROM lease_resources WHERE lease_id = ? AND released_at IS NULL ORDER BY resource`, leaseID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var resource string
		if err := rows.Scan(&resource); err != nil {
			t.Fatal(err)
		}
		out = append(out, resource)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// TestE2ECLIResourceNamesAndOldNamesFail 从 CLI 简写出发，经真实网关和节点，
// 断言 lease_resources 落库为新名；旧名申请与旧名令牌 fail fast。
func TestE2ECLIResourceNamesAndOldNamesFail(t *testing.T) {
	dir := t.TempDir()
	admin := strings.TrimSpace(string(runCLI(t, aruBin, "gateway", "init", "--data-dir", dir)))
	gw := exec.Command(aruBin, "gateway", "run", "--listen", "127.0.0.1:0", "--data-dir", dir)
	gwURL := "http://" + startAndWait(t, gw, "listening on ")

	agent := mustAgentToken(t, gwURL, admin, "u1",
		"mac1:desktop:agent-desktop,mac1:browser:webbridge:work,mac1:browser:ego:work", "")
	oldTok := mustAgentToken(t, gwURL, admin, "old", "mac1:desktop,mac1:browser:work", "")
	dev := mustDeviceToken(t, gwURL, admin, "mac1")

	nodeDir := t.TempDir()
	writeWebbridgeProfiles(t, nodeDir, "work")
	nd := exec.Command(aruBin, "node", "run",
		"--gateway", gwURL, "--token", dev, "--device", "mac1",
		"--data-dir", nodeDir, "--desktop-bin", fakeDesktopBin(t))
	startAndWait(t, nd, "connected boot_id=")
	waitCLIStatus(t, gwURL, admin, "mac1", "online")

	desktopID := acquireLeaseID(t, gwURL, agent, "--device", "mac1", "--desktop")
	if got := sqliteLeaseResources(t, dir, desktopID); len(got) != 1 || got[0] != "desktop:agent-desktop" {
		t.Fatalf("lease_resources after --desktop = %v", got)
	}
	runCLI(t, aruBin, "lease", "release", "--lease", desktopID, "--gateway", gwURL, "--token", agent)

	browserID := acquireLeaseID(t, gwURL, agent, "--device", "mac1", "--browser", "webbridge:work")
	if got := sqliteLeaseResources(t, dir, browserID); len(got) != 1 || got[0] != "browser:webbridge:work" {
		t.Fatalf("lease_resources after --browser webbridge:work = %v", got)
	}
	runCLI(t, aruBin, "lease", "release", "--lease", browserID, "--gateway", gwURL, "--token", agent)

	runCLIErr(t, "DEVICE_UNAVAILABLE", "lease", "acquire", "--device", "mac1", "--resource", "desktop",
		"--gateway", gwURL, "--token", agent)
	runCLIErr(t, "DEVICE_UNAVAILABLE", "lease", "acquire", "--device", "mac1", "--resource", "browser:work",
		"--gateway", gwURL, "--token", agent)
	runCLIErr(t, "backend", "lease", "acquire", "--device", "mac1", "--browser", "work",
		"--gateway", gwURL, "--token", agent)
	runCLIErr(t, "UNAUTHORIZED", "lease", "acquire", "--device", "mac1", "--desktop",
		"--gateway", gwURL, "--token", oldTok)
}
