package node

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	webbridgedecl "github.com/zlxlabs/agent-remote-use/adapter/webbridge/decl"
	"github.com/zlxlabs/agent-remote-use/gateway"
	"github.com/zlxlabs/agent-remote-use/lease"
	"github.com/zlxlabs/agent-remote-use/proto"
	_ "modernc.org/sqlite"
)

// Two browser leases share fs. While A's reclaim is held at the pause point,
// B's reclaim must finish on the real serve loop and must not quarantine B's
// browser. A's lease directory must survive B's cleanup.
func TestParallelFSReclaimDoesNotQuarantineOtherLease(t *testing.T) {
	dir := t.TempDir()
	n, err := New(Config{
		GatewayURL: "http://127.0.0.1:1", Token: "t", Device: "mac1", DataDir: dir, AllowFS: true,
		StatusTicks: make(chan struct{}), DrainTimeout: time.Hour, AbortGrace: time.Hour,
		Probe: &Probe{SessionState: func() (sessionState, error) {
			return sessionState{ID: 1, Interactive: true}, nil
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	const p1, p2 = "browser:webbridge:p1", "browser:webbridge:p2"
	n.inv[p1] = &fakeUpstream{}
	n.inv[p2] = &fakeUpstream{}
	entered := make(chan struct{})
	release := make(chan struct{})
	n.reclaimPause = func(leaseID string) {
		if leaseID != "LA" {
			return
		}
		close(entered)
		<-release
	}
	for _, id := range []string{"LA", "LB"} {
		leaseDir := filepath.Join(dir, "leases", id)
		if err := os.MkdirAll(leaseDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(leaseDir, "owned.txt"), []byte(id), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	gateway, nodeConn := newStatusLoopTestConns(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = n.serve(ctx, nodeConn, func(msg proto.WSMessage) error { return writeWS(nodeConn, msg) })
	}()
	defer func() {
		select {
		case <-entered:
		default:
			close(release)
		}
		select {
		case <-release:
		default:
			close(release)
		}
		cancel()
		_ = gateway.CloseNow()
		_ = nodeConn.CloseNow()
		<-done
	}()
	drainDeviceStatus(t, ctx, gateway)

	grant := func(id string, seq int64, resources []string) {
		t.Helper()
		if err := writeWS(gateway, proto.WSMessage{Type: proto.WSLeaseUpdate, Op: "grant", Lease: &proto.LeaseWire{
			ID: id, Device: "mac1", Resources: resources, RemainingMillis: 60_000, Seq: seq,
		}}); err != nil {
			t.Fatal(err)
		}
	}
	grant("LA", 1, []string{p1, lease.ResourceFS})
	grant("LB", 2, []string{p2, lease.ResourceFS})
	reclaim := func(id string, resources []string) {
		t.Helper()
		if err := writeWS(gateway, proto.WSMessage{
			Type: proto.WSReclaim, LeaseID: id, Device: "mac1", ReclaimID: "rcl_" + id,
			LeaseResources: resources, Reason: proto.ReclaimRelease,
		}); err != nil {
			t.Fatal(err)
		}
	}
	reclaim("LA", []string{p1, lease.ResourceFS})
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("A reclaim did not reach the pause point")
	}
	reclaim("LB", []string{p2, lease.ResourceFS})
	var got proto.WSMessage
	if err := readWS(ctx, gateway, &got); err != nil {
		t.Fatal(err)
	}
	if got.Type != proto.WSReclaimResult || got.LeaseID != "LB" || got.Status != proto.ReclaimOK ||
		got.ErrorCode != "" || len(got.FailedResources) != 0 {
		t.Fatalf("B reclaim while A holds fs: %+v", got)
	}
	for _, want := range []string{p2, lease.ResourceFS} {
		var verdict proto.ResourceVerdict
		for _, v := range got.ResourceVerdicts {
			if v.Resource == want {
				verdict = v
			}
		}
		if verdict.Resource != want || !verdict.Ready || verdict.Clean != proto.CleanProven || verdict.FailedStep != "" {
			t.Fatalf("B verdict %s = %+v, want proven ready", want, got.ResourceVerdicts)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "leases", "LA", "owned.txt")); err != nil {
		t.Fatalf("B reclaim touched A's lease directory: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "leases", "LB")); !os.IsNotExist(err) {
		t.Fatalf("B reclaim left its lease directory, stat=%v", err)
	}

	close(release)
	var finished proto.WSMessage
	if err := readWS(ctx, gateway, &finished); err != nil {
		t.Fatal(err)
	}
	if finished.Type != proto.WSReclaimResult || finished.LeaseID != "LA" || finished.Status != proto.ReclaimOK ||
		len(finished.FailedResources) != 0 {
		t.Fatalf("A reclaim after release: %+v", finished)
	}
	if _, err := os.Stat(filepath.Join(dir, "leases", "LA")); !os.IsNotExist(err) {
		t.Fatalf("A reclaim left its lease directory, stat=%v", err)
	}
}

// A second fs reclaim for the same lease, while the first is still inside the
// pause point, keeps the existing BUSY replay and does not start another round.
func TestSameLeaseFSReclaimStaysBusy(t *testing.T) {
	dir := t.TempDir()
	n, err := New(Config{
		GatewayURL: "http://127.0.0.1:1", Token: "t", Device: "mac1", DataDir: dir, AllowFS: true,
		StatusTicks: make(chan struct{}), DrainTimeout: time.Hour, AbortGrace: time.Hour,
	})
	if err != nil {
		t.Fatal(err)
	}
	const browser = "browser:webbridge:p1"
	n.inv[browser] = &fakeUpstream{}
	n.applyLease(proto.WSMessage{Type: proto.WSLeaseUpdate, Op: "grant", Lease: &proto.LeaseWire{
		ID: "LA", Device: "mac1", Resources: []string{browser, lease.ResourceFS}, RemainingMillis: 60_000, Seq: 1,
	}})
	entered := make(chan struct{})
	release := make(chan struct{})
	var pauses int
	n.reclaimPause = func(leaseID string) {
		if leaseID != "LA" {
			return
		}
		pauses++
		if pauses == 1 {
			close(entered)
			<-release
		}
	}
	defer func() {
		select {
		case <-entered:
		default:
			close(release)
		}
		select {
		case <-release:
		default:
			close(release)
		}
	}()
	resources := []string{browser, lease.ResourceFS}
	order := proto.WSMessage{
		Type: proto.WSReclaim, LeaseID: "LA", Device: "mac1", ReclaimID: "rcl_first",
		LeaseResources: resources, Reason: proto.ReclaimRelease,
	}
	first := make(chan proto.WSMessage, 2)
	go n.runReclaim(order, func(msg proto.WSMessage) error {
		first <- msg
		return nil
	})
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("first reclaim did not reach the pause point")
	}
	replay := order
	replay.ReclaimID = "rcl_second"
	second := make(chan proto.WSMessage, 2)
	go n.runReclaim(replay, func(msg proto.WSMessage) error {
		second <- msg
		return nil
	})
	select {
	case busy := <-second:
		if busy.Type != proto.WSReclaimResult || busy.ReclaimID != "rcl_second" || busy.ErrorCode != proto.BUSY ||
			busy.PreviousReclaimID != "rcl_first" || busy.Status != "" || len(busy.ResourceVerdicts) != 0 ||
			len(busy.FailedResources) != 0 {
			t.Fatalf("same-lease fs replay: %+v", busy)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("same-lease fs replay produced no BUSY frame")
	}
	if pauses != 1 {
		t.Fatalf("replay started %d reclaim rounds, want 1", pauses)
	}
	close(release)
	select {
	case relayed := <-second:
		if relayed.ReclaimID != "rcl_first" || relayed.Status != proto.ReclaimOK || len(relayed.FailedResources) != 0 {
			t.Fatalf("replayed terminal frame: %+v", relayed)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("replay did not receive the original terminal frame")
	}
	select {
	case stray := <-first:
		t.Fatalf("original writer still received a frame after replay took it: %+v", stray)
	default:
	}
}

// The gateway HTTP release is the producer. The node Run loop consumes the
// reclaim frame. While the first lease is parked, the second lease's browser
// must stay out of resource_states and the first lease file must remain.
func TestSharedFSReclaimPersistsOtherBrowserAvailable(t *testing.T) {
	gatewayDir := t.TempDir()
	admin, err := gateway.Init(gatewayDir)
	if err != nil {
		t.Fatal(err)
	}
	g, err := gateway.Open(gatewayDir, lease.SystemClock{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = g.Close() })
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{Handler: g.Handler()}
	t.Cleanup(func() { _ = server.Close() })
	go func() { _ = server.Serve(ln) }()
	base := "http://" + ln.Addr().String()

	const p1, p2 = "browser:webbridge:p1", "browser:webbridge:p2"
	deviceToken := companionTokenFrom(t, companionPost(t, base, admin, "/v1/admin/devices", map[string]any{"name": "mac1"}))
	agentA := companionTokenFrom(t, companionPost(t, base, admin, "/v1/admin/tokens", map[string]any{
		"kind": proto.KindAgent, "user": "a", "resources": "mac1:" + p1 + ",mac1:fs",
	}))
	agentA2 := companionTokenFrom(t, companionPost(t, base, admin, "/v1/admin/tokens", map[string]any{
		"kind": proto.KindAgent, "user": "a2", "resources": "mac1:" + p1 + ",mac1:fs",
	}))
	agentB := companionTokenFrom(t, companionPost(t, base, admin, "/v1/admin/tokens", map[string]any{
		"kind": proto.KindAgent, "user": "b", "resources": "mac1:" + p2 + ",mac1:fs",
	}))
	agentB2 := companionTokenFrom(t, companionPost(t, base, admin, "/v1/admin/tokens", map[string]any{
		"kind": proto.KindAgent, "user": "b2", "resources": "mac1:" + p2 + ",mac1:fs",
	}))
	dataDir := t.TempDir()
	connected := make(chan struct{}, 1)
	n, err := New(Config{
		GatewayURL: base, Token: deviceToken, Device: "mac1", DataDir: dataDir, AllowFS: true,
		DrainTimeout: time.Hour, AbortGrace: time.Hour, Connected: connected,
		Probe: &Probe{SessionState: func() (sessionState, error) {
			return sessionState{ID: 1, Interactive: true}, nil
		}},
		Adapters: map[string]Invoker{
			p1: declaredUpstream{resource: p1, upstream: &fakeUpstream{}},
			p2: declaredUpstream{resource: p2, upstream: &fakeUpstream{}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	entered := make(chan struct{})
	release := make(chan struct{})
	var paused atomic.Bool
	n.reclaimPause = func(string) {
		if !paused.CompareAndSwap(false, true) {
			return
		}
		close(entered)
		<-release
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer func() {
		select {
		case <-entered:
		default:
			close(release)
		}
		select {
		case <-release:
		default:
			close(release)
		}
		cancel()
	}()
	go func() { _ = n.Run(ctx) }()
	select {
	case <-connected:
	case <-time.After(5 * time.Second):
		t.Fatal("node did not finish the gateway hello")
	}

	first := companionAcquire(t, base, agentA, []string{p1, lease.ResourceFS}, 0)
	second := companionAcquire(t, base, agentB, []string{p2, lease.ResourceFS}, 0)
	writeOwned(t, dataDir, leaseRaw(first))
	writeOwned(t, dataDir, leaseRaw(second))
	companionPost(t, base, agentA, "/v1/leases/release", map[string]any{"lease_id": first})
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("gateway reclaim frame did not reach the node")
	}
	// A distinct token for each profile waits in the gateway queue. The
	// profiles do not conflict, so pumpLocked delivers each one when that
	// reclaim_result commits. The HTTP response is the finished signal.
	// #494：排队请求同样带客户端前置句柄字段。
	waitA, waitASecret, err := proto.NewLeaseHandle()
	if err != nil {
		t.Fatal(err)
	}
	waitB, waitBSecret, err := proto.NewLeaseHandle()
	if err != nil {
		t.Fatal(err)
	}
	waitingA := companionPostAsync(base, agentA2, "/v1/leases", map[string]any{
		"holder": "t", "device": "mac1", "resources": []string{p1, lease.ResourceFS}, "wait_seconds": 30,
		"lease_id": waitA, "holder_key_hash": proto.HashLeaseSecret(waitASecret),
	})
	waitingB := companionPostAsync(base, agentB2, "/v1/leases", map[string]any{
		"holder": "t", "device": "mac1", "resources": []string{p2, lease.ResourceFS}, "wait_seconds": 30,
		"lease_id": waitB, "holder_key_hash": proto.HashLeaseSecret(waitBSecret),
	})
	companionPost(t, base, agentB, "/v1/leases/release", map[string]any{"lease_id": second})
	if _, ok := awaitCompanion(t, waitingB); !ok {
		t.Fatal("second browser was not granted after its reclaim")
	}
	released, state, hasState := readReclaimRow(t, gatewayDir, leaseRaw(second), p2)
	if !released || hasState {
		t.Fatalf("second browser after reclaim: released=%v state=%q hasState=%v", released, state, hasState)
	}
	if _, err := os.Stat(filepath.Join(dataDir, "leases", leaseRaw(first), "owned.txt")); err != nil {
		t.Fatalf("second reclaim removed the first lease file: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dataDir, "leases", leaseRaw(second))); !os.IsNotExist(err) {
		t.Fatalf("second lease directory stat=%v, want removed", err)
	}
	close(release)
	if _, ok := awaitCompanion(t, waitingA); !ok {
		t.Fatal("first browser was not granted after its reclaim")
	}
	released, _, _ = readReclaimRow(t, gatewayDir, leaseRaw(first), lease.ResourceFS)
	if !released {
		t.Fatal("first fs occupancy remained after its reclaim result")
	}
}

func leaseRaw(handle string) string {
	id, _, _ := strings.Cut(handle, ".")
	return id
}

type declaredUpstream struct {
	resource string
	upstream *fakeUpstream
}

func (d declaredUpstream) Invoke(tool string, params []byte) ([]byte, error) {
	return d.upstream.Invoke(tool, params)
}

func (d declaredUpstream) CleanupSession(leaseID, resource string) error {
	return d.upstream.CleanupSession(leaseID, resource)
}

func (d declaredUpstream) Decl() proto.AdapterDecl {
	decl := webbridgedecl.Declaration
	decl.Resource = d.resource
	return decl
}

func companionPost(t *testing.T, base, token, path string, payload any) json.RawMessage {
	t.Helper()
	body, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest(http.MethodPost, base+path, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("%s status=%d body=%s", path, resp.StatusCode, raw)
	}
	return raw
}

func companionTokenFrom(t *testing.T, raw json.RawMessage) string {
	t.Helper()
	var out struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(raw, &out); err != nil || out.Token == "" {
		t.Fatalf("token response %s: %v", raw, err)
	}
	return out.Token
}

func companionAcquire(t *testing.T, base, token string, resources []string, wait int) string {
	t.Helper()
	// #494 客户端前置生成句柄：请求体带 lease_id 与 holder_key_hash，
	// 句柄取本地生成值（网关响应不含 lease 字段）。
	id, secret, err := proto.NewLeaseHandle()
	if err != nil {
		t.Fatal(err)
	}
	companionPost(t, base, token, "/v1/leases", map[string]any{
		"holder": "t", "device": "mac1", "resources": resources, "wait_seconds": wait,
		"lease_id": id, "holder_key_hash": proto.HashLeaseSecret(secret),
	})
	return id + "." + secret
}

func writeOwned(t *testing.T, dataDir, leaseID string) {
	t.Helper()
	dir := filepath.Join(dataDir, "leases", leaseID)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "owned.txt"), []byte(leaseID), 0o600); err != nil {
		t.Fatal(err)
	}
}

type companionHTTP struct {
	status int
	body   []byte
	err    error
}

func companionPostAsync(base, token, path string, payload any) <-chan companionHTTP {
	out := make(chan companionHTTP, 1)
	go func() {
		body, err := json.Marshal(payload)
		if err != nil {
			out <- companionHTTP{err: err}
			return
		}
		req, err := http.NewRequest(http.MethodPost, base+path, bytes.NewReader(body))
		if err != nil {
			out <- companionHTTP{err: err}
			return
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		client := &http.Client{Timeout: 10 * time.Second}
		resp, err := client.Do(req)
		if err != nil {
			out <- companionHTTP{err: err}
			return
		}
		defer resp.Body.Close()
		raw, err := io.ReadAll(resp.Body)
		out <- companionHTTP{status: resp.StatusCode, body: raw, err: err}
	}()
	return out
}

func awaitCompanion(t *testing.T, ch <-chan companionHTTP) (json.RawMessage, bool) {
	t.Helper()
	got := <-ch
	if got.err != nil || got.status != http.StatusOK {
		t.Fatalf("queued acquire status=%d err=%v body=%s", got.status, got.err, got.body)
	}
	return got.body, true
}

func readReclaimRow(t *testing.T, gatewayDir, leaseID, resource string) (released bool, state string, hasState bool) {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(gatewayDir, "aru.db")+"?_pragma=busy_timeout(5000)&mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.QueryRow(`SELECT released_at IS NOT NULL FROM lease_resources WHERE lease_id = ? AND resource = ?`, leaseID, resource).Scan(&released); err != nil {
		t.Fatal(err)
	}
	err = db.QueryRow(`SELECT state FROM resource_states WHERE device = 'mac1' AND resource = ?`, resource).Scan(&state)
	if err == sql.ErrNoRows {
		return released, "", false
	}
	if err != nil {
		t.Fatal(err)
	}
	return released, state, true
}

func drainDeviceStatus(t *testing.T, ctx context.Context, conn *websocket.Conn) {
	t.Helper()
	var frame proto.WSMessage
	if err := readWS(ctx, conn, &frame); err != nil || frame.Type != proto.WSDeviceStatus {
		t.Fatalf("device status before reclaim: type=%s err=%v", frame.Type, err)
	}
}
