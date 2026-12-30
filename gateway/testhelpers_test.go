package gateway

import (
	"database/sql"
	"encoding/json"
	"testing"

	"github.com/zlxlabs/agent-remote-use/proto"
)

func (g *Gateway) insertDevice(name, tokenID string) error {
	_, err := g.db.Exec(
		`INSERT INTO devices(name, node_token_id, status, created_at) VALUES (?, ?, ?, ?)`,
		name, tokenID, proto.DeviceOffline, g.clock.Now().Unix(),
	)
	return err
}

func (g *Gateway) setDeviceStatus(name, status, version, bootID string) error {
	return g.persistDeviceStatus(g.db, name, status, version, bootID)
}

func (g *Gateway) createPairing(grantTokenID string, ttlSeconds int) (id, secret string, expiresAt int64, err error) {
	return g.createPairingWithReplace(grantTokenID, ttlSeconds, "")
}

func (g *Gateway) approvePairing(id string, resources []string) (device string, err error) {
	device, _, _, err = g.approvePairingDetailed(id, resources)
	return device, err
}

func (g *Gateway) pairingState(id string) (string, error) {
	var state string
	err := g.db.QueryRow(`SELECT state FROM pairings WHERE id = ?`, id).Scan(&state)
	if err == sql.ErrNoRows {
		return "", proto.NewError(proto.NOT_FOUND, "pairing not found")
	}
	return state, err
}

func (g *Gateway) pairingGrantCount(tokenID, device, resource string) (int, error) {
	var n int
	err := g.db.QueryRow(
		`SELECT COUNT(1) FROM token_resources WHERE token_id = ? AND device = ? AND resource = ?`,
		tokenID, device, resource,
	).Scan(&n)
	return n, err
}

func (g *Gateway) storageUsed() (int64, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.storageUsedLocked()
}

func (g *Gateway) writeToolUnavailable(device, resource, reason string) error {
	var bootID string
	if err := g.db.QueryRow(`SELECT boot_id FROM devices WHERE name = ?`, device).Scan(&bootID); err != nil {
		return err
	}
	return g.persistBootUnavailable(g.db, device, resource, bootID, reason)
}

// registerReclaimInFlight 在下发前登记在飞回收/重验资源；值是 ReclaimID。
func (g *Gateway) registerReclaimInFlight(device, reclaimID string, resources []string) {
	if len(resources) == 0 || reclaimID == "" {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.registerReclaimInFlightLocked(device, "", reclaimID, resources)
}

func (g *Gateway) validateResourceAdapters(resourceAdapters map[string]string) error {
	for resource, adapter := range resourceAdapters {
		if _, reason := g.declMismatchReason(adapter, resource); reason != "" {
			return proto.NewError(proto.BAD_REQUEST, reason)
		}
	}
	return nil
}

// encodeTestHello supplies real declaration digests for valid synthetic peers.
// Malformed hello tests send their raw bytes without using this helper.
func encodeTestHello(t *testing.T, g *Gateway, msg proto.WSMessage) []byte {
	t.Helper()
	if g == nil {
		g = &Gateway{decls: declRegistry} // Subprocess fixtures use the built-in registry.
	}
	if msg.AdapterDigests == nil {
		msg.AdapterDigests = make(map[string]string, len(msg.ResourceAdapters))
		for resource, adapter := range msg.ResourceAdapters {
			decl, _ := g.declMismatchReason(adapter, resource)
			decl.Resource = resource
			msg.AdapterDigests[resource] = proto.DeclDigest(decl)
		}
	}
	b, err := json.Marshal(msg)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func readyVerdicts(seq int64, resources ...string) []proto.ResourceVerdict {
	out := make([]proto.ResourceVerdict, 0, len(resources))
	for _, resource := range resources {
		out = append(out, proto.ResourceVerdict{Resource: resource, Clean: proto.CleanProven, Ready: true, Seq: seq})
	}
	return out
}

func failedVerdict(seq int64, resource, reason string) proto.ResourceVerdict {
	return proto.ResourceVerdict{Resource: resource, Clean: proto.CleanUnknown, Reason: reason, Seq: seq, ActorPossible: true}
}

func (g *Gateway) Disconnect(device string) {
	g.mu.Lock()
	s := g.conns[device]
	g.mu.Unlock()
	if s != nil {
		s.close("disconnect")
	}
}

// reportDeviceStatus exercises the session-guarded status entry point. Tests
// without a connected node register a temporary current session for the report.
func reportDeviceStatus(g *Gateway, device, status, reason string, readiness ...proto.ResourceReadiness) error {
	g.mu.Lock()
	sess := g.conns[device]
	temporary := sess == nil
	if temporary {
		sess = &wsSession{device: device}
		g.conns[device] = sess
	}
	g.mu.Unlock()
	err := g.applyWSDeviceStatus(sess, proto.WSMessage{Status: status, Reason: reason, ResourceReadiness: readiness})
	if temporary {
		g.mu.Lock()
		if g.conns[device] == sess {
			delete(g.conns, device)
		}
		g.mu.Unlock()
	}
	return err
}
