package gateway

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/zlxlabs/agent-remote-use/internal/tlspin"
	"github.com/zlxlabs/agent-remote-use/node"
	"github.com/zlxlabs/agent-remote-use/proto"
)

func TestPairUnauthenticatedFailureBodiesIdentical(t *testing.T) {
	t.Parallel()
	h := startGateway(t)
	agentID, _ := createAgentID(t, h)
	id, secret, _, err := h.g.createPairing(agentID, 600)
	if err != nil {
		t.Fatal(err)
	}
	missing := pairPOST(t, h, "/v1/pair/redeem", map[string]any{
		"pairing_id": "p_nope", "secret": secret, "session_key": "k",
		"device_name": "d", "platform": "linux", "offered_resources": []string{"echo"},
	})
	wrong := pairPOST(t, h, "/v1/pair/redeem", map[string]any{
		"pairing_id": id, "secret": "nope", "session_key": "k",
		"device_name": "d", "platform": "linux", "offered_resources": []string{"echo"},
	})
	if err := h.g.redeemPairing(id, secret, "sess", "d", "linux", []string{"echo"}); err != nil {
		t.Fatal(err)
	}
	used := pairPOST(t, h, "/v1/pair/redeem", map[string]any{
		"pairing_id": id, "secret": secret, "session_key": "k",
		"device_name": "d", "platform": "linux", "offered_resources": []string{"echo"},
	})
	if !bytes.Equal(missing, wrong) || !bytes.Equal(wrong, used) {
		t.Fatalf("bodies differ:\nmissing=%s\nwrong=%s\nused=%s", missing, wrong, used)
	}
	if !bytes.Contains(missing, []byte(`"error":"PAIRING_REJECTED"`)) {
		t.Fatalf("body=%s", missing)
	}
}

func TestPairRedeemCollectHappyAndAdminJSON(t *testing.T) {
	t.Parallel()
	h := startGateway(t)
	agentID, _ := createAgentID(t, h)
	created := h.do(t, h.admin, "POST", "/v1/admin/pairings", map[string]any{
		"grant_token_id": agentID, "ttl_seconds": 600,
	}, http.StatusOK)
	var cr struct {
		PairingID string `json:"pairing_id"`
		Secret    string `json:"secret"`
		ExpiresAt int64  `json:"expires_at"`
	}
	if err := json.Unmarshal(created, &cr); err != nil || cr.PairingID == "" || cr.Secret == "" || cr.ExpiresAt == 0 {
		t.Fatalf("create: %s err=%v", created, err)
	}
	redeemed := pairPOSTStatus(t, h, "/v1/pair/redeem", map[string]any{
		"pairing_id": cr.PairingID, "secret": cr.Secret, "session_key": "sess",
		"device_name": "box1", "platform": "linux", "offered_resources": []string{"echo", "desktop:agent-desktop"},
	}, http.StatusOK)
	if !bytes.Contains(redeemed, []byte(`"state":"pending"`)) {
		t.Fatalf("redeem=%s", redeemed)
	}
	listed := h.do(t, h.admin, "GET", "/v1/admin/pairings", nil, http.StatusOK)
	if !bytes.Contains(listed, []byte(cr.PairingID)) || bytes.Contains(listed, []byte(cr.Secret)) {
		t.Fatalf("list leaked secret or missed id: %s", listed)
	}
	execDenied := h.do(t, h.admin, "POST", "/v1/admin/pairings/approve", map[string]any{
		"pairing_id": cr.PairingID, "resources": []string{"exec"},
	}, http.StatusBadRequest)
	if !bytes.Contains(execDenied, []byte(proto.BAD_REQUEST)) {
		t.Fatalf("exec: %s", execDenied)
	}
	outside := h.do(t, h.admin, "POST", "/v1/admin/pairings/approve", map[string]any{
		"pairing_id": cr.PairingID, "resources": []string{"not-offered"},
	}, http.StatusBadRequest)
	if !bytes.Contains(outside, []byte(proto.BAD_REQUEST)) {
		t.Fatalf("subset: %s", outside)
	}
	approved := h.do(t, h.admin, "POST", "/v1/admin/pairings/approve", map[string]any{
		"pairing_id": cr.PairingID, "resources": []string{"echo"},
	}, http.StatusOK)
	if !bytes.Contains(approved, []byte(`"state":"approved"`)) {
		t.Fatalf("approve=%s", approved)
	}
	collected := pairPOSTStatus(t, h, "/v1/pair/collect", map[string]any{
		"pairing_id": cr.PairingID, "session_key": "sess",
	}, http.StatusOK)
	var co struct {
		State     string `json:"state"`
		Device    string `json:"device"`
		NodeToken string `json:"node_token"`
	}
	if err := json.Unmarshal(collected, &co); err != nil || co.State != pairingApproved || co.Device != "box1" || co.NodeToken == "" {
		t.Fatalf("collect=%s err=%v", collected, err)
	}
}

func TestPairingApprovalDoesNotSurviveDeviceRemoval(t *testing.T) {
	t.Parallel()
	for _, removal := range []string{"admin remove before first collect", "node leave after first collect"} {
		t.Run(removal, func(t *testing.T) {
			// 固定时钟让删除和重建发生在同一秒：设备名和秒级时间都不是登记标识。
			h := startGatewayClock(t, newStepClock())
			const device = "same-name"
			agentID, _ := createAgentID(t, h)
			id, secret, _, err := h.g.createPairing(agentID, 600)
			if err != nil {
				t.Fatal(err)
			}
			pairPOSTStatus(t, h, "/v1/pair/redeem", map[string]any{
				"pairing_id": id, "secret": secret, "session_key": "sess", "device_name": device,
				"platform": "linux", "offered_resources": []string{"echo"},
			}, http.StatusOK)
			h.do(t, h.admin, "POST", "/v1/admin/pairings/approve", map[string]any{
				"pairing_id": id, "resources": []string{"echo"},
			}, http.StatusOK)
			collect := map[string]string{"pairing_id": id, "session_key": "sess"}
			if removal == "admin remove before first collect" {
				h.do(t, h.admin, "POST", "/v1/admin/devices/remove", map[string]string{"name": device}, http.StatusOK)
			} else {
				raw := pairPOSTStatus(t, h, "/v1/pair/collect", collect, http.StatusOK)
				var first struct {
					Token string `json:"node_token"`
				}
				if err := json.Unmarshal(raw, &first); err != nil || first.Token == "" {
					t.Fatal("first collect did not issue a node token")
				}
				h.do(t, first.Token, "POST", "/v1/node/leave", nil, http.StatusOK)
			}
			newToken := h.addDevice(t, device)
			n := dialFakeNode(t, h, device, newToken, map[string]string{"echo": "echo"})
			ident, err := h.g.lookupToken(newToken)
			if err != nil {
				t.Fatal(err)
			}
			before := countDeviceNodeTokens(t, h.g, device)
			raw := pairPOSTStatus(t, h, "/v1/pair/collect", collect, http.StatusBadRequest)
			if got := errCode(t, raw); got != proto.PAIRING_REJECTED {
				t.Fatalf("old approval collect error=%q, want %s", got, proto.PAIRING_REJECTED)
			}
			if after := countDeviceNodeTokens(t, h.g, device); after != before {
				t.Fatalf("old approval changed node token count: %d -> %d", before, after)
			}
			if _, err := h.g.lookupToken(newToken); err != nil {
				t.Fatalf("replacement node token no longer authenticates: %v", err)
			}
			if current, err := h.g.nodeTokenCurrent(ident.tokenID, device); err != nil || !current {
				t.Fatalf("replacement node token no longer current: current=%t err=%v", current, err)
			}
			// 验证实际派发仍到达原 WebSocket，不用重连，也不靠等待未观察到 close。
			agent := h.createAgent(t, device+":echo")
			lease := leaseIDFrom(t, acquireBody(t, h, agent, map[string]any{"device": device, "resource": "echo"}, http.StatusOK))
			if frame := n.readFrame(t, "grant after stale collect"); frame.Type != proto.WSLeaseUpdate {
				t.Fatalf("want lease grant, got %s", frame.Type)
			}
			h.do(t, agent, "POST", "/v1/calls", map[string]any{
				"call_id": "after-stale-collect", "lease_id": lease, "resource": "echo", "tool": "echo", "wait": false,
			}, http.StatusOK)
			if frame := n.readFrame(t, "renew before call"); frame.Type != proto.WSLeaseUpdate {
				t.Fatalf("want lease update, got %s", frame.Type)
			}
			if frame := n.readFrame(t, "call on original socket"); frame.Type != "call" || frame.CallID != "after-stale-collect" {
				t.Fatalf("wrong frame on replacement node: type=%s call=%s", frame.Type, frame.CallID)
			}
		})
	}
}

func TestPairingApproveConflictReturnsHTTP409(t *testing.T) {
	t.Parallel()
	h := startGateway(t)
	agentID, _ := createAgentID(t, h)
	id, secret, _, err := h.g.createPairing(agentID, 600)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.g.redeemPairing(id, secret, "sess", "duplicate", "linux", []string{"echo"}); err != nil {
		t.Fatal(err)
	}
	_ = h.addDevice(t, "duplicate")

	raw := h.do(t, h.admin, "POST", "/v1/admin/pairings/approve", map[string]any{
		"pairing_id": id, "resources": []string{"echo"},
	}, http.StatusConflict)
	var result struct {
		Code string `json:"error"`
	}
	if err := json.Unmarshal(raw, &result); err != nil || result.Code != proto.CONFLICT {
		t.Fatalf("conflict response=%s code=%q err=%v", raw, result.Code, err)
	}
}

func TestPairingReplaceCreateAndRedeemValidation(t *testing.T) {
	t.Parallel()
	h := startGateway(t)
	agentID, _ := createAgentID(t, h)
	h.addDevice(t, "replace-target")
	created := h.do(t, h.admin, http.MethodPost, "/v1/admin/pairings", map[string]any{
		"grant_token_id": agentID, "replace_device": "replace-target",
	}, http.StatusOK)
	var cr struct {
		PairingID string `json:"pairing_id"`
		Secret    string `json:"secret"`
	}
	if err := json.Unmarshal(created, &cr); err != nil || cr.PairingID == "" || cr.Secret == "" {
		t.Fatalf("create response=%s err=%v", created, err)
	}
	wrong := pairPOSTStatus(t, h, "/v1/pair/redeem", map[string]any{
		"pairing_id": cr.PairingID, "secret": cr.Secret, "session_key": "replace-session",
		"device_name": "other-name", "platform": "linux", "offered_resources": []string{"echo"},
	}, http.StatusBadRequest)
	if !bytes.Contains(wrong, []byte(proto.BAD_REQUEST)) || !bytes.Contains(wrong, []byte("device_name must equal replace_device")) {
		t.Fatalf("mismatched redeem=%s", wrong)
	}
	missing := h.do(t, h.admin, http.MethodPost, "/v1/admin/pairings", map[string]any{
		"grant_token_id": agentID, "replace_device": "absent-device",
	}, http.StatusBadRequest)
	if !bytes.Contains(missing, []byte(proto.BAD_REQUEST)) || !bytes.Contains(missing, []byte("replace_device not found")) {
		t.Fatalf("missing replace device=%s", missing)
	}
}

func TestPairingApproveEmptyResourcesReturnsBadRequest(t *testing.T) {
	t.Parallel()
	h := startGateway(t)
	agentID, _ := createAgentID(t, h)
	created := h.do(t, h.admin, http.MethodPost, "/v1/admin/pairings", map[string]any{
		"grant_token_id": agentID,
	}, http.StatusOK)
	var cr struct {
		PairingID string `json:"pairing_id"`
		Secret    string `json:"secret"`
	}
	if err := json.Unmarshal(created, &cr); err != nil || cr.PairingID == "" || cr.Secret == "" {
		t.Fatalf("create response=%s err=%v", created, err)
	}
	pairPOSTStatus(t, h, "/v1/pair/redeem", map[string]any{
		"pairing_id": cr.PairingID, "secret": cr.Secret, "session_key": "new-device-session",
		"device_name": "new-device", "platform": "linux", "offered_resources": []string{"echo"},
	}, http.StatusOK)
	approved := h.do(t, h.admin, http.MethodPost, "/v1/admin/pairings/approve", map[string]any{
		"pairing_id": cr.PairingID, "resources": []string{},
	}, http.StatusBadRequest)
	if !bytes.Contains(approved, []byte(proto.BAD_REQUEST)) || !bytes.Contains(approved, []byte("resources required for a new device")) {
		t.Fatalf("empty resources approval=%s", approved)
	}
}

func TestPairingReplaceCollectRechecksActiveLeaseWithoutRotatingToken(t *testing.T) {
	t.Parallel()
	h := startGateway(t)
	agentID, _ := createAgentID(t, h)
	const device = "collect-busy"
	oldToken := h.addDevice(t, device)
	var oldTokenID string
	if err := h.g.db.QueryRow(`SELECT node_token_id FROM devices WHERE name = ?`, device).Scan(&oldTokenID); err != nil {
		t.Fatal(err)
	}
	created := h.do(t, h.admin, http.MethodPost, "/v1/admin/pairings", map[string]any{
		"grant_token_id": agentID, "replace_device": device,
	}, http.StatusOK)
	var cr struct {
		PairingID string `json:"pairing_id"`
		Secret    string `json:"secret"`
	}
	if err := json.Unmarshal(created, &cr); err != nil || cr.PairingID == "" || cr.Secret == "" {
		t.Fatalf("create response=%s err=%v", created, err)
	}
	pairPOSTStatus(t, h, "/v1/pair/redeem", map[string]any{
		"pairing_id": cr.PairingID, "secret": cr.Secret, "session_key": "replace-session",
		"device_name": device, "platform": "linux", "offered_resources": []string{"echo"},
	}, http.StatusOK)
	h.do(t, h.admin, http.MethodPost, "/v1/admin/pairings/approve", map[string]any{
		"pairing_id": cr.PairingID, "resources": []string{},
	}, http.StatusOK)
	if _, err := h.g.db.Exec(`INSERT INTO leases(id, device, holder_token_id, ttl_seconds, created_at, expires_at) VALUES (?, ?, ?, ?, ?, ?)`,
		"collect-busy-lease", device, agentID, 60, 1, 2); err != nil {
		t.Fatal(err)
	}
	if _, err := h.g.db.Exec(`INSERT INTO lease_resources(lease_id, device, resource) VALUES (?, ?, ?)`, "collect-busy-lease", device, "echo"); err != nil {
		t.Fatal(err)
	}
	collected := pairPOSTStatus(t, h, "/v1/pair/collect", map[string]any{
		"pairing_id": cr.PairingID, "session_key": "replace-session",
	}, http.StatusConflict)
	if !bytes.Contains(collected, []byte(proto.CONFLICT)) || !bytes.Contains(collected, []byte("replace device has active or pending-reclaim lease")) {
		t.Fatalf("busy collect=%s", collected)
	}
	var currentTokenID string
	if err := h.g.db.QueryRow(`SELECT node_token_id FROM devices WHERE name = ?`, device).Scan(&currentTokenID); err != nil || currentTokenID != oldTokenID {
		t.Fatalf("device token changed: current=%q original=%q err=%v", currentTokenID, oldTokenID, err)
	}
	if _, err := h.g.lookupToken(oldToken); err != nil {
		t.Fatalf("old token was revoked despite failed collect: %v", err)
	}
	state, err := h.g.pairingState(cr.PairingID)
	if err != nil || state != pairingApproved {
		t.Fatalf("pairing state=%q err=%v", state, err)
	}
}

func TestTokenGrantRouteAppendsAndRejectsWildcard(t *testing.T) {
	t.Parallel()
	h := startGateway(t)
	agentID, _ := createAgentID(t, h)
	h.addDevice(t, "mac1")
	h.do(t, h.admin, "POST", "/v1/admin/tokens/grant", map[string]any{
		"token_id": agentID, "resources": []string{"mac1:echo"},
	}, http.StatusOK)
	n, err := h.g.pairingGrantCount(agentID, "mac1", "echo")
	if err != nil || n != 1 {
		t.Fatalf("n=%d err=%v", n, err)
	}
	raw := h.do(t, h.admin, "POST", "/v1/admin/tokens/grant", map[string]any{
		"token_id": agentID, "resources": []string{"*:echo"},
	}, http.StatusBadRequest)
	if !bytes.Contains(raw, []byte(proto.BAD_REQUEST)) {
		t.Fatalf("wildcard: %s", raw)
	}
}

func TestPairingReplacementLostCollectResponseKeepsOldCredentialUntilHello(t *testing.T) {
	t.Parallel()
	clock := newStepClock()
	h := startGatewayClock(t, clock)
	const device, session = "replace-lost-response", "replace-session"
	oldToken := h.addDevice(t, device)
	old, err := h.g.lookupToken(oldToken)
	if err != nil {
		t.Fatal(err)
	}
	agentID, _ := createAgentID(t, h)
	id, secret, _, err := h.g.createPairingWithReplace(agentID, 600, device)
	if err != nil {
		t.Fatal(err)
	}
	request := map[string]string{"pairing_id": id, "session_key": session}
	body, err := json.Marshal(request)
	if err != nil {
		t.Fatal(err)
	}
	target, err := url.Parse(h.url)
	if err != nil {
		t.Fatal(err)
	}
	const collectPath = "/v1/pair/collect"
	type issued struct {
		State     string `json:"state"`
		Device    string `json:"device"`
		NodeToken string `json:"node_token"`
	}
	type interceptedCollect struct {
		status int
		issued
		err error
	}
	intercepted := make(chan interceptedCollect, 1)
	proxy := httputil.NewSingleHostReverseProxy(target)
	proxy.ModifyResponse = func(resp *http.Response) error {
		switch resp.Request.URL.Path {
		case "/v1/pair/redeem":
			if resp.StatusCode == http.StatusOK {
				_, err := h.g.approvePairing(id, nil)
				return err
			}
		case collectPath:
			out := interceptedCollect{status: resp.StatusCode}
			out.err = json.NewDecoder(resp.Body).Decode(&out.issued)
			intercepted <- out
			return errors.New("test relay dropped the collect response")
		}
		return nil
	}
	proxy.ErrorHandler = func(http.ResponseWriter, *http.Request, error) { panic(http.ErrAbortHandler) }
	var collects atomic.Int32
	var requestSeen = make(chan []byte, 1)
	relay := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == collectPath {
			if collects.Add(1) != 1 || r.Method != http.MethodPost {
				panic(http.ErrAbortHandler)
			}
			payload, err := io.ReadAll(r.Body)
			if err != nil {
				panic(http.ErrAbortHandler)
			}
			requestSeen <- payload
			r.Body = io.NopCloser(bytes.NewReader(payload))
		}
		proxy.ServeHTTP(w, r)
	}))
	defer relay.Close()
	pin, err := tlspin.PinOf(relay.TLS.Certificates[0])
	if err != nil {
		t.Fatal(err)
	}
	res, err := node.Join(node.JoinOptions{
		Addrs: []string{relay.URL}, Pin: pin, PairingID: id, Secret: secret, SessionKey: session,
		DeviceName: device, Platform: "linux", Offered: []string{"echo"}, DataDir: t.TempDir(),
		EnvPath: t.TempDir(), EnvPathSet: true, NoService: true, Out: io.Discard,
	})
	if res != nil || !errors.Is(err, io.EOF) || collects.Load() != 1 {
		t.Fatalf("join must fail on the first lost collect response without retry: collects=%d err=%v", collects.Load(), err)
	}
	if payload := <-requestSeen; !bytes.Equal(payload, body) {
		t.Fatal("actual node collect JSON differs from the expected pairing/session payload")
	}
	var lost issued
	select {
	case out := <-intercepted:
		if out.status != http.StatusOK || out.err != nil || out.State != pairingApproved || out.Device != device || out.NodeToken == "" {
			t.Fatalf("gateway did not actually issue the lost credential: status=%d state=%s device=%s decode=%v", out.status, out.State, out.Device, out.err)
		}
		lost = out.issued
	default:
		t.Fatal("transport disconnected before the gateway responded")
	}

	// The client never received the new bearer. The old bearer must still complete a real hello.
	oldConn := dialFakeNode(t, h, device, oldToken, nil)
	var current string
	var revoked sql.NullInt64
	if err := h.g.db.QueryRow(`SELECT d.node_token_id, t.revoked_at FROM devices d JOIN tokens t ON t.id = ? WHERE d.name = ?`,
		old.tokenID, device).Scan(&current, &revoked); err != nil || current != old.tokenID || revoked.Valid {
		t.Fatalf("collect changed the live credential: current=%s revoked=%v err=%v", current, revoked.Valid, err)
	}

	var fresh issued
	raw := pairPOSTStatus(t, h, collectPath, request, http.StatusOK)
	if err := json.Unmarshal(raw, &fresh); err != nil || fresh.State != pairingApproved || fresh.Device != device || fresh.NodeToken == "" {
		t.Fatalf("second collect did not deliver a replacement: state=%s device=%s decode=%v", fresh.State, fresh.Device, err)
	}
	// A candidate cannot affect device state through HTTP or a version-incompatible hello.
	h.do(t, fresh.NodeToken, http.MethodGet, "/v1/node/files/missing", nil, http.StatusUnauthorized)
	bad := dialHello(t, h, fresh.NodeToken, proto.WSMessage{Type: "hello", Device: device, ProtocolVersion: "incompatible"})
	if bad.Type != "hello_reject" || bad.Reason != proto.DeviceVersionMismatch {
		t.Fatalf("invalid hello reply=%+v", bad)
	}
	before, err := h.g.getDevice(device)
	if err != nil || before.NodeTokenID != old.tokenID || before.Status != proto.DeviceOnline {
		t.Fatalf("invalid candidate hello altered live device: %+v err=%v", before, err)
	}
	// Fail the final pairing write after hello reconciliation and token changes have been staged.
	if _, err := h.g.db.Exec(`CREATE TRIGGER fail_replacement_consume BEFORE UPDATE ON pairings
		WHEN NEW.state = 'consumed' BEGIN SELECT RAISE(ABORT, 'test replacement consume failure'); END`); err != nil {
		t.Fatal(err)
	}
	requireHelloInternalClose(t, h, fresh.NodeToken, proto.WSMessage{
		Type: "hello", Device: device, ProtocolVersion: proto.ProtocolVersion, BootID: "failed-replacement-boot",
		InflightDispatchIDs: []string{}, ResourceAdapters: map[string]string{"echo": "echo"},
	})
	if after, err := h.g.getDevice(device); err != nil || *after != *before {
		t.Fatalf("failed candidate hello committed device state: before=%+v after=%+v err=%v", before, after, err)
	}
	if state, err := h.g.pairingState(id); err != nil || state != pairingApproved {
		t.Fatalf("failed candidate hello changed pairing state: state=%s err=%v", state, err)
	}
	for _, token := range []string{oldToken, lost.NodeToken, fresh.NodeToken} {
		if _, err := h.g.lookupToken(token); err != nil {
			t.Fatalf("failed candidate hello revoked a token: %v", err)
		}
	}
	if _, err := h.g.db.Exec(`DROP TRIGGER fail_replacement_consume`); err != nil {
		t.Fatal(err)
	}
	// A collected token may be persisted across an outage longer than the invitation TTL.
	clock.Add(time.Duration(pairingApproveTTL+1) * time.Second)
	pairPOSTStatus(t, h, collectPath, request, http.StatusBadRequest)
	dialFakeNode(t, h, device, fresh.NodeToken, nil)

	newID, err := h.g.lookupToken(fresh.NodeToken)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.g.db.QueryRow(`SELECT d.node_token_id, t.revoked_at FROM devices d JOIN tokens t ON t.id = ? WHERE d.name = ?`,
		old.tokenID, device).Scan(&current, &revoked); err != nil || current != newID.tokenID || !revoked.Valid {
		t.Fatalf("hello did not commit credential cutover: current=%s revoked=%v err=%v", current, revoked.Valid, err)
	}
	if err := h.g.db.QueryRow(`SELECT revoked_at FROM tokens WHERE hash = ?`, hashToken(lost.NodeToken)).Scan(&revoked); err != nil || !revoked.Valid {
		t.Fatalf("losing replacement candidate was not retired: revoked=%v err=%v", revoked.Valid, err)
	}
	if state, err := h.g.pairingState(id); err != nil || state != pairingConsumed {
		t.Fatalf("activated replacement pairing state=%s err=%v", state, err)
	}
	h.do(t, fresh.NodeToken, http.MethodGet, "/v1/node/files/missing", nil, http.StatusNotFound)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, _, err := oldConn.conn.Read(ctx); websocket.CloseStatus(err) != websocket.StatusGoingAway {
		t.Fatalf("old session was not evicted by replacement: %v", err)
	}
	for _, token := range []string{oldToken, lost.NodeToken} {
		header := http.Header{"Authorization": []string{"Bearer " + token}}
		conn, resp, err := websocket.Dial(ctx, "ws"+h.url[len("http"):]+"/v1/node/ws", &websocket.DialOptions{HTTPHeader: header})
		if conn != nil {
			_ = conn.CloseNow()
		}
		if err == nil || resp == nil || resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("obsolete credential did not receive an HTTP 401 upgrade rejection: %v", err)
		}
	}
}

func pairPOST(t *testing.T, h *harness, path string, in any) []byte {
	t.Helper()
	return pairPOSTStatus(t, h, path, in, http.StatusBadRequest)
}

func pairPOSTStatus(t *testing.T, h *harness, path string, in any, want int) []byte {
	t.Helper()
	b, err := json.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest("POST", h.url+path, bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := ioReadAll(resp)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != want {
		t.Fatalf("%s status=%d want=%d body=%s", path, resp.StatusCode, want, raw)
	}
	return raw
}

// B4：普通配对已批准但从未 collect 的设备（node_token_id 为空串）没有可替换的
// 当前令牌；替换批准必须返回 409 领域错误，而不是放行到 collect 撞 0408 外键
// 返回 500。被拒的替换配对保持 pending，未消费。
func TestPairingReplaceApproveRejectsDeviceWithoutNodeToken(t *testing.T) {
	t.Parallel()
	h := startGateway(t)
	agentID, _ := createAgentID(t, h)
	id, secret, _, err := h.g.createPairing(agentID, 600)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.g.redeemPairing(id, secret, "fresh-session", "fresh-device", "linux", []string{"echo"}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.g.approvePairing(id, []string{"echo"}); err != nil {
		t.Fatal(err)
	}
	var nodeToken string
	if err := h.g.db.QueryRow(`SELECT node_token_id FROM devices WHERE name = 'fresh-device'`).Scan(&nodeToken); err != nil || nodeToken != "" {
		t.Fatalf("fresh device node_token_id=%q err=%v; want empty before first collect", nodeToken, err)
	}
	rid, rsecret, _, err := h.g.createPairingWithReplace(agentID, 600, "fresh-device")
	if err != nil {
		t.Fatal(err)
	}
	if err := h.g.redeemPairing(rid, rsecret, "replace-session", "fresh-device", "linux", []string{"echo"}); err != nil {
		t.Fatal(err)
	}
	raw := h.do(t, h.admin, http.MethodPost, "/v1/admin/pairings/approve", map[string]any{
		"pairing_id": rid, "resources": []string{},
	}, http.StatusConflict)
	if !bytes.Contains(raw, []byte(proto.CONFLICT)) || !bytes.Contains(raw, []byte("replace device has no current node token")) {
		t.Fatalf("replace approve on token-less device=%s", raw)
	}
	if state, err := h.g.pairingState(rid); err != nil || state != pairingPending {
		t.Fatalf("rejected replace pairing state=%q err=%v; want pending", state, err)
	}
}
