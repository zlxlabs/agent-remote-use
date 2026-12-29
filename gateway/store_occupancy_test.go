package gateway

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/zlxlabs/agent-remote-use/lease"
	"github.com/zlxlabs/agent-remote-use/proto"
)

func markLeasePending(t *testing.T, h *harness, id, reason string) {
	t.Helper()
	l, err := h.g.getLease(id)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.g.updateReclaim(lease.MarkReclaimPending(h.g.clock.Now().UTC(), l, reason)); err != nil {
		t.Fatal(err)
	}
}

func occupancyDB(t *testing.T, dir string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", sqliteDSN(filepath.Join(dir, "aru.db")))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func assertOccupancy(t *testing.T, db *sql.DB, id, resource string, heldByHolder, occupied bool) {
	t.Helper()
	var holder, unclean bool
	err := db.QueryRow(`SELECT holder_released_at IS NULL, released_at IS NULL
		FROM lease_resources WHERE lease_id = ? AND resource = ?`, id, resource).Scan(&holder, &unclean)
	if err != nil || holder != heldByHolder || unclean != occupied {
		t.Fatalf("%s/%s holder=%v occupied=%v err=%v, want holder=%v occupied=%v", id, resource, holder, unclean, err, heldByHolder, occupied)
	}
}

func assertOccupancyIndex(t *testing.T, db *sql.DB, id, resource string) {
	t.Helper()
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`INSERT INTO leases(id, device, holder_token_id, ttl_seconds, created_at, expires_at)
		SELECT 'l_index_probe', device, holder_token_id, ttl_seconds, created_at, expires_at FROM leases WHERE id = ?`, id); err != nil {
		t.Fatal(err)
	}
	_, err = tx.Exec(`INSERT INTO lease_resources(lease_id, device, resource) VALUES ('l_index_probe', 'mac1', ?)`, resource)
	var sqliteErr interface{ Code() int }
	if !errors.As(err, &sqliteErr) || sqliteErr.Code() != 2067 { // SQLITE_CONSTRAINT_UNIQUE，而非外键/主键错误
		t.Fatalf("duplicate occupation must fail with SQLite UNIQUE, got %v", err)
	}
}

// 测试进程充当真实 HTTP/WS 网关。arm 后下一次网关写 WS 会在落库之后、
// 序列化之前停住。父进程直接杀掉它，不让正常关闭掩盖崩溃窗口。
func occupancyGatewayChild(t *testing.T, dir string) {
	h := startGatewayAt(t, dir)
	fmt.Println(h.url)
	input := bufio.NewScanner(os.Stdin)
	for input.Scan() {
		if input.Text() == "pump" {
			waitFor(t, "HTTP acquire queued", func() bool {
				h.g.mu.Lock()
				defer h.g.mu.Unlock()
				return len(h.g.queue) == 1
			})
			h.g.mu.Lock()
			granted, err := h.g.pumpLocked(h.g.clock.Now().UTC(), "mac1")
			queued := len(h.g.queue)
			h.g.mu.Unlock()
			if err != nil || len(granted) != 0 || queued != 1 {
				t.Fatalf("pump during paused reclaim granted=%d queued=%d err=%v", len(granted), queued, err)
			}
			fmt.Println("still queued")
			continue
		}
		if input.Text() == "quiesce" {
			waitFor(t, "reclaim registration released", func() bool {
				h.g.mu.Lock()
				defer h.g.mu.Unlock()
				_, busy := h.g.reclaimInFlight["mac1"]
				return !busy
			})
			fmt.Println("quiesced")
			continue
		}
		if input.Text() != "arm" {
			t.Fatalf("unknown control command %q", input.Text())
		}
		s := &wsSession{device: "mac1", writeEntered: make(chan struct{}, 1), blockWrite: make(chan struct{})}
		h.g.mu.Lock()
		h.g.conns["mac1"] = s
		h.g.mu.Unlock()
		fmt.Println("armed")
		go func() {
			<-s.writeEntered
			fmt.Println("blocked")
		}()
	}
	if err := input.Err(); err != nil {
		t.Fatal(err)
	}
}

func spawnOccupancyGateway(t *testing.T, dir, admin string) (*harness, io.Writer, *bufio.Scanner, func()) {
	t.Helper()
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	t.Cleanup(cancel)
	cmd := exec.CommandContext(ctx, bin, "-test.run=^TestOccupancySurvivesGatewayCrash$")
	cmd.Env = append(os.Environ(), "ARU_OCCUPANCY_TEST_DIR="+dir)
	cmd.Stderr = os.Stderr
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	stop := func() {
		if cmd.ProcessState == nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	}
	t.Cleanup(stop)
	lines := bufio.NewScanner(out)
	if !lines.Scan() || !strings.HasPrefix(lines.Text(), "http://127.0.0.1:") {
		t.Fatalf("gateway child listening address = %q, err=%v", lines.Text(), lines.Err())
	}
	return &harness{url: lines.Text(), admin: admin, client: newTestHTTPClient(t)}, in, lines, stop
}

func startOccupancyRequest(t *testing.T, h *harness, agent, path string, body any) <-chan error {
	t.Helper()
	payload, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest(http.MethodPost, h.url+path, strings.NewReader(string(payload)))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+agent)
	req.Header.Set("Content-Type", "application/json")
	done := make(chan error, 1)
	go func() {
		resp, err := http.DefaultClient.Do(req)
		if resp != nil {
			_ = resp.Body.Close()
		}
		done <- err
	}()
	return done
}

func TestOccupancySurvivesGatewayCrash(t *testing.T) {
	t.Parallel()
	if dir := os.Getenv("ARU_OCCUPANCY_TEST_DIR"); dir != "" {
		occupancyGatewayChild(t, dir)
		return
	}
	for _, mode := range []string{"whole", "partial", "resource lost"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			admin, err := Init(dir)
			if err != nil {
				t.Fatal(err)
			}
			h, control, lines, crash := spawnOccupancyGateway(t, dir, admin)
			adapters := map[string]string{"echo": "echo", "browser:webbridge:work": "webbridge"}
			nodeToken := h.addDevice(t, "mac1")
			node := dialFakeNode(t, h, "mac1", nodeToken, adapters)
			a := h.createAgent(t, "mac1:echo", "mac1:browser:webbridge:work")
			b := h.createAgent(t, "mac1:echo")
			wants := []string{"echo"}
			if mode != "whole" {
				wants = append(wants, "browser:webbridge:work")
			}
			handle := leaseIDFrom(t, acquireBody(t, h, a, map[string]any{"device": "mac1", "resources": wants}, http.StatusOK))
			id := leaseRawID(handle)
			node.readFrame(t, "initial grant")
			db := occupancyDB(t, dir)
			assertOccupancy(t, db, id, "echo", true, true)
			if _, err := io.WriteString(control, "arm\n"); err != nil {
				t.Fatal(err)
			}
			if !lines.Scan() || lines.Text() != "armed" {
				t.Fatalf("pause not armed: %q (%v)", lines.Text(), lines.Err())
			}
			var releaseDone <-chan error
			if mode == "resource lost" {
				node.send(t, proto.WSMessage{Type: proto.WSResourceLost, Device: "mac1", LeaseID: id, Resource: "echo"})
			} else {
				body := map[string]string{"lease_id": handle}
				if mode == "partial" {
					body["resource"] = "echo"
				}
				releaseDone = startOccupancyRequest(t, h, a, "/v1/leases/release", body)
			}
			if !lines.Scan() || lines.Text() != "blocked" {
				t.Fatalf("write did not reach post-commit pause: %q (%v)", lines.Text(), lines.Err())
			}
			var stateRows int
			if err := db.QueryRow(`SELECT COUNT(*) FROM resource_states WHERE device = 'mac1' AND resource = 'echo'`).Scan(&stateRows); err != nil || stateRows != 0 {
				t.Fatalf("pause must precede draining write: count=%d err=%v", stateRows, err)
			}
			request := map[string]any{"device": "mac1", "resource": "echo"}
			raw := acquireBody(t, h, b, request, http.StatusConflict)
			if errCode(t, raw) != proto.BUSY {
				t.Fatalf("acquire at pause want BUSY: %s", raw)
			}
			assertOccupancy(t, db, id, "echo", false, true)
			assertOccupancyIndex(t, db, id, "echo")
			queuedDone := startOccupancyRequest(t, h, b, "/v1/leases", queuedBody(t, map[string]any{
				"device": "mac1", "resource": "echo", "holder": "queued", "wait_seconds": 60,
			}))
			if _, err := io.WriteString(control, "pump\n"); err != nil {
				t.Fatal(err)
			}
			if !lines.Scan() || lines.Text() != "still queued" {
				t.Fatalf("queue must remain blocked: %q (%v)", lines.Text(), lines.Err())
			}
			crash()
			if <-queuedDone == nil {
				t.Fatal("queued request unexpectedly completed during the pause")
			}
			if releaseDone != nil && <-releaseDone == nil {
				t.Fatal("HTTP release unexpectedly completed past the paused WS write")
			}

			h, control, lines, _ = spawnOccupancyGateway(t, dir, admin)
			node = dialFakeNode(t, h, "mac1", nodeToken, adapters)
			if mode != "whole" {
				grant := node.readFrame(t, "hello restores only the sibling")
				if grant.Type != proto.WSLeaseUpdate || grant.Op != "grant" || grant.Lease == nil || grant.Lease.ID != id ||
					!slices.Equal(grant.Lease.Resources, []string{"browser:webbridge:work"}) {
					t.Fatalf("hello lease_update = %+v lease=%+v", grant, grant.Lease)
				}
				assertOccupancy(t, db, id, "browser:webbridge:work", true, true)
			}
			order := node.readFrame(t, "hello must resend pending cleanup")
			wantReason := proto.ReclaimRelease
			if mode == "resource lost" {
				wantReason = proto.ReclaimResourceLost
			}
			if order.Type != proto.WSReclaim || order.LeaseID != id || order.ReclaimID == "" || order.Reason != wantReason {
				t.Fatalf("hello reclaim=%+v want %s for %s", order, wantReason, id)
			}
			if (mode == "whole" && (len(order.Resources) != 0 || !slices.Equal(order.LeaseResources, []string{"echo"}))) ||
				(mode != "whole" && !slices.Equal(order.Resources, []string{"echo"})) {
				t.Fatalf("hello reclaim targets=%+v", order)
			}
			if raw := acquireBody(t, h, b, request, http.StatusConflict); errCode(t, raw) != proto.BUSY {
				t.Fatalf("before reclaim result want BUSY: %s", raw)
			}
			result := proto.WSMessage{Type: proto.WSReclaimResult, LeaseID: id, Device: "mac1", Op: order.Reason,
				Resources: order.Resources, Status: proto.ReclaimOK, ReclaimID: order.ReclaimID}
			if mode == "resource lost" {
				// 真实节点把 resource_lost 回报为隔离，只有 clear 成功才放行。
				result.Status = proto.ReclaimQuarantine
				node.send(t, result)
				waitFor(t, "lost resource quarantined", func() bool {
					var state string
					return db.QueryRow(`SELECT state FROM resource_states WHERE device = 'mac1' AND resource = 'echo'`).Scan(&state) == nil && state == lease.StateQuarantined
				})
				assertOccupancy(t, db, id, "echo", false, true)
				// 等结果撤销登记后本轮 clear 才能下发，不重发 clear 请求。
				if _, err := io.WriteString(control, "quiesce\n"); err != nil {
					t.Fatal(err)
				}
				if !lines.Scan() || lines.Text() != "quiesced" {
					t.Fatalf("reclaim did not quiesce: %q (%v)", lines.Text(), lines.Err())
				}
				h.do(t, admin, http.MethodPost, "/v1/admin/devices/clear", map[string]string{"name": "mac1"}, http.StatusOK)
				clear := node.readFrame(t, "admin clear of lost echo")
				if clear.Type != proto.WSReclaimClear || clear.Op != "clear" || clear.LeaseID != id || clear.LeaseEnded || !slices.Equal(clear.Resources, []string{"echo"}) {
					t.Fatalf("partial lost clear=%+v", clear)
				}
				result.Op, result.Status, result.ReclaimID = clear.Op, proto.ReclaimOK, clear.ReclaimID
			}
			node.send(t, result)
			if mode == "resource lost" {
				// clear 后主动驱动队列不是本卡契约，先等终态字节落盘。
				waitFor(t, "clear released occupancy", func() bool {
					var released bool
					return db.QueryRow(`SELECT released_at IS NOT NULL FROM lease_resources WHERE lease_id = ? AND resource = 'echo'`, id).Scan(&released) == nil && released
				})
			} else {
				request["wait_seconds"] = 4
			}
			// 复用 request 会撞已注入的 lease_id（#494），第二次申请用新 body。
			newID := leaseRawID(leaseIDFrom(t, acquireBody(t, h, b, map[string]any{"device": "mac1", "resource": "echo", "holder": "t", "wait_seconds": 4}, http.StatusOK)))
			assertOccupancy(t, db, id, "echo", false, false)
			assertOccupancy(t, db, newID, "echo", true, true)
		})
	}
}

func TestOccupancySurvivesDrainingWriteFailure(t *testing.T) {
	t.Parallel()
	h := startGateway(t)
	node := dialFakeNode(t, h, "mac1", h.addDevice(t, "mac1"), map[string]string{"echo": "echo"})
	a := h.createAgent(t, "mac1:echo")
	request := map[string]any{"device": "mac1", "resource": "echo"}
	handle := leaseIDFrom(t, acquireBody(t, h, a, request, http.StatusOK))
	node.readFrame(t, "grant")
	if _, err := h.g.db.Exec(`CREATE TRIGGER abort_drain BEFORE INSERT ON resource_states
		WHEN NEW.state = 'draining' BEGIN SELECT RAISE(ABORT, 'drain write denied'); END`); err != nil {
		t.Fatal(err)
	}
	raw := h.do(t, a, http.MethodPost, "/v1/leases/release", map[string]string{"lease_id": handle}, http.StatusInternalServerError)
	if !strings.Contains(string(raw), "drain write denied") {
		t.Fatalf("want original write failure, got %s", raw)
	}
	assertOccupancy(t, h.g.db, leaseRawID(handle), "echo", false, true)
	if raw := acquireBody(t, h, a, map[string]any{"device": "mac1", "resource": "echo", "holder": "t"}, http.StatusConflict); errCode(t, raw) != proto.BUSY {
		t.Fatalf("without draining row want BUSY: %s", raw)
	}
	if f := node.readFrame(t, "release push"); f.Type != proto.WSLeaseUpdate || f.Op != "release" {
		t.Fatalf("expected lease update prior to failed draining write, got %+v", f)
	}
	node.expectSilence(t, "failed draining write must not dispatch reclaim")
}

func TestOccupancyFullReleaseWaitsForPartialReclaim(t *testing.T) {
	t.Parallel()
	h := startGateway(t)
	const sibling = "browser:webbridge:work"
	node := dialFakeNode(t, h, "mac1", h.addDevice(t, "mac1"), map[string]string{"echo": "echo", sibling: "webbridge"})
	a := h.createAgent(t, "mac1:echo", "mac1:"+sibling)
	handle := leaseIDFrom(t, acquireBody(t, h, a, map[string]any{"device": "mac1", "resources": []string{"echo", sibling}}, http.StatusOK))
	id := leaseRawID(handle)
	node.readFrame(t, "original grant")
	h.do(t, a, http.MethodPost, "/v1/leases/release", map[string]string{"lease_id": handle, "resource": "echo"}, http.StatusOK)
	node.readFrame(t, "partial release update")
	partial := node.readFrame(t, "partial reclaim")
	if partial.Type != proto.WSReclaim || partial.LeaseID != id || !slices.Equal(partial.Resources, []string{"echo"}) {
		t.Fatalf("partial reclaim=%+v", partial)
	}
	h.do(t, a, http.MethodPost, "/v1/leases/release", map[string]string{"lease_id": handle}, http.StatusOK)
	node.readFrame(t, "full release update")
	assertOccupancy(t, h.g.db, id, "echo", false, true)
	assertOccupancy(t, h.g.db, id, sibling, false, true)
	node.send(t, proto.WSMessage{Type: proto.WSReclaimResult, Device: "mac1", LeaseID: id, Op: partial.Reason,
		Status: proto.ReclaimOK, ReclaimID: partial.ReclaimID, Resources: partial.Resources})
	whole := node.readFrame(t, "full reclaim after partial completes")
	if whole.Type != proto.WSReclaim || whole.LeaseID != id || len(whole.Resources) != 0 ||
		!slices.Equal(whole.LeaseResources, []string{sibling}) || whole.ReclaimID == partial.ReclaimID {
		t.Fatalf("full reclaim must exclude cleaned echo: %+v", whole)
	}
	assertOccupancy(t, h.g.db, id, "echo", false, false)
	assertOccupancy(t, h.g.db, id, sibling, false, true)
}

func TestCompanionFSSharedAcrossHTTPLeases(t *testing.T) {
	t.Parallel()
	h := startGateway(t)
	const p1, p2, fs = "browser:webbridge:p1", "browser:webbridge:p2", lease.ResourceFS
	node := dialFakeNode(t, h, "mac1", h.addDevice(t, "mac1"), map[string]string{p1: "webbridge", p2: "webbridge", fs: "fs"})
	a, b := h.createAgent(t, "mac1:"+p1, "mac1:"+fs), h.createAgent(t, "mac1:"+p2, "mac1:"+fs)
	first := leaseIDFrom(t, acquireBody(t, h, a, map[string]any{"device": "mac1", "resources": []string{p1, fs}}, http.StatusOK))
	node.readFrame(t, "first browser and fs grant")
	second := leaseIDFrom(t, acquireBody(t, h, b, map[string]any{"device": "mac1", "resources": []string{p2, fs}, "wait_seconds": 0}, http.StatusOK))
	x, y := leaseRawID(first), leaseRawID(second)
	grant := node.readFrame(t, "second browser and fs grant")
	if grant.Type != proto.WSLeaseUpdate || grant.Lease == nil || grant.Lease.ID != y || !slices.Equal(grant.Lease.Resources, []string{p2, fs}) {
		t.Fatalf("second grant=%+v lease=%+v", grant, grant.Lease)
	}
	assertOccupancy(t, h.g.db, x, fs, true, true)
	assertOccupancy(t, h.g.db, y, fs, true, true)
	h.do(t, a, http.MethodPost, "/v1/leases/release", map[string]string{"lease_id": first}, http.StatusOK)
	node.readFrame(t, "first release update")
	order := node.readFrame(t, "first reclaim dispatch")
	if order.Type != proto.WSReclaim || order.LeaseID != x || order.ReclaimID == "" || !slices.Equal(order.LeaseResources, []string{p1, fs}) {
		t.Fatalf("first reclaim=%+v", order)
	}
	assertOccupancy(t, h.g.db, x, fs, false, true)
	assertOccupancy(t, h.g.db, y, fs, true, true)
	node.send(t, proto.WSMessage{Type: proto.WSReclaimResult, Device: "mac1", LeaseID: x, Op: order.Reason,
		Status: proto.ReclaimOK, ReclaimID: order.ReclaimID})
	waitFor(t, "first fs reclaim completed", func() bool {
		var released bool
		return h.g.db.QueryRow(`SELECT released_at IS NOT NULL FROM lease_resources WHERE lease_id = ? AND resource = ?`, x, fs).
			Scan(&released) == nil && released
	})
	assertOccupancy(t, h.g.db, y, fs, true, true)
	if raw := h.do(t, b, http.MethodGet, "/v1/leases/"+second, nil, http.StatusOK); !slices.Equal(resourcesFrom(t, raw), []string{p2, fs}) {
		t.Fatalf("reclaim affected the second holder: %s", raw)
	}
}

func seedLegacyPendingOccupancy(t *testing.T, db *sql.DB) (id, nodeToken, agent string) {
	t.Helper()
	return seedLegacyPendingReclaim(t, db, "echo", proto.ReclaimRelease)
}

// seedLegacyPendingReclaim 按 0404 的在线整租写序列落一条仍待回收的父租约：
// 旧 saveReleased 同时打租约与资源 released_at，旧 updateReclaim 再单独写 pending 与 reclaim_reason。
func seedLegacyPendingReclaim(t *testing.T, db *sql.DB, resource, reason string) (id, nodeToken, agent string) {
	t.Helper()
	if _, err := db.Exec(`CREATE TABLE schema_migrations (id TEXT PRIMARY KEY, applied_at INTEGER NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	paths, err := fs.Glob(sqlFS, "sql/*.sql")
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range paths {
		if path >= "sql/0405_" {
			break
		}
		body, err := sqlFS.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		tx, err := db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		if err := execScript(tx, string(body)); err != nil {
			tx.Rollback()
			t.Fatal(err)
		}
		if _, err := tx.Exec(`INSERT INTO schema_migrations VALUES (?, 1)`, strings.TrimSuffix(baseName(path), ".sql")); err != nil {
			tx.Rollback()
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	old := &Gateway{db: db, clock: lease.SystemClock{}}
	agent, token, err := newToken(proto.KindAgent, "migration", "")
	if err != nil {
		t.Fatal(err)
	}
	token.resources = []resourceGrant{{device: "mac1", resource: resource}}
	if err := old.insertToken(token); err != nil {
		t.Fatal(err)
	}
	nodeToken, nodeRec, err := newToken(proto.KindNode, "", "mac1")
	if err != nil {
		t.Fatal(err)
	}
	if err := old.insertToken(nodeRec); err != nil {
		t.Fatal(err)
	}
	if err := old.insertDevice("mac1", nodeRec.id); err != nil {
		t.Fatal(err)
	}
	now := old.clock.Now().UTC()
	id = "l_legacy_pending"
	if err := old.insertLease(lease.Acquire(now, id, "mac1", token.id, []string{resource}, 0)); err != nil {
		t.Fatal(err)
	}
	// 0404 的在线整租写序列：旧 saveReleased 同时打两行，旧 updateReclaim
	// 独立提交 pending。用真实旧 schema 和生产 SQL（不是新内存模型）生成。
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`UPDATE leases SET released_at = ? WHERE id = ?`, now.Unix(), id); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(`UPDATE lease_resources SET released_at = ? WHERE lease_id = ? AND released_at IS NULL`, now.Unix(), id); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE leases SET reclaim_pending_at = ?, reclaim_reason = ? WHERE id = ?`, now.Unix(), reason, id); err != nil {
		t.Fatal(err)
	}
	return id, nodeToken, agent
}

// 0407 把已结束租约的 end_reason 一律写成 unknown，待回收的真实原因仍在 leases.reclaim_reason。
// 升级后节点按命令 Reason 回 reclaim_result（node/reclaim_engine.go 先把 Reason 拷贝 Op）且清洁已证明时，
// revoke/restart 的桌面仍隔离，release 恢复。
func TestMigratedPendingReclaimKeepsDesktopDisposition(t *testing.T) {
	t.Parallel()
	const desktop = lease.ResourceDesktop
	for _, tc := range []struct {
		reason string
		want   string
	}{
		{proto.ReclaimRevoke, lease.StateQuarantined},
		{proto.ReclaimRestart, lease.StateQuarantined},
		{proto.ReclaimRelease, lease.StateAvailable},
	} {
		t.Run(tc.reason, func(t *testing.T) {
			dir := t.TempDir()
			db := occupancyDB(t, dir)
			id, nodeToken, _ := seedLegacyPendingReclaim(t, db, desktop, tc.reason)
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			h := startGatewayAt(t, dir)
			var endReason, leaseReason, resourceReason string
			var released bool
			if err := h.g.db.QueryRow(`SELECT l.end_reason, l.reclaim_reason, r.reclaim_reason, r.released_at IS NOT NULL
				FROM leases l JOIN lease_resources r ON r.lease_id = l.id
				WHERE l.id = ? AND r.resource = ?`, id, desktop).Scan(&endReason, &leaseReason, &resourceReason, &released); err != nil {
				t.Fatal(err)
			}
			if endReason != "unknown" || leaseReason != tc.reason || resourceReason != "" || released {
				t.Fatalf("after upgrade end=%q lease_reason=%q resource_reason=%q released=%v, want unknown/%s/empty/occupied", endReason, leaseReason, resourceReason, released, tc.reason)
			}
			node := dialFakeNode(t, h, "mac1", nodeToken, map[string]string{desktop: "desktop"})
			order := node.readFrame(t, "legacy pending desktop reclaim")
			if order.Type != proto.WSReclaim || order.Reason != tc.reason || order.LeaseID != id || order.ReclaimID == "" ||
				len(order.Resources) != 0 || !slices.Equal(order.LeaseResources, []string{desktop}) {
				t.Fatalf("legacy pending replay = %+v", order)
			}
			node.send(t, proto.WSMessage{
				Type: proto.WSReclaimResult, Op: order.Reason, LeaseID: id, Device: "mac1",
				BootID: "boot_inflight", ReclaimID: order.ReclaimID, Status: proto.ReclaimOK,
				ResourceVerdicts: []proto.ResourceVerdict{{
					Resource: desktop, Clean: proto.CleanProven, Ready: true, Seq: 1,
				}},
			})
			// 回执在读循环里应用；等状态离开 draining，避免连接清理先清掉在飞登记。
			waitFor(t, "reclaim result applied", func() bool {
				state, _, _ := readResourceRow(t, h, "mac1", desktop)
				return state != lease.StateDraining
			})
			state, reason, _ := readResourceRow(t, h, "mac1", desktop)
			if state != tc.want || tc.want == lease.StateQuarantined && reason != tc.reason {
				t.Fatalf("state=%q reason=%q, want %s/%s", state, reason, tc.want, tc.reason)
			}
		})
	}
}

func TestOccupancyMigrationReopensLegacyPendingRows(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	db := occupancyDB(t, dir)
	id, nodeToken, agent := seedLegacyPendingOccupancy(t, db)
	if _, err := db.Exec(`UPDATE devices SET created_at = (SELECT created_at - 1 FROM leases WHERE id = ?) WHERE name = ?`, id, "mac1"); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	h := startGatewayAt(t, dir)
	assertOccupancy(t, h.g.db, id, "echo", false, true)
	assertOccupancyIndex(t, h.g.db, id, "echo")
	node := dialFakeNode(t, h, "mac1", nodeToken, map[string]string{"echo": "echo"})
	order := node.readFrame(t, "legacy pending reclaim")
	if order.Type != proto.WSReclaim || order.Reason != proto.ReclaimRelease || order.LeaseID != id || order.ReclaimID == "" ||
		len(order.Resources) != 0 || !slices.Equal(order.LeaseResources, []string{"echo"}) {
		t.Fatalf("legacy pending replay = %+v", order)
	}
	request := map[string]any{"device": "mac1", "resource": "echo"}
	if raw := acquireBody(t, h, agent, request, http.StatusConflict); errCode(t, raw) != proto.BUSY {
		t.Fatalf("legacy occupied resource want BUSY: %s", raw)
	}
	var reason string
	if err := h.g.db.QueryRow(`SELECT end_reason FROM leases WHERE id = ?`, id).Scan(&reason); err != nil || reason != "unknown" {
		t.Fatalf("legacy end_reason=%q err=%v, want unknown even with transient release reason", reason, err)
	}
	node.send(t, proto.WSMessage{Type: proto.WSReclaimResult, Device: "mac1", LeaseID: id, Op: order.Reason,
		Status: proto.ReclaimOK, ReclaimID: order.ReclaimID})
	// 复用 request 会撞已注入的 lease_id（#494），第二次申请用新 body。
	current := leaseIDFrom(t, acquireBody(t, h, agent, map[string]any{"device": "mac1", "resource": "echo", "holder": "t", "wait_seconds": 10}, http.StatusOK))
	assertPreviousLeaseEvidence(t, h, agent, current, "echo", id, proto.ReclaimRelease, true)
}

// extendLease 重激活本租约已释放的行（#449 A2）：清空失败终态字段并恢复持有。
func TestExtendLeaseReactivatesReleasedRow(t *testing.T) {
	t.Parallel()
	h := startGateway(t)
	h.addDevice(t, "mac1")
	a := h.createAgent(t, "mac1:echo", "mac1:"+lease.ResourceFS)
	l := h.insertLeaseForToken(t, a, "mac1", "echo", lease.ResourceFS)
	if _, err := h.g.db.Exec(`UPDATE lease_resources SET holder_released_at = 1700000000, released_at = 1700000001,
		reclaim_reason = 'release', reclaim_failed_at = 1700000002, reclaim_error = 'boom'
		WHERE lease_id = ? AND resource = 'echo'`, l.ID); err != nil {
		t.Fatal(err)
	}
	if err := h.g.extendLease(l, []string{"echo"}); err != nil {
		t.Fatalf("extend must reactivate the released row: %v", err)
	}
	var holderReleased, released, clean bool
	var reason string
	if err := h.g.db.QueryRow(`SELECT holder_released_at IS NULL, released_at IS NULL,
		reclaim_failed_at IS NULL AND reclaim_error = '', reclaim_reason
		FROM lease_resources WHERE lease_id = ? AND resource = 'echo'`, l.ID).Scan(&holderReleased, &released, &clean, &reason); err != nil {
		t.Fatal(err)
	}
	if !holderReleased || !released || !clean || reason != "" {
		t.Fatalf("reactivated row must be re-held and clean: holder=%v released=%v clean=%v reason=%q", holderReleased, released, clean, reason)
	}
}

// 重激活撞 lease_resources_active 唯一索引（他租约并发占用）映射 BUSY，
// 行保持已释放+失败终态不变（#449 A2）。
func TestExtendLeaseUniqueCollisionMapsBusy(t *testing.T) {
	t.Parallel()
	h := startGateway(t)
	h.addDevice(t, "mac1")
	a := h.createAgent(t, "mac1:echo", "mac1:"+lease.ResourceFS)
	l := h.insertLeaseForToken(t, a, "mac1", "echo", lease.ResourceFS)
	if _, err := h.g.db.Exec(`UPDATE lease_resources SET holder_released_at = 1700000000, released_at = 1700000001,
		reclaim_failed_at = 1700000002, reclaim_error = 'boom'
		WHERE lease_id = ? AND resource = 'echo'`, l.ID); err != nil {
		t.Fatal(err)
	}
	b := h.createAgent(t, "mac1:echo")
	h.insertLeaseForToken(t, b, "mac1", "echo")
	err := h.g.extendLease(l, []string{"echo"})
	if !proto.Is(err, proto.BUSY) {
		t.Fatalf("unique collision on reactivation must map to BUSY, got %v", err)
	}
	var released, failed bool
	if err := h.g.db.QueryRow(`SELECT released_at IS NOT NULL, reclaim_failed_at IS NOT NULL
		FROM lease_resources WHERE lease_id = ? AND resource = 'echo'`, l.ID).Scan(&released, &failed); err != nil {
		t.Fatal(err)
	}
	if !released || !failed {
		t.Fatalf("busy extend must leave the row released+failed: released=%v failed=%v", released, failed)
	}
}
