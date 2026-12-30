package gateway

import (
	"context"
	"database/sql"
	"net/http"
	"slices"
	"testing"

	"github.com/zlxlabs/agent-remote-use/lease"
	"github.com/zlxlabs/agent-remote-use/proto"
)

// fsReclaimTerminalState 读取伴随资源行的回收失败终态与租约 pending 标记。
func fsReclaimTerminalState(t *testing.T, h *harness, leaseID string) (failed sql.NullInt64, errText string, released bool, pending any) {
	t.Helper()
	if err := h.g.db.QueryRow(`SELECT reclaim_failed_at, reclaim_error, released_at IS NOT NULL FROM lease_resources
		WHERE lease_id = ? AND resource = ?`, leaseID, lease.ResourceFS).Scan(&failed, &errText, &released); err != nil {
		t.Fatal(err)
	}
	if err := h.g.db.QueryRow(`SELECT reclaim_pending_at FROM leases WHERE id = ?`, leaseID).Scan(&pending); err != nil {
		t.Fatal(err)
	}
	return failed, errText, released, pending
}

// fs 回收失败终态（#449 A1）：fs verdict 判定未清洁后 fs 行落
// lease_resources.reclaim_failed_at（不写设备级 resource_states）、租约
// reclaim_pending_at 清零、对账不再重发 WSReclaim；其他租约仍可申请同设备
// fs；removeDevice 在 clear 前报 CONFLICT，admin clear 重清成功后占用解除、
// 设备可移除。
func TestFSReclaimFailureEndsPendingAndAdminClearRestores(t *testing.T) {
	t.Parallel()
	h := startGateway(t)
	nodeTok := h.addDevice(t, "mac1")
	node := dialFakeNode(t, h, "mac1", nodeTok, map[string]string{lease.ResourceFS: "fs"})
	a := h.createAgent(t, "mac1:"+lease.ResourceFS)
	b := h.createAgent(t, "mac1:"+lease.ResourceFS)
	handle := leaseIDFrom(t, acquireBody(t, h, a, map[string]any{
		"device": "mac1", "resources": []string{lease.ResourceFS},
	}, http.StatusOK))
	id := leaseRawID(handle)
	grant := node.readFrame(t, "fs grant")
	if grant.Type != proto.WSLeaseUpdate || grant.Op != "grant" || grant.Lease == nil ||
		!slices.Equal(grant.Lease.Resources, []string{lease.ResourceFS}) {
		t.Fatalf("grant=%+v", grant)
	}

	h.do(t, a, http.MethodPost, "/v1/leases/release", map[string]string{"lease_id": handle}, http.StatusOK)
	if update := node.readFrame(t, "release update"); update.Type != proto.WSLeaseUpdate || update.Op != "release" {
		t.Fatalf("release update=%+v", update)
	}
	order := node.readFrame(t, "reclaim dispatch")
	if order.Type != proto.WSReclaim || order.LeaseID != id || order.ReclaimID == "" ||
		len(order.Resources) != 0 || !slices.Equal(order.LeaseResources, []string{lease.ResourceFS}) {
		t.Fatalf("reclaim=%+v", order)
	}
	// The fixture emits an unclean v6 verdict for the failed fs cleanup.
	node.send(t, proto.WSMessage{Type: proto.WSReclaimResult, Device: "mac1", LeaseID: id,
		Op: order.Reason, Status: proto.ReclaimQuarantine, Error: "fs cleanup failed", ReclaimID: order.ReclaimID})

	waitFor(t, "fs failure terminal persisted and pending cleared", func() bool {
		failed, errText, released, pending := fsReclaimTerminalState(t, h, id)
		return failed.Valid && errText == "fs cleanup failed" && !released && pending == nil
	})
	var stateRows int
	if err := h.g.db.QueryRow(`SELECT COUNT(*) FROM resource_states WHERE device = 'mac1' AND resource = ?`,
		lease.ResourceFS).Scan(&stateRows); err != nil || stateRows != 0 {
		t.Fatalf("companion failure must not touch device-level resource_states: rows=%d err=%v", stateRows, err)
	}
	// 终态后对账不得再下发；节点沉默是「无重发」的正证。
	// （负读超时会关掉这条连接，重发缺陷在网关侧补发帧时即暴露；
	// 后续流程重拨新节点继续。）
	h.g.reconcilePendingReclaims()
	node.expectSilence(t, "terminal fs failure must not redispatch WSReclaim")

	// 其他租约可正常申请并使用同设备 fs。
	node = dialStatusNode(t, h, "mac1", nodeTok, "boot_fs_restarted", map[string]string{lease.ResourceFS: "fs"})
	second := leaseIDFrom(t, acquireBody(t, h, b, map[string]any{
		"device": "mac1", "resources": []string{lease.ResourceFS},
	}, http.StatusOK))
	grant2 := node.readFrame(t, "second fs grant")
	if grant2.Type != proto.WSLeaseUpdate || grant2.Lease == nil || !slices.Equal(grant2.Lease.Resources, []string{lease.ResourceFS}) {
		t.Fatalf("second grant=%+v", grant2)
	}
	h.do(t, b, http.MethodPost, "/v1/leases/release", map[string]string{"lease_id": second}, http.StatusOK)
	node.readFrame(t, "second release update")
	order2 := node.readFrame(t, "second reclaim dispatch")
	if order2.Type != proto.WSReclaim || order2.LeaseID != leaseRawID(second) || order2.ReclaimID == "" {
		t.Fatalf("second reclaim=%+v", order2)
	}
	node.send(t, proto.WSMessage{Type: proto.WSReclaimResult, Device: "mac1", LeaseID: leaseRawID(second),
		Op: order2.Reason, Status: proto.ReclaimOK, ReclaimID: order2.ReclaimID})
	waitFor(t, "second fs occupancy released", func() bool {
		var released bool
		return h.g.db.QueryRow(`SELECT released_at IS NOT NULL FROM lease_resources
			WHERE lease_id = ? AND resource = ?`, leaseRawID(second), lease.ResourceFS).Scan(&released) == nil && released
	})

	// 失败终态行保留占用：removeDevice 在 clear 前必须 CONFLICT。
	h.do(t, h.admin, http.MethodPost, "/v1/admin/devices/remove", map[string]string{"name": "mac1"}, http.StatusConflict)

	// admin clear 收集失败伴随行并下发重清（节点收到 reclaim_clear [fs]）。
	h.do(t, h.admin, http.MethodPost, "/v1/admin/devices/clear", map[string]string{"name": "mac1"}, http.StatusOK)
	clear := node.readFrame(t, "admin clear of failed fs")
	if clear.Type != proto.WSReclaimClear || clear.Op != "clear" || clear.LeaseID != id ||
		!clear.LeaseEnded || !slices.Equal(clear.Resources, []string{lease.ResourceFS}) {
		t.Fatalf("clear=%+v", clear)
	}
	node.send(t, proto.WSMessage{Type: proto.WSReclaimResult, Device: "mac1", LeaseID: id,
		Op: "clear", Status: proto.ReclaimOK, ReclaimID: clear.ReclaimID, Resources: clear.Resources})
	waitFor(t, "admin clear released failed fs occupancy", func() bool {
		failed, _, released, _ := fsReclaimTerminalState(t, h, id)
		return !failed.Valid && released
	})
	pumpDone := make(chan struct{})
	go func() {
		defer close(pumpDone)
		for {
			if _, _, err := node.conn.Read(context.Background()); err != nil {
				return
			}
		}
	}()
	t.Cleanup(func() {
		_ = node.conn.CloseNow()
		<-pumpDone
	})
	h.do(t, h.admin, http.MethodPost, "/v1/admin/devices/remove", map[string]string{"name": "mac1"}, http.StatusOK)
	<-pumpDone
}

// 缺 reason 的伴随待回收：写租约级失败终态并清 pending，不下发帧（#449 A1）。
func TestFSReclaimMissingReasonWritesTerminalState(t *testing.T) {
	t.Parallel()
	h := startGateway(t)
	node := dialFakeNode(t, h, "mac1", h.addDevice(t, "mac1"), map[string]string{lease.ResourceFS: "fs"})
	a := h.createAgent(t, "mac1:"+lease.ResourceFS)
	l := h.insertLeaseForToken(t, a, "mac1", lease.ResourceFS)
	markLeasePending(t, h, l.ID, "")

	h.g.reconcilePendingReclaims()
	node.expectSilence(t, "missing-reason companion reclaim must not dispatch")
	failed, _, released, pending := fsReclaimTerminalState(t, h, l.ID)
	if !failed.Valid || released || pending != nil {
		t.Fatalf("missing-reason companion must land terminal state and clear pending: failed=%v released=%v pending=%v", failed.Valid, released, pending)
	}
}
