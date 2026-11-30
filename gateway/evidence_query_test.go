package gateway

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/zlxlabs/agent-remote-use/lease"
)

func TestEvidenceExportFindsPreviousLeaseForResource(t *testing.T) {
	clock := newStepClock()
	h := startGatewayClock(t, clock)
	h.addDevice(t, "mac1")
	const desktop = "mac1:" + lease.ResourceDesktop
	first := h.insertLeaseForToken(t, h.createAgent(t, desktop), "mac1", lease.ResourceDesktop)
	clock.Add(time.Second)
	// 先经资源级归还解除桌面互斥，租约本身未整租归还，随后过期。
	if err := h.g.saveResourceReleased(first.ID, lease.ResourceDesktop, clock.Now()); err != nil {
		t.Fatal(err)
	}
	clock.Add(first.TTL)
	if expired, err := h.g.sweepExpired(clock.Now()); err != nil || len(expired) != 1 || expired[0].ID != first.ID {
		t.Fatalf("expired=%v err=%v, want first desktop lease", expired, err)
	}
	h.insertLeaseForToken(t, h.createAgent(t, "mac1:echo"), "mac1", "echo")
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
