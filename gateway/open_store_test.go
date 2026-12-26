package gateway

import (
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"github.com/zlxlabs/agent-remote-use/lease"
	"github.com/zlxlabs/agent-remote-use/proto"
)

type cliGatewayState struct {
	expiresAt      int64
	deviceStatus   string
	reportedStatus string
	lastSeen       sql.NullInt64
	lastAlive      int64
}

func TestCLIOpensDoNotRecoverGatewayState(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		run  func(dataDir, agentToken string) error
	}{
		{
			name: "LocalAgentTokenID",
			run: func(dataDir, agentToken string) error {
				_, err := LocalAgentTokenID(dataDir, agentToken)
				return err
			},
		},
		{
			name: "ReconcileLocal",
			run: func(dataDir, agentToken string) error {
				_, err := ReconcileLocal(dataDir, filepath.Join(dataDir, "agent.token"),
					[]string{"127.0.0.1:8443"}, []string{"https://127.0.0.1:8443"})
				return err
			},
		},
		{
			name: "Init",
			run: func(dataDir, _ string) error {
				_, err := Init(dataDir)
				return err
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dataDir := t.TempDir()
			agentToken, before := seedCLIRecoverableState(t, dataDir)

			if err := tc.run(dataDir, agentToken); err != nil {
				t.Fatal(err)
			}
			after := readCLIGatewayState(t, dataDir)
			if after != before {
				t.Fatalf("CLI %s changed persisted gateway state: before=%+v after=%+v", tc.name, before, after)
			}
		})
	}
}

func seedCLIRecoverableState(t *testing.T, dataDir string) (string, cliGatewayState) {
	t.Helper()
	now := time.Now().UTC().Truncate(time.Second)
	g, err := openStore(dataDir, &manualClock{t: now})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = g.Close() })

	agentToken, agentRecord, err := newToken(proto.KindAgent, "cli-test", "")
	if err != nil {
		t.Fatal(err)
	}
	agentRecord.resources = []resourceGrant{{device: "cli-device", resource: "echo"}}
	if err := g.insertToken(agentRecord); err != nil {
		t.Fatal(err)
	}
	_, nodeRecord, err := newToken(proto.KindNode, "", "cli-device")
	if err != nil {
		t.Fatal(err)
	}
	if err := g.insertToken(nodeRecord); err != nil {
		t.Fatal(err)
	}
	if err := g.insertDevice("cli-device", nodeRecord.id); err != nil {
		t.Fatal(err)
	}
	if err := g.setDeviceStatus("cli-device", proto.DeviceOnline, "1", "cli-boot"); err != nil {
		t.Fatal(err)
	}
	storedLease := lease.Acquire(now.Add(-30*time.Minute), "cli-held-lease", "cli-device", agentRecord.id, []string{"echo"}, time.Hour)
	if err := g.insertLease(storedLease); err != nil {
		t.Fatal(err)
	}
	if err := g.writeAlive(now.Add(-10 * time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := g.Close(); err != nil {
		t.Fatal(err)
	}
	return agentToken, readCLIGatewayState(t, dataDir)
}

func readCLIGatewayState(t *testing.T, dataDir string) cliGatewayState {
	t.Helper()
	db, err := sql.Open("sqlite", sqliteDSN(filepath.Join(dataDir, "aru.db")))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	var state cliGatewayState
	if err := db.QueryRow(`SELECT expires_at FROM leases WHERE id = 'cli-held-lease'`).Scan(&state.expiresAt); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`SELECT status, reported_status, last_seen FROM devices WHERE name = 'cli-device'`).Scan(
		&state.deviceStatus, &state.reportedStatus, &state.lastSeen,
	); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`SELECT value FROM gateway_state WHERE key = 'last_alive'`).Scan(&state.lastAlive); err != nil {
		t.Fatal(err)
	}
	return state
}
