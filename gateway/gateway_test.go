package gateway

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zlxlabs/agent-remote-use/client"
	"github.com/zlxlabs/agent-remote-use/lease"
	"github.com/zlxlabs/agent-remote-use/proto"
)

func TestRunRequiresListenAndDataDir(t *testing.T) {
	err := Run(nil, nil, t.TempDir(), 0, false)
	if !proto.Is(err, proto.BAD_REQUEST) {
		t.Fatalf("missing listen: %v", err)
	}
	err = Run([]string{"127.0.0.1:0"}, nil, "", 0, false)
	if !proto.Is(err, proto.BAD_REQUEST) {
		t.Fatalf("missing data-dir: %v", err)
	}
}

func TestEvidenceOpUnpacksGatewayBundleIntoCurrentDirectory(t *testing.T) {
	h := fileFixture(t)
	content := []byte("artifact from real gateway handler")
	put := putFileOK(t, h.harness, h.agent, h.lease, "note.txt", content)
	server := httptest.NewServer(h.g.Handler())
	defer server.Close()

	ops := client.Table()
	for _, op := range ops {
		if op.Name != "evidence" {
			continue
		}
		for _, out := range []string{".", "./", "foo/..", "new/bundle"} {
			t.Run(out, func(t *testing.T) {
				t.Chdir(t.TempDir())
				const unrelated = "leave this file alone"
				if err := os.WriteFile("keep.txt", []byte(unrelated), 0o600); err != nil {
					t.Fatal(err)
				}
				env := &client.Env{Gateway: server.URL, Token: h.agent, Stdout: io.Discard, Stderr: io.Discard}
				if err := op.Run(env, map[string]string{"lease": h.lease, "out": out}); err != nil {
					t.Fatal(err)
				}
				artifact := filepath.Join(out, "files", put.FileID, "note.txt")
				if got, err := os.ReadFile(artifact); err != nil || !bytes.Equal(got, content) {
					t.Fatalf("artifact=%q read=%v", got, err)
				}
				manifest := filepath.Join(out, "evidence.json")
				if got, err := os.ReadFile(manifest); err != nil || !bytes.Contains(got, []byte(put.SHA256)) {
					t.Fatalf("producer file digest %q missing from manifest (read=%v)", put.SHA256, err)
				}
				if got, err := os.ReadFile("keep.txt"); err != nil || string(got) != unrelated {
					t.Fatalf("unrelated file=%q read=%v", got, err)
				}
			})
		}
		return
	}
	t.Fatal("evidence operation is not registered")
}

func TestOpenRejectsCallTimeoutAboveMaximum(t *testing.T) {
	tooLong := int(proto.MaxCallTimeout/time.Second) + 1
	for _, value := range []string{fmt.Sprint(tooLong), "not-an-integer"} {
		t.Run(value, func(t *testing.T) {
			t.Setenv("ARU_CALL_TIMEOUT", value)
			_, err := Open(t.TempDir(), nil)
			if !proto.Is(err, proto.BAD_REQUEST) {
				t.Fatalf("ARU_CALL_TIMEOUT=%s: want BAD_REQUEST startup failure, got %v", value, err)
			}
		})
	}
}

func TestTokenNotStoredPlaintext(t *testing.T) {
	dir := t.TempDir()
	admin, err := Init(dir)
	if err != nil {
		t.Fatal(err)
	}
	if admin == "" {
		t.Fatal("empty admin token")
	}
	db := filepath.Join(dir, "aru.db")
	raw, err := os.ReadFile(db)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(raw, []byte(admin)) {
		t.Fatal("plaintext admin token present in sqlite file")
	}
	wal := filepath.Join(dir, "aru.db-wal")
	if b, err := os.ReadFile(wal); err == nil {
		if bytes.Contains(b, []byte(admin)) {
			t.Fatal("plaintext admin token present in wal")
		}
	}
}

func TestAcquireNotBlockedByPeerWrite(t *testing.T) {
	h := startGateway(t)
	h.addDevice(t, "a")
	h.addDevice(t, "b")
	// 离线设备拒绝租约（DEVICE_UNAVAILABLE），本测试关注的是写阻塞，
	// 故把两台设备置为在线。
	for _, name := range []string{"a", "b"} {
		if err := h.g.setDeviceStatus(name, proto.DeviceOnline, "1", "boot_test"); err != nil {
			t.Fatal(err)
		}
		h.declareResources(t, name, "echo")
	}
	ag := h.createAgent(t, "a:echo", "b:echo")
	en, bl := make(chan struct{}, 1), make(chan struct{})
	h.g.mu.Lock()
	h.g.conns["a"] = &wsSession{device: "a", writeEntered: en, blockWrite: bl}
	h.g.mu.Unlock()
	done := make(chan struct{})
	go func() {
		acquireBody(t, h, ag, map[string]any{"holder": "t", "device": "a", "resource": "echo"}, 200)
		close(done)
	}()
	select {
	case <-en:
	case <-time.After(10 * time.Second):
		t.Fatal("stall")
	}
	if raw := acquireBody(t, h, ag, map[string]any{"holder": "t", "device": "b", "resource": "echo"}, 200); !bytes.Contains(raw, []byte("lease_id")) {
		t.Fatal(string(raw))
	}
	close(bl)
	<-done
}

func TestAgentResourceWhitelist(t *testing.T) {
	h := startGateway(t)
	h.addDevice(t, "mac1")
	h.addDevice(t, "mac2")
	create := func(resources string) string {
		t.Helper()
		raw := h.do(t, h.admin, "POST", "/v1/admin/tokens", map[string]string{
			"kind": proto.KindAgent, "user": "u1", "resources": resources,
		}, 200)
		var out struct {
			Token string `json:"token"`
		}
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatal(err)
		}
		return out.Token
	}

	badGrant := h.do(t, h.admin, "POST", "/v1/admin/tokens", map[string]string{
		"kind": proto.KindAgent, "user": "u1", "resources": "mac1:*",
	}, http.StatusBadRequest)
	var badGrantErr proto.Error
	if err := json.Unmarshal(badGrant, &badGrantErr); err != nil {
		t.Fatal(err)
	}
	if badGrantErr.Code != proto.BAD_REQUEST {
		t.Fatalf("wildcard grant want BAD_REQUEST, got %s body=%s", badGrantErr.Code, badGrant)
	}

	allowed := create("mac1:echo")
	// 离线设备拒绝租约，本测试只关心白名单，故把 mac1 置为在线。
	if err := h.g.setDeviceStatus("mac1", proto.DeviceOnline, "1", "boot_test"); err != nil {
		t.Fatal(err)
	}
	h.declareResources(t, "mac1", "echo")
	acquireBody(t, h, allowed, map[string]any{"holder": "t", "device": "mac1", "resource": "echo"}, 200)
	denied := acquireBody(t, h, allowed, map[string]any{"holder": "t", "device": "mac2", "resource": "echo"}, http.StatusUnauthorized)
	var deniedErr proto.Error
	if err := json.Unmarshal(denied, &deniedErr); err != nil {
		t.Fatal(err)
	}
	if deniedErr.Code != proto.UNAUTHORIZED {
		t.Fatalf("want UNAUTHORIZED, got %s body=%s", deniedErr.Code, denied)
	}
	var leases int
	if err := h.g.db.QueryRow(`SELECT COUNT(1) FROM leases`).Scan(&leases); err != nil {
		t.Fatal(err)
	}
	if leases != 1 {
		t.Fatalf("outside-whitelist request created a lease: count=%d", leases)
	}

	empty := create("")
	emptyDenied := acquireBody(t, h, empty, map[string]any{"holder": "t", "device": "mac1", "resource": "echo"}, http.StatusUnauthorized)
	if err := json.Unmarshal(emptyDenied, &deniedErr); err != nil {
		t.Fatal(err)
	}
	if deniedErr.Code != proto.UNAUTHORIZED {
		t.Fatalf("empty whitelist want UNAUTHORIZED, got %s body=%s", deniedErr.Code, emptyDenied)
	}
	if err := h.g.db.QueryRow(`SELECT COUNT(1) FROM leases`).Scan(&leases); err != nil {
		t.Fatal(err)
	}
	if leases != 1 {
		t.Fatalf("empty-whitelist request created a lease: count=%d", leases)
	}

	h.addDevice(t, "mac-studio")
	if err := h.g.setDeviceStatus("mac-studio", proto.DeviceOnline, "1", "boot_test"); err != nil {
		t.Fatal(err)
	}
	cuaTok := create("mac-studio:desktop:cua")
	h.declareResources(t, "mac-studio", "desktop:cua")
	acquireBody(t, h, cuaTok, map[string]any{"holder": "t", "device": "mac-studio", "resource": "desktop:cua"}, 200)
	desktopToken := create("mac-studio:desktop:agent-desktop")
	deniedCua := acquireBody(t, h, desktopToken, map[string]any{"holder": "t", "device": "mac-studio", "resource": "desktop:cua"}, http.StatusUnauthorized)
	if err := json.Unmarshal(deniedCua, &deniedErr); err != nil {
		t.Fatal(err)
	}
	if deniedErr.Code != proto.UNAUTHORIZED {
		t.Fatalf("token without desktop:cua want UNAUTHORIZED, got %s body=%s", deniedErr.Code, deniedCua)
	}

	listed := h.do(t, h.admin, "GET", "/v1/admin/tokens", nil, 200)
	if !bytes.Contains(listed, []byte(`"resources":["mac1:echo"]`)) || bytes.Contains(listed, []byte(`"hash"`)) || bytes.Contains(listed, []byte(allowed)) {
		t.Fatalf("token list must show whitelist but not token or hash: %s", listed)
	}
}

func TestParseResourceGrantsTwoColons(t *testing.T) {
	got, err := parseResourceGrants("mac-studio:desktop:cua,mac-studio:desktop:agent-desktop")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("grants=%+v", got)
	}
	if got[0].device != "mac-studio" || got[0].resource != "desktop:agent-desktop" {
		t.Fatalf("first=%+v", got[0])
	}
	if got[1].device != "mac-studio" || got[1].resource != "desktop:cua" {
		t.Fatalf("second=%+v", got[1])
	}
	browser, err := parseResourceGrants("mac1:browser:webbridge:work#2,mac1:browser:ego:work")
	if err != nil {
		t.Fatal(err)
	}
	if len(browser) != 2 || browser[0].resource != "browser:ego:work" || browser[1].resource != "browser:webbridge:work#2" {
		t.Fatalf("browser grants=%+v", browser)
	}
}

// TestSQLiteDSN 断言连接串的关键性质：pragma 全部内联、路径中的空格与
// Windows 盘符安全（路径含空格仍能打开由 TestOpenDatabasePathWithSpaces
// 端到端验证）。
func TestSQLiteDSN(t *testing.T) {
	dsn := sqliteDSN(filepath.Join("/tmp", "my data dir", "aru.db"))
	for _, want := range []string{
		"_pragma=busy_timeout(5000)",
		"_pragma=journal_mode(WAL)",
		"_pragma=foreign_keys(ON)",
		"_txlock=immediate",
	} {
		if !strings.Contains(dsn, want) {
			t.Fatalf("dsn missing %s: %s", want, dsn)
		}
	}
	if strings.Contains(dsn, " ") {
		t.Fatalf("dsn must escape spaces: %s", dsn)
	}
	// Windows 盘符路径：反斜杠转正斜杠、盘符不落进 authority（file:///C:/...）
	win := sqliteDSN(`C:\data dir\aru.db`)
	if !strings.HasPrefix(win, "file:///C:/data%20dir/aru.db?") {
		t.Fatalf("windows path mangled: %s", win)
	}
	// 相对路径锚定到进程 cwd，不得把首段当成 URI host
	rel := sqliteDSN(filepath.Join("rel", "dir", "aru.db"))
	u, err := url.Parse(rel)
	if err != nil {
		t.Fatal(err)
	}
	if u.Host != "" || !strings.HasPrefix(u.Path, "/") {
		t.Fatalf("relative path must not become URI host: %s", rel)
	}
}

// TestSQLitePragmasOnEveryConnection 同时取 4 条连接（取出不还，池被迫新建），
// 逐条断言 busy_timeout 与 journal_mode——修复 PR #8 的 SQLITE_BUSY：
// pragma 放连接串后每条新连接都生效，不再只作用于 Open 后的第一条。
func TestSQLitePragmasOnEveryConnection(t *testing.T) {
	dir := t.TempDir()
	g, err := Open(filepath.Join(dir, "db"), lease.SystemClock{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = g.Close() })
	ctx := context.Background()
	var conns []*sql.Conn
	t.Cleanup(func() {
		for _, c := range conns {
			_ = c.Close()
		}
	})
	for i := 0; i < 4; i++ {
		conn, err := g.db.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		conns = append(conns, conn)
		// TEMP 表按连接隔离：同名表创建成功说明这是一条互不相同的新连接
		if _, err := conn.ExecContext(ctx, fmt.Sprintf(`CREATE TEMP TABLE probe_%d (x)`, i)); err != nil {
			t.Fatalf("conn %d is not a distinct connection: %v", i, err)
		}
		var timeout string
		if err := conn.QueryRowContext(ctx, `PRAGMA busy_timeout`).Scan(&timeout); err != nil {
			t.Fatal(err)
		}
		if timeout != "5000" {
			t.Fatalf("conn %d busy_timeout=%s want 5000", i, timeout)
		}
		var mode string
		if err := conn.QueryRowContext(ctx, `PRAGMA journal_mode`).Scan(&mode); err != nil {
			t.Fatal(err)
		}
		if mode != "wal" {
			t.Fatalf("conn %d journal_mode=%s want wal", i, mode)
		}
	}
}

// TestConcurrentLeaseAcquireNo500 经真实 HTTP 入口并发申请和归还租约：
// 写并发与迁移/清扫连接竞争时不得出现 500（修复前的 SQLITE_BUSY 根因）。
// 409 BUSY 是资源互斥的正常业务结果，不算失败。
func TestConcurrentLeaseAcquireNo500(t *testing.T) {
	h := startGateway(t)
	agent := h.createAgent(t, "mac1:echo")
	h.addDevice(t, "mac1")
	const workers = 16
	const rounds = 6
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			client := &http.Client{Timeout: 10 * time.Second}
			for r := 0; r < rounds; r++ {
				// #494：并发 worker 也走客户端前置句柄（同体 worker 内唯一）。
				id, secret, err := proto.NewLeaseHandle()
				if err != nil {
					t.Error(err)
					return
				}
				body := map[string]any{"device": "mac1", "resource": "echo", "holder": "t",
					"lease_id": id, "holder_key_hash": proto.HashLeaseSecret(secret)}
				b, _ := json.Marshal(body)
				req, err := http.NewRequest(http.MethodPost, h.url+"/v1/leases", bytes.NewReader(b))
				if err != nil {
					t.Error(err)
					return
				}
				req.Header.Set("Authorization", "Bearer "+agent)
				req.Header.Set("Content-Type", "application/json")
				resp, err := client.Do(req)
				if err != nil {
					t.Errorf("worker %d round %d: %v", w, r, err)
					return
				}
				raw, _ := io.ReadAll(resp.Body)
				resp.Body.Close()
				if resp.StatusCode == http.StatusInternalServerError {
					t.Errorf("worker %d round %d: acquire got 500: %s", w, r, raw)
					return
				}
				if resp.StatusCode != http.StatusOK {
					continue // BUSY：互斥的正常结果
				}
				var lo struct {
					Lease string `json:"lease"`
				}
				if err := json.Unmarshal(raw, &lo); err != nil {
					t.Errorf("worker %d: bad lease body: %s", w, raw)
					return
				}
				rb, _ := json.Marshal(map[string]string{"lease_id": lo.Lease})
				req2, err := http.NewRequest(http.MethodPost, h.url+"/v1/leases/release", bytes.NewReader(rb))
				if err != nil {
					t.Error(err)
					return
				}
				req2.Header.Set("Authorization", "Bearer "+agent)
				req2.Header.Set("Content-Type", "application/json")
				resp2, err := client.Do(req2)
				if err != nil {
					t.Errorf("worker %d round %d release: %v", w, r, err)
					return
				}
				raw2, _ := io.ReadAll(resp2.Body)
				resp2.Body.Close()
				if resp2.StatusCode >= 500 {
					t.Errorf("worker %d round %d: release got %d: %s", w, r, resp2.StatusCode, raw2)
					return
				}
			}
		}(w)
	}
	wg.Wait()
}

// TestOpenDatabasePathWithSpaces 数据目录含空格时必须照常打开可用。
func TestOpenDatabasePathWithSpaces(t *testing.T) {
	dir := t.TempDir()
	dbDir := filepath.Join(dir, "aru data dir with spaces")
	g, err := Open(dbDir, lease.SystemClock{})
	if err != nil {
		t.Fatalf("open with spaces: %v", err)
	}
	if _, err := g.db.Exec(`CREATE TABLE IF NOT EXISTS spaces_probe (x)`); err != nil {
		t.Fatalf("use database with spaces: %v", err)
	}
	if err := g.Close(); err != nil {
		t.Fatal(err)
	}
	// 完整初始化流程也必须在同一路径上工作
	if _, err := Init(dbDir); err != nil {
		t.Fatalf("init with spaces: %v", err)
	}
}
