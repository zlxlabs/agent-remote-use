package gateway

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/zlxlabs/agent-remote-use/lease"
	"github.com/zlxlabs/agent-remote-use/proto"
)

func TestEvidenceExportFindsPreviousLeaseForResource(t *testing.T) {
	clock := newStepClock()
	h := startGatewayClock(t, clock)
	node := dialFakeNode(t, h, "mac1", h.addDevice(t, "mac1"), map[string]string{
		"echo": "echo", lease.ResourceDesktop: "desktop",
	})
	const desktop = "mac1:" + lease.ResourceDesktop
	// B1 占用模型下过期经 updateReclaim 连带写租约 released_at，已结束前约的
	// ended_normally 恒为真；保留「上一租约未正常结束」的断言语义，前约经真实
	// 资源级归还交还 desktop，回收 OK 解除占用后租约仍持有 echo、保持进行中。
	firstAgent := h.createAgent(t, desktop, "mac1:echo")
	first := h.insertLeaseForToken(t, firstAgent, "mac1", lease.ResourceDesktop, "echo")
	clock.Add(time.Second)
	h.do(t, firstAgent, http.MethodPost, "/v1/leases/release", map[string]string{
		"lease_id": first.ID + ".handle-secret", "resource": lease.ResourceDesktop,
	}, http.StatusOK)
	if update := node.readFrame(t, "release pushes remaining grants"); update.Type != proto.WSLeaseUpdate ||
		update.Lease == nil || update.Lease.ID != first.ID {
		t.Fatalf("release update=%+v, want lease_update for %s", update, first.ID)
	}
	order := node.readFrame(t, "desktop reclaim dispatch")
	if order.Type != proto.WSReclaim || order.LeaseID != first.ID || order.ReclaimID == "" ||
		!slices.Equal(order.Resources, []string{lease.ResourceDesktop}) {
		t.Fatalf("desktop reclaim=%+v, want partial reclaim of %s", order, lease.ResourceDesktop)
	}
	node.send(t, proto.WSMessage{Type: proto.WSReclaimResult, Device: "mac1", LeaseID: first.ID,
		Op: order.Reason, Resources: order.Resources, Status: proto.ReclaimOK, ReclaimID: order.ReclaimID})
	waitFor(t, "desktop occupancy released", func() bool {
		var released bool
		return h.g.db.QueryRow(`SELECT released_at IS NOT NULL FROM lease_resources
			WHERE lease_id = ? AND resource = ?`, first.ID, lease.ResourceDesktop).Scan(&released) == nil && released
	})
	clock.Add(time.Second)
	agent := h.createAgent(t, desktop)
	current := h.insertLeaseForToken(t, agent, "mac1", lease.ResourceDesktop)

	req := httptest.NewRequest(http.MethodGet, "/v1/leases/"+current.ID+"/evidence", nil)
	req.Header.Set("Authorization", "Bearer "+agent)
	resp := httptest.NewRecorder()
	h.g.Handler().ServeHTTP(resp, req)
	if resp.Code != http.StatusOK {
		t.Fatalf("evidence status=%d, want 200", resp.Code)
	}
	record := evidenceJSONFromTar(t, resp.Body.Bytes())
	var previous map[string]struct {
		LeaseID       string `json:"lease_id"`
		EndedNormally *bool  `json:"ended_normally"`
	}
	if err := json.Unmarshal(record["previous_lease_ended_normally"], &previous); err != nil {
		t.Fatal(err)
	}
	p := previous[lease.ResourceDesktop]
	if p.LeaseID != first.ID || p.EndedNormally == nil || *p.EndedNormally {
		t.Fatalf("previous_lease_ended_normally=%s, want %s with ended_normally=false", record["previous_lease_ended_normally"], first.ID)
	}
}
