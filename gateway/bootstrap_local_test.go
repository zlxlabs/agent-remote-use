package gateway

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/zlxlabs/agent-remote-use/lease"
)

func TestReconcileLocalIsIdempotent(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	tokenPath := filepath.Join(dir, "agent.token")
	listen := []string{"192.168.1.10:8443"}
	addrs := []string{"https://192.168.1.10:8443"}
	firstPin, err := ReconcileLocal(dir, tokenPath, listen, addrs)
	if err != nil {
		t.Fatal(err)
	}
	listenPath := filepath.Join(dir, "listen.json")
	firstListen, err := os.ReadFile(listenPath)
	if err != nil {
		t.Fatal(err)
	}
	firstToken, err := os.ReadFile(tokenPath)
	if err != nil {
		t.Fatal(err)
	}
	firstID, err := LocalAgentTokenID(dir, string(bytes.TrimSpace(firstToken)))
	if err != nil {
		t.Fatal(err)
	}
	secondPin, err := ReconcileLocal(dir, tokenPath, listen, addrs)
	if err != nil {
		t.Fatal(err)
	}
	secondListen, err := os.ReadFile(listenPath)
	if err != nil {
		t.Fatal(err)
	}
	secondToken, err := os.ReadFile(tokenPath)
	if err != nil {
		t.Fatal(err)
	}
	secondID, err := LocalAgentTokenID(dir, string(bytes.TrimSpace(secondToken)))
	if err != nil {
		t.Fatal(err)
	}
	if firstPin != secondPin || firstID != secondID || !bytes.Equal(firstListen, secondListen) {
		t.Fatalf("second reconcile rotated state: pins=%q/%q agent_ids=%q/%q listen_equal=%v",
			firstPin, secondPin, firstID, secondID, bytes.Equal(firstListen, secondListen))
	}
	g, err := Open(dir, lease.SystemClock{})
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()
	var agentCount, adminCount int
	if err := g.db.QueryRow(`SELECT COUNT(1) FROM tokens WHERE kind = 'agent' AND revoked_at IS NULL`).Scan(&agentCount); err != nil {
		t.Fatal(err)
	}
	if err := g.db.QueryRow(`SELECT COUNT(1) FROM tokens WHERE kind = 'admin' AND revoked_at IS NULL`).Scan(&adminCount); err != nil {
		t.Fatal(err)
	}
	if agentCount != 1 || adminCount != 1 {
		t.Fatalf("token counts agent=%d admin=%d, want 1 each", agentCount, adminCount)
	}
	for _, path := range []string{tokenPath, filepath.Join(dir, "admin.token"), listenPath} {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o600 {
			t.Errorf("%s mode=%04o, want 0600", path, info.Mode().Perm())
		}
	}
}

func TestReconcileLocalRejectsTokenForWrongKind(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	admin, err := Init(dir)
	if err != nil {
		t.Fatal(err)
	}
	tokenPath := filepath.Join(dir, "admin-as-agent.token")
	if err := os.WriteFile(tokenPath, []byte(admin+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err = ReconcileLocal(dir, tokenPath, []string{"192.168.1.10:8443"}, []string{"https://192.168.1.10:8443"})
	if err == nil {
		t.Fatal("admin token_file accepted as local agent token")
	}
}

func TestReconcileLocalRequiresMatchedListenerAddresses(t *testing.T) {
	t.Parallel()
	_, err := ReconcileLocal(t.TempDir(), filepath.Join(t.TempDir(), "agent.token"), []string{"127.0.0.1:1"}, nil)
	if err == nil {
		t.Fatal("mismatched listener/addrs accepted")
	}
}
