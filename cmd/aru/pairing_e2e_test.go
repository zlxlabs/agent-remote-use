package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/zlxlabs/agent-remote-use/client"
	"github.com/zlxlabs/agent-remote-use/gateway"
	"github.com/zlxlabs/agent-remote-use/internal/tlspin"
	"github.com/zlxlabs/agent-remote-use/proto"
	_ "modernc.org/sqlite"
)

func TestE2EPairingHappyPathEcho(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	admin := strings.TrimSpace(string(runCLI(t, aruBin, "gateway", "init", "--data-dir", dir)))
	gwURL, pin, _ := startGatewayTLS(t, dir)

	agentRaw := runCLI(t, aruBin, "admin", "token", "create", "--kind", "agent", "--user", "u1",
		"--gateway", gwURL, "--token", admin, "--gateway-pin", pin)
	var agent struct {
		ID    string `json:"id"`
		Token string `json:"token"`
	}
	if err := json.Unmarshal(agentRaw, &agent); err != nil || agent.ID == "" || agent.Token == "" {
		t.Fatal(err, string(agentRaw))
	}

	createdRaw := runCLI(t, aruBin, "admin", "pairing", "create", "--grant-token-id", agent.ID,
		"--gateway", gwURL, "--token", admin, "--gateway-pin", pin)
	var created struct {
		PairingID string `json:"pairing_id"`
		Secret    string `json:"secret"`
		ExpiresAt int64  `json:"expires_at"`
	}
	if err := json.Unmarshal(createdRaw, &created); err != nil || created.PairingID == "" || created.Secret == "" || created.ExpiresAt == 0 {
		t.Fatalf("create fields: %s err=%v", createdRaw, err)
	}

	redeemRaw, status := pairPOSTPinned(t, gwURL, pin, "/v1/pair/redeem", map[string]any{
		"pairing_id": created.PairingID, "secret": created.Secret, "session_key": "sess-e2e",
		"device_name": "mac1", "platform": "linux", "offered_resources": []string{"echo"},
	})
	if status != http.StatusOK || !bytes.Contains(redeemRaw, []byte(`"state":"pending"`)) {
		t.Fatalf("redeem status=%d body=%s", status, redeemRaw)
	}

	listRaw := runCLI(t, aruBin, "admin", "pairing", "list", "--gateway", gwURL, "--token", admin, "--gateway-pin", pin)
	if !bytes.Contains(listRaw, []byte(created.PairingID)) || bytes.Contains(listRaw, []byte(created.Secret)) {
		t.Fatalf("list: %s", listRaw)
	}

	approveRaw := runCLI(t, aruBin, "admin", "pairing", "approve",
		"--pairing-id", created.PairingID, "--resources", "echo",
		"--gateway", gwURL, "--token", admin, "--gateway-pin", pin)
	if !bytes.Contains(approveRaw, []byte(`"state":"approved"`)) {
		t.Fatalf("approve: %s", approveRaw)
	}

	collectRaw, status := pairPOSTPinned(t, gwURL, pin, "/v1/pair/collect", map[string]any{
		"pairing_id": created.PairingID, "session_key": "sess-e2e",
	})
	if status != http.StatusOK {
		t.Fatalf("collect status=%d body=%s", status, collectRaw)
	}
	var collected struct {
		State     string `json:"state"`
		Device    string `json:"device"`
		NodeToken string `json:"node_token"`
	}
	if err := json.Unmarshal(collectRaw, &collected); err != nil || collected.State != "approved" || collected.Device != "mac1" || collected.NodeToken == "" {
		t.Fatalf("collect fields: %s err=%v", collectRaw, err)
	}

	nodeDir := t.TempDir()
	nd := exec.Command(aruBin, "node", "run",
		"--gateway", gwURL, "--token", collected.NodeToken, "--device", "mac1",
		"--gateway-pin", pin, "--data-dir", nodeDir, "--enable-echo")
	startAndWait(t, nd, "connected boot_id=")
	waitStatusTLS(t, gwURL, admin, pin, "mac1", "online")

	leaseRaw := runCLI(t, aruBin, "lease", "acquire", "--holder", "aru-test", "--device", "mac1", "--resource", "echo",
		"--gateway", gwURL, "--token", agent.Token, "--gateway-pin", pin)
	var leaseOut struct {
		LeaseID string `json:"lease"`
	}
	if err := json.Unmarshal(leaseRaw, &leaseOut); err != nil || leaseOut.LeaseID == "" {
		t.Fatal(err, string(leaseRaw))
	}
	callRaw := runCLI(t, aruBin, "call",
		"--lease", leaseOut.LeaseID, "--resource", "echo", "--tool", "echo",
		"--params", `{"message":"pairing-e2e"}`, "--call-id", "c_pair_1",
		"--gateway", gwURL, "--token", agent.Token, "--gateway-pin", pin)
	var callOut struct {
		Status string `json:"status"`
	}
	if err := json.Unmarshal(callRaw, &callOut); err != nil || callOut.Status != "SUCCEEDED" {
		t.Fatalf("call: %s err=%v", callRaw, err)
	}
	runCLI(t, aruBin, "lease", "release", "--lease", leaseOut.LeaseID,
		"--gateway", gwURL, "--token", agent.Token, "--gateway-pin", pin)

	again, status := pairPOSTPinned(t, gwURL, pin, "/v1/pair/collect", map[string]any{
		"pairing_id": created.PairingID, "session_key": "sess-e2e",
	})
	if status != http.StatusBadRequest || !bytes.Contains(again, []byte(proto.PAIRING_REJECTED)) {
		t.Fatalf("consumed collect status=%d body=%s", status, again)
	}
}

func TestE2EPairingHelloRejectDoesNotConsume(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	admin := strings.TrimSpace(string(runCLI(t, aruBin, "gateway", "init", "--data-dir", dir)))
	gwURL, pin, _ := startGatewayTLS(t, dir)
	agentID, _ := e2eAgent(t, gwURL, pin, admin)
	pairingID, _ := e2eCreateRedeemApprove(t, gwURL, pin, admin, agentID, "rejhello")
	token := e2eCollect(t, gwURL, pin, pairingID, "sess-e2e")

	hc, err := tlspin.PinnedHTTPClient(gwURL, pin, 15*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	header := http.Header{}
	header.Set("Authorization", "Bearer "+token)
	wsURL := "wss://" + strings.TrimPrefix(gwURL, "https://") + "/v1/node/ws"
	conn, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{HTTPHeader: header, HTTPClient: hc})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(websocket.StatusNormalClosure, "")
	hello, err := json.Marshal(proto.WSMessage{
		Type: "hello", ProtocolVersion: "3", Device: "rejhello", BootID: "boot_reject",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := conn.Write(ctx, websocket.MessageText, hello); err != nil {
		t.Fatal(err)
	}
	_, data, err := conn.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var reply proto.WSMessage
	if err := json.Unmarshal(data, &reply); err != nil {
		t.Fatal(err)
	}
	if reply.Type != "hello_reject" || reply.Reason != proto.DeviceVersionMismatch {
		t.Fatalf("hello reply=%+v", reply)
	}
	_ = conn.Close(websocket.StatusNormalClosure, "")

	listRaw := runCLI(t, aruBin, "admin", "pairing", "list", "--gateway", gwURL, "--token", admin, "--gateway-pin", pin)
	if !bytes.Contains(listRaw, []byte(pairingID)) || !bytes.Contains(listRaw, []byte(`"state":"approved"`)) {
		t.Fatalf("pairing should stay approved after hello_reject: %s", listRaw)
	}

	token2 := e2eCollect(t, gwURL, pin, pairingID, "sess-e2e")
	nd := exec.Command(aruBin, "node", "run",
		"--gateway", gwURL, "--token", token2, "--device", "rejhello",
		"--gateway-pin", pin, "--data-dir", t.TempDir(), "--enable-echo")
	startAndWait(t, nd, "connected boot_id=")
	waitStatusTLS(t, gwURL, admin, pin, "rejhello", "online")

	again, status := pairPOSTPinned(t, gwURL, pin, "/v1/pair/collect", map[string]any{
		"pairing_id": pairingID, "session_key": "sess-e2e",
	})
	if status != http.StatusBadRequest || !bytes.Contains(again, []byte(proto.PAIRING_REJECTED)) {
		t.Fatalf("consumed collect status=%d body=%s", status, again)
	}
}

func TestE2EPairingCollectReplayRevokesOldToken(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	admin := strings.TrimSpace(string(runCLI(t, aruBin, "gateway", "init", "--data-dir", dir)))
	gwURL, pin, _ := startGatewayTLS(t, dir)
	agentID, _ := e2eAgent(t, gwURL, pin, admin)
	pairingID, _ := e2eCreateRedeemApprove(t, gwURL, pin, admin, agentID, "box1")

	first := e2eCollect(t, gwURL, pin, pairingID, "sess-e2e")
	second := e2eCollect(t, gwURL, pin, pairingID, "sess-e2e")
	if first == second {
		t.Fatal("collect replay returned the same token")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	oldNode := exec.CommandContext(ctx, aruBin, "node", "run",
		"--gateway", gwURL, "--token", first, "--device", "box1",
		"--gateway-pin", pin, "--data-dir", t.TempDir(), "--enable-echo")
	oldOut, _ := oldNode.CombinedOutput()
	if bytes.Contains(oldOut, []byte("connected boot_id=")) {
		t.Fatalf("revoked token connected:\n%s", oldOut)
	}

	nd := exec.Command(aruBin, "node", "run",
		"--gateway", gwURL, "--token", second, "--device", "box1",
		"--gateway-pin", pin, "--data-dir", t.TempDir(), "--enable-echo")
	startAndWait(t, nd, "connected boot_id=")
	waitStatusTLS(t, gwURL, admin, pin, "box1", "online")

	st := runCLI(t, aruBin, "status", "--gateway", gwURL, "--token", admin, "--gateway-pin", pin)
	if !bytes.Contains(st, []byte("box1")) {
		t.Fatalf("missing device: %s", st)
	}
}

func TestE2EPairingExplicitReplacementRotatesLiveDeviceCredential(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	admin := strings.TrimSpace(string(runCLI(t, aruBin, "gateway", "init", "--data-dir", dir)))
	gwURL, pin, _ := startGatewayTLS(t, dir)
	agentID, _ := e2eAgent(t, gwURL, pin, admin)
	const device = "replace-live"
	deviceRaw := runCLI(t, aruBin, "admin", "device", "add", "--name", device,
		"--gateway", gwURL, "--token", admin, "--gateway-pin", pin)
	var deviceOut struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(deviceRaw, &deviceOut); err != nil || deviceOut.Token == "" {
		t.Fatalf("add device=%s err=%v", deviceRaw, err)
	}
	runCLI(t, aruBin, "admin", "token", "grant", "--id", agentID, "--resources",
		device+":echo,"+device+":desktop:agent-desktop", "--gateway", gwURL, "--token", admin, "--gateway-pin", pin)
	oldID := e2eDeviceTokenID(t, dir, device)
	before := e2ePairingDeviceGrants(t, dir, device)
	oldConn := e2ePairingHello(t, gwURL, pin, deviceOut.Token, device, "boot-old")
	defer oldConn.Close(websocket.StatusNormalClosure, "test done")

	createdRaw := runCLI(t, aruBin, "admin", "pairing", "create", "--grant-token-id", agentID,
		"--replace-device", device, "--gateway", gwURL, "--token", admin, "--gateway-pin", pin)
	var created struct {
		PairingID string `json:"pairing_id"`
		Secret    string `json:"secret"`
	}
	if err := json.Unmarshal(createdRaw, &created); err != nil || created.PairingID == "" || created.Secret == "" {
		t.Fatalf("create replace pairing=%s err=%v", createdRaw, err)
	}
	redeemRaw, status := pairPOSTPinned(t, gwURL, pin, "/v1/pair/redeem", map[string]any{
		"pairing_id": created.PairingID, "secret": created.Secret, "session_key": "replace-session",
		"device_name": device, "platform": "linux", "offered_resources": []string{"echo", "browser:work"},
	})
	if status != http.StatusOK {
		t.Fatalf("redeem status=%d body=%s", status, redeemRaw)
	}
	approveRaw := runCLI(t, aruBin, "admin", "pairing", "approve", "--pairing-id", created.PairingID,
		"--gateway", gwURL, "--token", admin, "--gateway-pin", pin)
	var approval struct {
		Replace   bool `json:"replace"`
		GrantDiff struct {
			OfferedNotGranted []string `json:"offered_not_granted"`
			GrantedNotOffered []string `json:"granted_not_offered"`
		} `json:"grant_diff"`
	}
	if err := json.Unmarshal(approveRaw, &approval); err != nil || !approval.Replace || !equalPairingE2EStrings(approval.GrantDiff.OfferedNotGranted, []string{"browser:work"}) || !equalPairingE2EStrings(approval.GrantDiff.GrantedNotOffered, []string{"desktop:agent-desktop"}) {
		t.Fatalf("approval=%s err=%v", approveRaw, err)
	}
	collectRaw, status := pairPOSTPinned(t, gwURL, pin, "/v1/pair/collect", map[string]any{
		"pairing_id": created.PairingID, "session_key": "replace-session",
	})
	if status != http.StatusOK {
		t.Fatalf("collect status=%d body=%s", status, collectRaw)
	}
	var collected struct {
		NodeToken string `json:"node_token"`
	}
	if err := json.Unmarshal(collectRaw, &collected); err != nil || collected.NodeToken == "" {
		t.Fatalf("collect=%s err=%v", collectRaw, err)
	}
	after := e2ePairingDeviceGrants(t, dir, device)
	if !equalPairingE2EStrings(before, after) {
		t.Fatalf("token_resources changed: before=%q after=%q", before, after)
	}
	if got := e2eDeviceTokenID(t, dir, device); got != oldID || e2eTokenRevoked(t, dir, oldID) {
		t.Fatalf("collect changed the current credential before hello: current=%s old=%s", got, oldID)
	}

	newConn := e2ePairingHello(t, gwURL, pin, collected.NodeToken, device, "boot-new")
	defer newConn.Close(websocket.StatusNormalClosure, "test done")
	if got := e2eDeviceTokenID(t, dir, device); got == oldID || !e2eTokenRevoked(t, dir, oldID) {
		t.Fatalf("hello did not commit credential cutover: current=%s old=%s", got, oldID)
	}
	readCtx, cancelRead := context.WithTimeout(context.Background(), 5*time.Second)
	_, _, readErr := oldConn.Read(readCtx)
	cancelRead()
	if websocket.CloseStatus(readErr) != websocket.StatusGoingAway {
		t.Fatalf("old live WebSocket was not disconnected by replacement hello: %v", readErr)
	}
	oldHTTP, err := tlspin.PinnedHTTPClient(gwURL, pin, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	oldCtx, cancelOld := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelOld()
	header := http.Header{"Authorization": []string{"Bearer " + deviceOut.Token}}
	wsURL := "wss://" + strings.TrimPrefix(gwURL, "https://") + "/v1/node/ws"
	if rejectedConn, _, err := websocket.Dial(oldCtx, wsURL, &websocket.DialOptions{HTTPHeader: header, HTTPClient: oldHTTP}); err == nil {
		_ = rejectedConn.Close(websocket.StatusNormalClosure, "unexpected")
		t.Fatal("old node token completed a WebSocket handshake after replacement")
	}
}

func e2ePairingHello(t *testing.T, gwURL, pin, token, device, bootID string) *websocket.Conn {
	t.Helper()
	hc, err := tlspin.PinnedHTTPClient(gwURL, pin, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	header := http.Header{"Authorization": []string{"Bearer " + token}}
	wsURL := "wss://" + strings.TrimPrefix(gwURL, "https://") + "/v1/node/ws"
	conn, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{HTTPHeader: header, HTTPClient: hc})
	if err != nil {
		t.Fatalf("WebSocket handshake: %v", err)
	}
	hello, err := json.Marshal(proto.WSMessage{
		Type: "hello", ProtocolVersion: proto.ProtocolVersion, Device: device, BootID: bootID,
		ResourceAdapters:    map[string]string{"echo": "echo"},
		InflightDispatchIDs: []string{},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := conn.Write(ctx, websocket.MessageText, hello); err != nil {
		_ = conn.Close(websocket.StatusNormalClosure, "test failed")
		t.Fatal(err)
	}
	_, data, err := conn.Read(ctx)
	if err != nil {
		_ = conn.Close(websocket.StatusNormalClosure, "test failed")
		t.Fatal(err)
	}
	var reply proto.WSMessage
	if err := json.Unmarshal(data, &reply); err != nil || reply.Type != "hello_ok" {
		_ = conn.Close(websocket.StatusNormalClosure, "test failed")
		t.Fatalf("hello reply=%+v err=%v", reply, err)
	}
	return conn
}

func e2ePairingDB(t *testing.T, dir string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(dir, "aru.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Error(err)
		}
	})
	return db
}

func e2eDeviceTokenID(t *testing.T, dir, device string) string {
	t.Helper()
	db := e2ePairingDB(t, dir)
	var id string
	if err := db.QueryRow(`SELECT node_token_id FROM devices WHERE name = ?`, device).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

func e2ePairingDeviceGrants(t *testing.T, dir, device string) []string {
	t.Helper()
	db := e2ePairingDB(t, dir)
	rows, err := db.Query(`SELECT token_id, device, resource FROM token_resources WHERE device = ? ORDER BY token_id, device, resource`, device)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var grants []string
	for rows.Next() {
		var tokenID, grantDevice, resource string
		if err := rows.Scan(&tokenID, &grantDevice, &resource); err != nil {
			t.Fatal(err)
		}
		grants = append(grants, tokenID+"|"+grantDevice+"|"+resource)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return grants
}

func e2eTokenRevoked(t *testing.T, dir, tokenID string) bool {
	t.Helper()
	db := e2ePairingDB(t, dir)
	var revoked sql.NullInt64
	if err := db.QueryRow(`SELECT revoked_at FROM tokens WHERE id = ?`, tokenID).Scan(&revoked); err != nil {
		t.Fatal(err)
	}
	return revoked.Valid
}

func equalPairingE2EStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

type pairingClock struct{ unix atomic.Int64 }

func (c *pairingClock) Now() time.Time { return time.Unix(c.unix.Load(), 0) }

// pairingMatrix uses the real HTTP handlers, store, and TLS pin instead of
// starting another CLI for each transition. The binary pairing smokes above
// and the flag-forwarding case below still cover argv parsing and CLI dispatch.
type pairingMatrix struct {
	gwURL, pin, admin, agentID string
	clock                      *pairingClock
}

func newPairingMatrix(t *testing.T) pairingMatrix {
	t.Helper()
	dir := t.TempDir()
	admin, err := gateway.Init(dir)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := gateway.EnsureTLSIdentity(dir)
	if err != nil {
		t.Fatal(err)
	}
	pin, err := gateway.TLSPin(dir)
	if err != nil {
		t.Fatal(err)
	}
	clock := &pairingClock{}
	clock.unix.Store(time.Now().Unix())
	gw, err := gateway.Open(dir, clock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := gw.Close(); err != nil {
			t.Error(err)
		}
	})
	srv := httptest.NewUnstartedServer(gw.Handler())
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	f := pairingMatrix{gwURL: srv.URL, pin: pin, admin: admin, clock: clock}
	var agent struct{ ID string }
	if err := json.Unmarshal(f.adminOK(t, "admin.token.create", map[string]string{"kind": "agent", "user": "u1"}), &agent); err != nil || agent.ID == "" {
		t.Fatalf("create agent: id=%q err=%v", agent.ID, err)
	}
	f.agentID = agent.ID
	return f
}

func (f pairingMatrix) adminOp(t *testing.T, name string, args map[string]string) ([]byte, error) {
	t.Helper()
	for _, op := range client.Table() {
		if op.Name == name {
			var out bytes.Buffer
			err := op.Run(&client.Env{Gateway: f.gwURL, Pin: f.pin, Token: f.admin, Stdout: &out, Stderr: io.Discard}, args)
			return out.Bytes(), err
		}
	}
	t.Fatalf("client operation not registered: %s", name)
	return nil, nil
}

func (f pairingMatrix) adminOK(t *testing.T, name string, args map[string]string) []byte {
	t.Helper()
	out, err := f.adminOp(t, name, args)
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return out
}

func (f pairingMatrix) create(t *testing.T, ttl string) (p struct {
	PairingID string `json:"pairing_id"`
	Secret    string `json:"secret"`
}) {
	t.Helper()
	out := f.adminOK(t, "admin.pairing.create", map[string]string{"grant_token_id": f.agentID, "ttl_seconds": ttl})
	if err := json.Unmarshal(out, &p); err != nil || p.PairingID == "" || p.Secret == "" {
		t.Fatalf("create pairing response missing fields: %v", err)
	}
	return p
}

func (f pairingMatrix) redeem(t *testing.T, pairingID, secret, session, device string) ([]byte, int) {
	t.Helper()
	return pairPOSTPinned(t, f.gwURL, f.pin, "/v1/pair/redeem", map[string]any{
		"pairing_id": pairingID, "secret": secret, "session_key": session,
		"device_name": device, "platform": "linux", "offered_resources": []string{"echo"},
	})
}

func (f pairingMatrix) pending(t *testing.T, device string) string {
	t.Helper()
	p := f.create(t, "")
	if raw, status := f.redeem(t, p.PairingID, p.Secret, "sess-e2e", device); status != http.StatusOK {
		t.Fatalf("redeem: HTTP %d %s", status, raw)
	}
	return p.PairingID
}

func TestPairingRejectPaths(t *testing.T) {
	t.Parallel()
	t.Run("wrong secrets lock out the correct secret", func(t *testing.T) {
		f := newPairingMatrix(t)
		p := f.create(t, "")
		for i := 0; i < 5; i++ {
			raw, status := f.redeem(t, p.PairingID, "wrong", "k", "d")
			if status != http.StatusBadRequest || !bytes.Contains(raw, []byte(proto.PAIRING_REJECTED)) {
				t.Fatalf("wrong secret %d status=%d body=%s", i, status, raw)
			}
		}
		raw, status := f.redeem(t, p.PairingID, p.Secret, "k", "d")
		if status != http.StatusBadRequest || !bytes.Contains(raw, []byte(proto.PAIRING_REJECTED)) {
			t.Fatalf("lockout correct secret status=%d body=%s", status, raw)
		}
	})
	t.Run("expired invitation", func(t *testing.T) {
		f := newPairingMatrix(t)
		// The deadline comes from the real `--ttl-seconds` flag: dropping the
		// flag's value on the way to the request leaves the default 600s and
		// this redeem succeeds two seconds later.
		raw := runCLI(t, aruBin, "admin", "pairing", "create", "--grant-token-id", f.agentID,
			"--ttl-seconds", "1", "--gateway", f.gwURL, "--token", f.admin, "--gateway-pin", f.pin)
		var p struct {
			PairingID string `json:"pairing_id"`
			Secret    string `json:"secret"`
		}
		if err := json.Unmarshal(raw, &p); err != nil || p.PairingID == "" || p.Secret == "" {
			t.Fatalf("create pairing response missing fields: %s err=%v", raw, err)
		}
		f.clock.unix.Add(2)
		body, status := f.redeem(t, p.PairingID, p.Secret, "k", "d")
		if status != http.StatusBadRequest || !bytes.Contains(body, []byte(proto.PAIRING_REJECTED)) {
			t.Fatalf("expired redeem status=%d body=%s", status, body)
		}
	})
	t.Run("collect after rejection", func(t *testing.T) {
		f := newPairingMatrix(t)
		id := f.pending(t, "rej1")
		f.adminOK(t, "admin.pairing.reject", map[string]string{"pairing_id": id})
		raw, status := pairPOSTPinned(t, f.gwURL, f.pin, "/v1/pair/collect", map[string]any{
			"pairing_id": id, "session_key": "sess-e2e",
		})
		if status != http.StatusBadRequest || !bytes.Contains(raw, []byte(proto.PAIRING_REJECTED)) {
			t.Fatalf("reject collect status=%d body=%s", status, raw)
		}
	})
	for _, tc := range []struct{ name, resource, errorCode string }{
		{"exec", "exec", proto.BAD_REQUEST},
		{"not offered", "not-offered", proto.BAD_REQUEST},
		{"duplicate device", "echo", proto.CONFLICT},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newPairingMatrix(t)
			if tc.errorCode == proto.CONFLICT {
				f.adminOK(t, "admin.device.add", map[string]string{"name": "d"})
			}
			id := f.pending(t, "d")
			_, err := f.adminOp(t, "admin.pairing.approve", map[string]string{"pairing_id": id, "resources": tc.resource})
			if err == nil || !strings.Contains(err.Error(), tc.errorCode) {
				t.Fatalf("approve err=%v, want %s", err, tc.errorCode)
			}
			if tc.errorCode == proto.CONFLICT {
				mustContain(t, []byte(err.Error()), "device already exists")
				var list struct {
					Pairings []struct {
						ID    string `json:"pairing_id"`
						State string `json:"state"`
					} `json:"pairings"`
				}
				raw := f.adminOK(t, "admin.pairing.list", nil)
				if err := json.Unmarshal(raw, &list); err != nil || len(list.Pairings) != 1 || list.Pairings[0].ID != id || list.Pairings[0].State != "pending" {
					t.Fatalf("duplicate device pairing must stay pending: %s err=%v", raw, err)
				}
			}
		})
	}
}

func TestPairingFailureBodiesIdentical(t *testing.T) {
	t.Parallel()
	f := newPairingMatrix(t)
	p := f.create(t, "")
	missing, _ := f.redeem(t, "p_missing", p.Secret, "k", "d")
	wrong, _ := f.redeem(t, p.PairingID, "nope", "k", "d")
	if raw, status := f.redeem(t, p.PairingID, p.Secret, "sess-e2e", "d"); status != http.StatusOK {
		t.Fatalf("setup redeem: status=%d body=%s", status, raw)
	}
	used, _ := f.redeem(t, p.PairingID, p.Secret, "k", "d")
	if !bytes.Equal(missing, wrong) || !bytes.Equal(wrong, used) {
		t.Fatalf("bodies differ:\n%s\n%s\n%s", missing, wrong, used)
	}
}

func TestE2EAdminTokenGrant(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	admin := strings.TrimSpace(string(runCLI(t, aruBin, "gateway", "init", "--data-dir", dir)))
	gwURL, pin, _ := startGatewayTLS(t, dir)
	agentRaw := runCLI(t, aruBin, "admin", "token", "create", "--kind", "agent", "--user", "u1",
		"--resources", "mac1:echo", "--gateway", gwURL, "--token", admin, "--gateway-pin", pin)
	var agent struct {
		ID    string `json:"id"`
		Token string `json:"token"`
	}
	if err := json.Unmarshal(agentRaw, &agent); err != nil {
		t.Fatal(err, string(agentRaw))
	}
	devRaw := runCLI(t, aruBin, "admin", "device", "add", "--name", "mac1",
		"--gateway", gwURL, "--token", admin, "--gateway-pin", pin)
	var dev struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(devRaw, &dev); err != nil {
		t.Fatal(err, string(devRaw))
	}
	nd := exec.Command(aruBin, "node", "run",
		"--gateway", gwURL, "--token", dev.Token, "--device", "mac1",
		"--gateway-pin", pin, "--data-dir", t.TempDir(), "--enable-echo")
	startAndWait(t, nd, "connected boot_id=")
	waitStatusTLS(t, gwURL, admin, pin, "mac1", "online")

	star := runExpectFail(t, aruBin, "admin", "token", "grant", "--id", agent.ID, "--resources", "*:echo",
		"--gateway", gwURL, "--token", admin, "--gateway-pin", pin)
	if !bytes.Contains(star, []byte(proto.BAD_REQUEST)) {
		t.Fatalf("wildcard: %s", star)
	}

	runCLI(t, aruBin, "admin", "token", "grant", "--id", agent.ID, "--resources", "mac2:echo",
		"--gateway", gwURL, "--token", admin, "--gateway-pin", pin)
	dev2Raw := runCLI(t, aruBin, "admin", "device", "add", "--name", "mac2",
		"--gateway", gwURL, "--token", admin, "--gateway-pin", pin)
	var dev2 struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(dev2Raw, &dev2); err != nil {
		t.Fatal(err, string(dev2Raw))
	}
	nd2 := exec.Command(aruBin, "node", "run",
		"--gateway", gwURL, "--token", dev2.Token, "--device", "mac2",
		"--gateway-pin", pin, "--data-dir", t.TempDir(), "--enable-echo")
	startAndWait(t, nd2, "connected boot_id=")
	waitStatusTLS(t, gwURL, admin, pin, "mac2", "online")
	leaseRaw := runCLI(t, aruBin, "lease", "acquire", "--holder", "aru-test", "--device", "mac2", "--resource", "echo",
		"--gateway", gwURL, "--token", agent.Token, "--gateway-pin", pin)
	var leaseOut struct {
		LeaseID string `json:"lease"`
	}
	if err := json.Unmarshal(leaseRaw, &leaseOut); err != nil || leaseOut.LeaseID == "" {
		t.Fatal(err, string(leaseRaw))
	}
}

func inviteEncoded(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return "aru1:" + base64.RawURLEncoding.EncodeToString(b)
}

func pairPOSTPinned(t *testing.T, gwURL, pin, path string, in any) ([]byte, int) {
	t.Helper()
	b, err := json.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	hc, err := tlspin.PinnedHTTPClient(gwURL, pin, 15*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest(http.MethodPost, gwURL+path, bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := hc.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return raw, resp.StatusCode
}

func e2eAgent(t *testing.T, gwURL, pin, admin string) (id, token string) {
	t.Helper()
	raw := runCLI(t, aruBin, "admin", "token", "create", "--kind", "agent", "--user", "u1",
		"--gateway", gwURL, "--token", admin, "--gateway-pin", pin)
	var out struct {
		ID    string `json:"id"`
		Token string `json:"token"`
	}
	if err := json.Unmarshal(raw, &out); err != nil || out.ID == "" {
		t.Fatal(err, string(raw))
	}
	return out.ID, out.Token
}

func e2eCreateAndRedeem(t *testing.T, gwURL, pin, admin, agentID, device string) (pairingID, secret string) {
	t.Helper()
	raw := runCLI(t, aruBin, "admin", "pairing", "create", "--grant-token-id", agentID,
		"--gateway", gwURL, "--token", admin, "--gateway-pin", pin)
	var created struct {
		PairingID string `json:"pairing_id"`
		Secret    string `json:"secret"`
	}
	if err := json.Unmarshal(raw, &created); err != nil {
		t.Fatal(err, string(raw))
	}
	body, status := pairPOSTPinned(t, gwURL, pin, "/v1/pair/redeem", map[string]any{
		"pairing_id": created.PairingID, "secret": created.Secret, "session_key": "sess-e2e",
		"device_name": device, "platform": "linux", "offered_resources": []string{"echo"},
	})
	if status != http.StatusOK {
		t.Fatalf("redeem status=%d body=%s", status, body)
	}
	return created.PairingID, created.Secret
}

func e2eCreateRedeemApprove(t *testing.T, gwURL, pin, admin, agentID, device string) (pairingID, secret string) {
	t.Helper()
	pairingID, secret = e2eCreateAndRedeem(t, gwURL, pin, admin, agentID, device)
	runCLI(t, aruBin, "admin", "pairing", "approve", "--pairing-id", pairingID, "--resources", "echo",
		"--gateway", gwURL, "--token", admin, "--gateway-pin", pin)
	return pairingID, secret
}

func e2eCollect(t *testing.T, gwURL, pin, pairingID, session string) string {
	t.Helper()
	raw, status := pairPOSTPinned(t, gwURL, pin, "/v1/pair/collect", map[string]any{
		"pairing_id": pairingID, "session_key": session,
	})
	if status != http.StatusOK {
		t.Fatalf("collect status=%d body=%s", status, raw)
	}
	var out struct {
		NodeToken string `json:"node_token"`
	}
	if err := json.Unmarshal(raw, &out); err != nil || out.NodeToken == "" {
		t.Fatal(err, string(raw))
	}
	return out.NodeToken
}
