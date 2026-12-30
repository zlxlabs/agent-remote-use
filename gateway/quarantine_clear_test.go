package gateway

import (
	"encoding/json"
	"net/http"
	"slices"
	"testing"

	"github.com/zlxlabs/agent-remote-use/lease"
	"github.com/zlxlabs/agent-remote-use/proto"
)

// exec-lease-headless-allowed：只申请 exec 的租约在申请时成功（#313 解除
// 强绑桌面），exec 与桌面混租仍成功。改坏 handleLeaseAcquire 让单独 exec
// 重新被拒本测试红。
func TestAcquireExecRequiresDesktop(t *testing.T) {
	t.Parallel()
	h := startGateway(t)
	h.addDevice(t, "mac1")
	setOnline(t, h, "mac1")
	h.declareResources(t, "mac1", "exec", "desktop:agent-desktop")
	a := h.createAgent(t, "mac1:exec", "mac1:desktop:agent-desktop")
	execOnly := acquireBody(t, h, a, map[string]any{
		"holder": "t", "device": "mac1", "resources": []string{"exec"},
	}, http.StatusOK)
	if got := errCode(t, execOnly); got != "" {
		t.Fatalf("exec-only acquire err=%s body=%s", got, execOnly)
	}
	// 完成真实归还状态机后，exec-only 与混租两条授予路径都仍可用。
	leaseID := leaseIDFrom(t, execOnly)
	h.do(t, a, "POST", "/v1/leases/release", map[string]string{"lease_id": leaseID}, http.StatusOK)
	seedReclaimID(t, h, "mac1", "rcl_exec", "exec")
	h.g.applyReclaimResult(proto.WSMessage{Type: proto.WSReclaimResult, Device: "mac1", LeaseID: leaseRawID(leaseID),
		ReclaimID: "rcl_exec", Op: proto.ReclaimRelease, Status: proto.ReclaimOK, ResourceVerdicts: readyVerdicts(1, "exec")})
	acquireBody(t, h, a, map[string]any{
		"holder": "t", "device": "mac1", "resources": []string{"exec", "desktop:agent-desktop"},
	}, http.StatusOK)
}

// quarantine-holder-clear-end-to-end：桌面租约触发 restart 隔离后，status
// 隔离行写 caused_by_lease/caused_by_holder 且不再有裸 lease_id；原持有者
// 出示句柄调用 clear-quarantine，网关只对本租约触发的资源下发 clear 帧，
// 节点回执 ok 后资源恢复可用。改坏 routes_status.go 的隔离行字段或
// quarantine_clear.go 的下发路径本测试红。
func TestHolderClearQuarantineRestart(t *testing.T) {
	t.Parallel()
	h := startGateway(t)
	nodeTok := h.addDevice(t, "mac1")
	node := dialStatusNode(t, h, "mac1", nodeTok, "boot_holder", map[string]string{"desktop:agent-desktop": "desktop"})
	a := h.createAgent(t, "mac1:desktop:agent-desktop")
	handle := leaseIDFrom(t, acquireBody(t, h, a, map[string]any{
		"device": "mac1", "holder": "aru-test", "resources": []string{"desktop:agent-desktop"},
	}, http.StatusOK))
	if grant := node.readFrame(t, "grant"); grant.Type != proto.WSLeaseUpdate {
		t.Fatalf("frame=%+v want lease_update", grant)
	}
	rawID := leaseRawID(handle)
	markLeaseEndedForQuarantine(t, h, rawID, proto.ReclaimRestart)
	if err := h.g.writeQuarantined("mac1", "desktop:agent-desktop", proto.ReclaimRestart, rawID, "", false); err != nil {
		t.Fatal(err)
	}

	raw := h.do(t, h.admin, "GET", "/v1/status", nil, http.StatusOK)
	row := statusResourceJSON(t, raw, "mac1", "desktop:agent-desktop")
	if row["caused_by_lease"] != rawID {
		t.Fatalf("caused_by_lease=%v want %s body=%s", row["caused_by_lease"], rawID, raw)
	}
	if row["caused_by_holder"] != "aru-test" {
		t.Fatalf("caused_by_holder=%v want aru-test body=%s", row["caused_by_holder"], raw)
	}
	if _, ok := row["lease_id"]; ok {
		t.Fatalf("quarantined row must not carry bare lease_id: %v", row)
	}

	raw = h.do(t, a, "POST", "/v1/leases/clear-quarantine", map[string]any{"lease": handle}, http.StatusOK)
	device, resources := decodePending(t, raw)
	if device != "mac1" || !slices.Equal(resources, []string{"desktop:agent-desktop"}) {
		t.Fatalf("pending=%s/%v want mac1/[desktop], body=%s", device, resources, raw)
	}
	frame := node.readFrame(t, "clear dispatch")
	if frame.Type != proto.WSReclaimClear || frame.Op != "clear" || frame.LeaseID != rawID ||
		!slices.Equal(frame.Resources, []string{"desktop:agent-desktop"}) {
		t.Fatalf("clear frame=%+v want reclaim_clear op=clear lease=%s resources=[desktop]", frame, rawID)
	}
	node.send(t, proto.WSMessage{
		Type: proto.WSReclaimResult, Op: "clear", LeaseID: rawID, Device: "mac1",
		Resources: frame.Resources, Status: proto.ReclaimOK, ReclaimID: frame.ReclaimID,
	})
	waitResourceClean(t, h, "mac1", "desktop:agent-desktop")
}

// quarantine-holder-clear-handle-checks：裸租约号、错 secret、以及「另一个
// 租约的句柄」都不能解除隔离；资源保持隔离。改坏句柄校验或目标选取本测试红。
func TestHolderClearQuarantineHandleChecks(t *testing.T) {
	t.Parallel()
	h := startGateway(t)
	nodeTok := h.addDevice(t, "mac1")
	node := dialStatusNode(t, h, "mac1", nodeTok, "boot_checks", map[string]string{
		"desktop:agent-desktop": "desktop", "browser:webbridge:work": "webbridge",
	})
	a := h.createAgent(t, "mac1:desktop:agent-desktop")
	idA, err := h.g.lookupToken(a)
	if err != nil {
		t.Fatal(err)
	}
	handle := leaseIDFrom(t, acquireBody(t, h, a, map[string]any{
		"device": "mac1", "holder": "t", "resources": []string{"desktop:agent-desktop"},
	}, http.StatusOK))
	node.readFrame(t, "grant")
	rawID := leaseRawID(handle)
	// 第二个租约：同令牌、合法句柄，但从未触发任何隔离。桌面与浏览器互斥，
	// 活跃桌面租约挡住真实申请，直接造数（隔离行造数同法，先例
	// client/status_table_test.go fixture）。
	handle2 := "l_other_check.secret-2"
	if _, err := h.g.db.Exec(`INSERT INTO leases(id, device, holder_token_id, ttl_seconds, created_at, expires_at, holder_key_hash, holder_label)
		VALUES ('l_other_check', 'mac1', ?, 300, ?, ?, ?, 't2')`,
		idA.tokenID, h.g.clock.Now().Unix(), h.g.clock.Now().Unix()+300, hashToken("secret-2")); err != nil {
		t.Fatal(err)
	}
	markLeaseEndedForQuarantine(t, h, rawID, proto.ReclaimRestart)
	if err := h.g.writeQuarantined("mac1", "desktop:agent-desktop", proto.ReclaimRestart, rawID, "", false); err != nil {
		t.Fatal(err)
	}

	// 裸租约号：不是句柄形状，UNAUTHORIZED。
	raw := h.do(t, a, "POST", "/v1/leases/clear-quarantine", map[string]any{"lease": rawID}, http.StatusUnauthorized)
	if got := errCode(t, raw); got != proto.UNAUTHORIZED {
		t.Fatalf("bare id err=%s want UNAUTHORIZED body=%s", got, raw)
	}
	// 另一租约的 secret 拼本租约号：句柄校验失败，UNAUTHORIZED。
	raw = h.do(t, a, "POST", "/v1/leases/clear-quarantine", map[string]any{"lease": rawID + ".secret-2"}, http.StatusUnauthorized)
	if got := errCode(t, raw); got != proto.UNAUTHORIZED {
		t.Fatalf("wrong secret err=%s want UNAUTHORIZED body=%s", got, raw)
	}
	// 同令牌另一租约的合法句柄：校验通过但没有它触发的隔离，CONFLICT。
	raw = h.do(t, a, "POST", "/v1/leases/clear-quarantine", map[string]any{"lease": handle2}, http.StatusConflict)
	if got := errCode(t, raw); got != proto.CONFLICT {
		t.Fatalf("unrelated handle err=%s want CONFLICT body=%s", got, raw)
	}
	var state string
	if err := h.g.db.QueryRow(`SELECT state FROM resource_states WHERE device = ? AND resource = ?`,
		"mac1", "desktop:agent-desktop").Scan(&state); err != nil || state != lease.StateQuarantined {
		t.Fatalf("resource state=%q err=%v, want quarantined kept", state, err)
	}
	node.expectSilence(t, "no clear dispatched for rejected calls")
}

// quarantine-holder-clear-revoked-admin-only：revoked（管理员回收）不归持有者
// 解除，返回 CONFLICT；admin device clear 对同一资源仍可下发。改坏 reason
// 白名单或 admin clear 路径本测试红。
func TestHolderClearQuarantineRevokedNeedsAdmin(t *testing.T) {
	t.Parallel()
	const desktop = "desktop:agent-desktop"
	h := startGateway(t)
	nodeTok := h.addDevice(t, "mac1")
	node := dialStatusNode(t, h, "mac1", nodeTok, "boot_revoked", map[string]string{desktop: "desktop"})
	a := h.createAgent(t, "mac1:"+desktop)
	handle := leaseIDFrom(t, acquireBody(t, h, a, map[string]any{
		"device": "mac1", "holder": "t", "resources": []string{desktop},
	}, http.StatusOK))
	rawID := leaseRawID(handle)
	if grant := node.readFrame(t, "grant"); grant.Type != proto.WSLeaseUpdate || grant.Op != "grant" || grant.Lease == nil || grant.Lease.ID != rawID {
		t.Fatalf("grant frame=%+v lease=%+v want lease_update grant for %s", grant, grant.Lease, rawID)
	}
	// 先消费真实撤销帧，再同步提交节点回执。直接造待回收和隔离两笔数据会
	// 暴露一个可被 hello 补发抢到的中间状态，留下未回执的回收帧和在飞登记。
	h.do(t, h.admin, "POST", "/v1/admin/leases/revoke", map[string]string{"lease_id": rawID}, http.StatusOK)
	revoke := node.readFrame(t, "revoke dispatch")
	if revoke.Type != proto.WSReclaim || revoke.Reason != proto.ReclaimRevoke || revoke.Device != "mac1" ||
		revoke.LeaseID != rawID || revoke.ReclaimID == "" || !slices.Equal(revoke.LeaseResources, []string{desktop}) || len(revoke.Resources) != 0 {
		t.Fatalf("revoke frame=%+v want whole-lease desktop reclaim for %s", revoke, rawID)
	}
	h.g.applyReclaimResult(proto.WSMessage{
		Type: proto.WSReclaimResult, Op: proto.ReclaimRevoke, LeaseID: rawID, Device: "mac1",
		Status: proto.ReclaimOK, ReclaimID: revoke.ReclaimID, ResourceVerdicts: readyVerdicts(1, revoke.LeaseResources...),
	})
	status := h.do(t, h.admin, "GET", "/v1/status", nil, http.StatusOK)
	row := statusResourceJSON(t, status, "mac1", desktop)
	if row["state"] != lease.StateQuarantined || row["reason"] != proto.ReclaimRevoke || row["caused_by_lease"] != rawID {
		t.Fatalf("desktop status=%v want revoke quarantine for %s", row, rawID)
	}

	raw := h.do(t, a, "POST", "/v1/leases/clear-quarantine", map[string]any{"lease": handle}, http.StatusConflict)
	if got := errCode(t, raw); got != proto.CONFLICT {
		t.Fatalf("revoked err=%s want CONFLICT body=%s", got, raw)
	}
	raw = h.do(t, h.admin, "POST", "/v1/admin/devices/clear", map[string]any{"name": "mac1"}, http.StatusOK)
	device, resources := decodePending(t, raw)
	if device != "mac1" || !slices.Equal(resources, []string{desktop}) {
		t.Fatalf("admin clear response=%s want pending desktop on mac1", raw)
	}
	frame := node.readFrame(t, "admin clear dispatch")
	if frame.Type != proto.WSReclaimClear || frame.Op != "clear" || frame.Device != "mac1" || frame.LeaseID != rawID ||
		frame.ReclaimID == "" || frame.ReclaimID == revoke.ReclaimID || !frame.LeaseEnded || !slices.Equal(frame.Resources, []string{desktop}) {
		t.Fatalf("admin clear frame=%+v want desktop clear with new reclaim ID for ended lease %s", frame, rawID)
	}
}

// quarantine-holder-clear-scopes-to-own-lease：设备上另有一个由其他租约触发
// 的隔离资源时，持有者解除只下发本租约触发的资源；另一资源保持隔离。
// 改坏目标过滤（扩大到设备上其他隔离资源）本测试红。
func TestHolderClearQuarantineScopesTargetsToLease(t *testing.T) {
	t.Parallel()
	h := startGateway(t)
	nodeTok := h.addDevice(t, "mac1")
	node := dialStatusNode(t, h, "mac1", nodeTok, "boot_scope", map[string]string{
		"desktop:agent-desktop": "desktop", "browser:webbridge:work": "webbridge",
	})
	a := h.createAgent(t, "mac1:desktop:agent-desktop")
	handle := leaseIDFrom(t, acquireBody(t, h, a, map[string]any{
		"device": "mac1", "holder": "h1", "resources": []string{"desktop:agent-desktop"},
	}, http.StatusOK))
	node.readFrame(t, "grant")
	rawID := leaseRawID(handle)
	markLeaseEndedForQuarantine(t, h, rawID, proto.ReclaimRestart)
	if err := h.g.writeQuarantined("mac1", "desktop:agent-desktop", proto.ReclaimRestart, rawID, "", false); err != nil {
		t.Fatal(err)
	}
	// 另一租约触发的隔离资源：直接造数（隔离资源不可授予，走不到真实申请）。
	otherHash := hashToken("other-secret")
	if _, err := h.g.db.Exec(`INSERT INTO leases(id, device, holder_token_id, ttl_seconds, created_at, expires_at, holder_key_hash, holder_label)
		VALUES ('l_other', 'mac1', (SELECT id FROM tokens WHERE kind = 'agent' LIMIT 1), 300, ?, ?, ?, 'h2')`,
		h.g.clock.Now().Unix(), h.g.clock.Now().Unix()+300, otherHash); err != nil {
		t.Fatal(err)
	}
	if _, err := h.g.db.Exec(`INSERT INTO lease_resources(lease_id, device, resource, released_at) VALUES ('l_other', 'mac1', 'browser:webbridge:work', NULL)`); err != nil {
		t.Fatal(err)
	}
	if err := h.g.writeQuarantined("mac1", "browser:webbridge:work", proto.ReclaimExpired, "l_other", "", false); err != nil {
		t.Fatal(err)
	}

	h.do(t, a, "POST", "/v1/leases/clear-quarantine", map[string]any{"lease": handle}, http.StatusOK)
	frame := node.readFrame(t, "scoped clear dispatch")
	if !slices.Equal(frame.Resources, []string{"desktop:agent-desktop"}) {
		t.Fatalf("clear frame resources=%v want only desktop:agent-desktop", frame.Resources)
	}
	var state string
	if err := h.g.db.QueryRow(`SELECT state FROM resource_states WHERE device = ? AND resource = ?`,
		"mac1", "browser:webbridge:work").Scan(&state); err != nil || state != lease.StateQuarantined {
		t.Fatalf("other quarantine state=%q err=%v, want kept", state, err)
	}
}

func decodePending(t *testing.T, raw []byte) (device string, resources []string) {
	t.Helper()
	var out struct {
		Pending []struct {
			Device    string   `json:"device"`
			Resources []string `json:"resources"`
		} `json:"pending"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("decode clear response %s: %v", raw, err)
	}
	if len(out.Pending) != 1 {
		t.Fatalf("pending=%+v want one entry, body=%s", out.Pending, raw)
	}
	return out.Pending[0].Device, out.Pending[0].Resources
}

func markLeaseEndedForQuarantine(t *testing.T, h *harness, rawID, reason string) {
	t.Helper()
	now := h.g.clock.Now().UTC().Unix()
	if _, err := h.g.db.Exec(
		`UPDATE leases SET end_reason = COALESCE(NULLIF(end_reason, ''), ?), released_at = ?, reclaim_pending_at = NULL, reclaim_reason = ? WHERE id = ?`,
		reason, now, reason, rawID,
	); err != nil {
		t.Fatal(err)
	}
	if _, err := h.g.db.Exec(
		`UPDATE lease_resources SET holder_released_at = COALESCE(holder_released_at, ?), released_at = ? WHERE lease_id = ?`,
		now, now, rawID,
	); err != nil {
		t.Fatal(err)
	}
}
