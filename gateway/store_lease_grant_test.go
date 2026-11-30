package gateway

import (
	"testing"
	"time"

	"github.com/zlxlabs/agent-remote-use/proto"
)

func TestQueuedGrantRechecksResourceWhitelist(t *testing.T) {
	h := startGateway(t)
	const desktop = "desktop:agent-desktop"
	h.addDevice(t, "mac1")
	h.declareResources(t, "mac1", "echo", desktop)
	setOnline(t, h, "mac1")
	bearer := h.createAgent(t, "mac1:echo", "mac1:"+desktop)
	id, err := h.g.lookupToken(bearer)
	if err != nil {
		t.Fatal(err)
	}
	// 模拟候选已冻结、授予前白名单变化；不依赖排队 goroutine 的调度。
	g := h.g
	now := g.clock.Now().UTC()
	entry := &queueEntry{
		devices: []string{"mac1"}, tokenID: id.tokenID, wants: []string{"echo", desktop},
		ttl: time.Minute, deadline: now.Add(time.Minute), ch: make(chan queueResult, 1),
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.enqueueLocked(entry)
	if _, err := g.db.Exec(`DELETE FROM token_resources WHERE token_id = ? AND device = ? AND resource = ?`, id.tokenID, "mac1", desktop); err != nil {
		t.Fatal(err)
	}
	granted, err := g.pumpLocked(now, "mac1")
	if err != nil || len(granted) != 0 {
		t.Fatalf("queue granted %d leases, want 0; pump error=%v", len(granted), err)
	}
	select {
	case result := <-entry.ch:
		if result.l != nil || !proto.Is(result.err, proto.UNAUTHORIZED) {
			t.Fatalf("queue result lease=%v error=%v, want UNAUTHORIZED", result.l != nil, result.err)
		}
	default:
		t.Fatal("denied queue entry did not receive a terminal result")
	}
	var leases, resources int
	if err := g.db.QueryRow(`SELECT (SELECT count(*) FROM leases), (SELECT count(*) FROM lease_resources)`).Scan(&leases, &resources); err != nil {
		t.Fatal(err)
	}
	if leases != 0 || resources != 0 {
		t.Fatalf("denied grant persisted %d leases and %d resources, want none", leases, resources)
	}
}
