package gateway

import (
	"bytes"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/zlxlabs/agent-remote-use/proto"
)

func TestRunRequiresListenAndDataDir(t *testing.T) {
	err := Run("", t.TempDir(), 0)
	if !proto.Is(err, proto.BAD_REQUEST) {
		t.Fatalf("missing listen: %v", err)
	}
	err = Run("127.0.0.1:0", "", 0)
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
	h.addDevice(t, "a")
	h.addDevice(t, "b")
	// 离线设备拒绝租约（DEVICE_UNAVAILABLE），本测试关注的是写阻塞，
	// 故把两台设备置为在线。
	for _, name := range []string{"a", "b"} {
		if err := h.g.setDeviceStatus(name, proto.DeviceOnline, "1", "boot_test"); err != nil {
			t.Fatal(err)
		}
	}
	ag := h.createAgent(t, "a:echo", "b:echo")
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

func TestAgentResourceWhitelist(t *testing.T) {
	h := startGateway(t)
	h.addDevice(t, "mac1")
	h.addDevice(t, "mac2")
	create := func(resources string) string {
		t.Helper()
		raw := h.do(t, h.admin, "POST", "/v1/admin/tokens", map[string]string{
			"kind": proto.KindAgent, "user": "u1", "resources": resources,
		}, 200)
		var out struct {
			Token string `json:"token"`
		}
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatal(err)
		}
		return out.Token
	}

	badGrant := h.do(t, h.admin, "POST", "/v1/admin/tokens", map[string]string{
		"kind": proto.KindAgent, "user": "u1", "resources": "mac1:*",
	}, http.StatusBadRequest)
	var badGrantErr proto.Error
	if err := json.Unmarshal(badGrant, &badGrantErr); err != nil {
		t.Fatal(err)
	}
	if badGrantErr.Code != proto.BAD_REQUEST {
		t.Fatalf("wildcard grant want BAD_REQUEST, got %s body=%s", badGrantErr.Code, badGrant)
	}

	allowed := create("mac1:echo")
	// 离线设备拒绝租约，本测试只关心白名单，故把 mac1 置为在线。
	if err := h.g.setDeviceStatus("mac1", proto.DeviceOnline, "1", "boot_test"); err != nil {
		t.Fatal(err)
	}
	h.do(t, allowed, "POST", "/v1/leases", map[string]string{"device": "mac1", "resource": "echo"}, 200)
	denied := h.do(t, allowed, "POST", "/v1/leases", map[string]string{"device": "mac2", "resource": "echo"}, http.StatusUnauthorized)
	var deniedErr proto.Error
	if err := json.Unmarshal(denied, &deniedErr); err != nil {
		t.Fatal(err)
	}
	if deniedErr.Code != proto.UNAUTHORIZED {
		t.Fatalf("want UNAUTHORIZED, got %s body=%s", deniedErr.Code, denied)
	}
	var leases int
	if err := h.g.db.QueryRow(`SELECT COUNT(1) FROM leases`).Scan(&leases); err != nil {
		t.Fatal(err)
	}
	if leases != 1 {
		t.Fatalf("outside-whitelist request created a lease: count=%d", leases)
	}

	empty := create("")
	emptyDenied := h.do(t, empty, "POST", "/v1/leases", map[string]string{"device": "mac1", "resource": "echo"}, http.StatusUnauthorized)
	if err := json.Unmarshal(emptyDenied, &deniedErr); err != nil {
		t.Fatal(err)
	}
	if deniedErr.Code != proto.UNAUTHORIZED {
		t.Fatalf("empty whitelist want UNAUTHORIZED, got %s body=%s", deniedErr.Code, emptyDenied)
	}
	if err := h.g.db.QueryRow(`SELECT COUNT(1) FROM leases`).Scan(&leases); err != nil {
		t.Fatal(err)
	}
	if leases != 1 {
		t.Fatalf("empty-whitelist request created a lease: count=%d", leases)
	}

	listed := h.do(t, h.admin, "GET", "/v1/admin/tokens", nil, 200)
	if !bytes.Contains(listed, []byte(`"resources":["mac1:echo"]`)) || bytes.Contains(listed, []byte(`"hash"`)) || bytes.Contains(listed, []byte(allowed)) {
		t.Fatalf("token list must show whitelist but not token or hash: %s", listed)
	}
}
