package gateway

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/zlxlabs/agent-remote-use/proto"
)

func TestRunRequiresListenAndDataDir(t *testing.T) {
	err := Run("", t.TempDir())
	if !proto.Is(err, proto.BAD_REQUEST) {
		t.Fatalf("missing listen: %v", err)
	}
	err = Run("127.0.0.1:0", "")
	if !proto.Is(err, proto.BAD_REQUEST) {
		t.Fatalf("missing data-dir: %v", err)
	}
}

func TestTokenNotStoredPlaintext(t *testing.T) {
	dir := t.TempDir()
	admin, err := Init(dir)
	if err != nil {
		t.Fatal(err)
	}
	if admin == "" {
		t.Fatal("empty admin token")
	}
	db := filepath.Join(dir, "aru.db")
	raw, err := os.ReadFile(db)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(raw, []byte(admin)) {
		t.Fatal("plaintext admin token present in sqlite file")
	}
	wal := filepath.Join(dir, "aru.db-wal")
	if b, err := os.ReadFile(wal); err == nil {
		if bytes.Contains(b, []byte(admin)) {
			t.Fatal("plaintext admin token present in wal")
		}
	}
}

func TestAcquireNotBlockedByPeerWrite(t *testing.T) {
	h := startGateway(t)
	ag := h.createAgent(t)
	h.addDevice(t, "a")
	h.addDevice(t, "b")
	en, bl := make(chan struct{}, 1), make(chan struct{})
	h.g.mu.Lock()
	h.g.conns["a"] = &wsSession{device: "a", writeEntered: en, blockWrite: bl}
	h.g.mu.Unlock()
	done := make(chan struct{})
	go func() {
		h.do(t, ag, "POST", "/v1/leases", map[string]string{"device": "a", "resource": "echo"}, 200)
		close(done)
	}()
	select {
	case <-en:
	case <-time.After(10 * time.Second):
		t.Fatal("stall")
	}
	if raw := h.do(t, ag, "POST", "/v1/leases", map[string]string{"device": "b", "resource": "echo"}, 200); !bytes.Contains(raw, []byte("lease_id")) {
		t.Fatal(string(raw))
	}
	close(bl)
	<-done
}
