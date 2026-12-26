package client

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"github.com/zlxlabs/agent-remote-use/gateway"
	"github.com/zlxlabs/agent-remote-use/lease"
	"github.com/zlxlabs/agent-remote-use/proto"
)

// statusFixture 记录测试网关实际产出的 /v1/status 原始响应与造数锚点。
// 响应形状不手写：设备与资源行全部经 gateway handleStatus 渲染。
type statusFixture struct {
	AdminToken string
	Raw        []byte
	ExpiresAt  int64 // l-fix-1 的 expires_at（Unix 秒）
}

// startStatusFixtureGateway 起一个真网关并造出 /v1/status 的四种真实行形状：
// held（活跃租约，admin 可见 holder/expires）、available（就绪帧行）、
// quarantined（隔离行）、无资源设备；另含一条 JOIN 不出用户名的租约，
// 覆盖 holder 回退到 token id 的形状。数据只经 gateway.Init 迁移后的库写
// （先例：gateway 测试同法直写 resource_states/leases）。
func startStatusFixtureGateway(t *testing.T) (string, *statusFixture) {
	t.Helper()
	dir := t.TempDir()
	admin, err := gateway.Init(dir)
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", "file:"+filepath.Join(dir, "aru.db")+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	now := time.Now().Unix()
	expires := now + 240
	for _, d := range []struct{ name, status string }{
		{"mac1", proto.DeviceOnline},
		{"mac2", proto.DeviceVersionMismatch},
		{"mac3", proto.DeviceOffline},
		{"mac4", proto.DeviceOffline},
	} {
		if _, err := db.Exec(`INSERT INTO devices(name, node_token_id, status, created_at) VALUES (?,?,?,?)`,
			d.name, "tok-"+d.name, d.status, now); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Exec(`INSERT INTO tokens(id, kind, hash, user_id, created_at) VALUES ('tok-agent','agent','hash-agent','alice',?)`, now); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO resource_states(device, resource, state, updated_at) VALUES ('mac1','screen','available',?)`, now); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO resource_states(device, resource, state, reason, updated_at)
		VALUES ('mac1','ios-sim','tool_unavailable','agent-device version mismatch',?)`, now); err != nil {
		t.Fatal(err)
	}
	// reason 带 <，让 escapeHTML 语义在逐字节对比中真正受检；l-old 是
	// 触发隔离的历史租约，带 holder_label（#236 隔离行 caused_by_holder 展示）。
	if _, err := db.Exec(`INSERT INTO resource_states(device, resource, state, reason, since, lease_id, detail, updated_at)
		VALUES ('mac2','desktop:agent-desktop','quarantined','lock <held>',?,'l-old','user session active',?)`, now, now); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO leases(id, device, holder_token_id, ttl_seconds, created_at, expires_at, holder_label) VALUES
		('l-old','mac2','tok-agent',300,?,?,'beth-2')`, now-600, now-300); err != nil {
		t.Fatal(err)
	}
	for _, l := range []struct {
		id, device, resource, holder string
		expires                      int64
	}{
		{"l-fix-1", "mac1", "echo", "tok-agent", expires},
		{"l-bare", "mac3", "gpu", "tok-gone", expires + 60},
	} {
		if _, err := db.Exec(`INSERT INTO leases(id, device, holder_token_id, ttl_seconds, created_at, expires_at) VALUES (?,?,?,?,?,?)`,
			l.id, l.device, l.holder, 300, now, l.expires); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`INSERT INTO lease_resources(lease_id, device, resource, released_at) VALUES (?,?,?,NULL)`,
			l.id, l.device, l.resource); err != nil {
			t.Fatal(err)
		}
	}
	g, err := gateway.Open(dir, lease.SystemClock{})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(g.Handler())
	t.Cleanup(srv.Close)
	t.Cleanup(func() { _ = g.Close() })

	// recoverLeases 在启动时同步把全部 online 设备清成 offline（真实启动
	// 行为，节点重连才恢复）；在首个心跳 tick（heartbeatInterval=5s）前的
	// 安全窗口内把 mac1 恢复 online，让表格锁住该原值的透传。
	if _, err := db.Exec(`UPDATE devices SET status = ? WHERE name = 'mac1'`, proto.DeviceOnline); err != nil {
		t.Fatal(err)
	}

	req, err := http.NewRequest("GET", srv.URL+"/v1/status", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+admin)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /v1/status status=%d", resp.StatusCode)
	}
	raw := make([]byte, 0, 4096)
	buf := make([]byte, 4096)
	for {
		n, err := resp.Body.Read(buf)
		raw = append(raw, buf[:n]...)
		if err != nil {
			break
		}
	}
	var status struct {
		Devices []struct {
			Name      string `json:"name"`
			Resources []struct {
				Resource  string `json:"resource"`
				LeaseID   string `json:"lease_id"`
				ExpiresAt int64  `json:"expires_at"`
			} `json:"resources"`
		} `json:"devices"`
	}
	if err := json.Unmarshal(raw, &status); err != nil {
		t.Fatal(err)
	}
	var fixtureExpires int64
	for _, device := range status.Devices {
		if device.Name != "mac1" {
			continue
		}
		for _, resource := range device.Resources {
			if resource.Resource == "echo" && resource.LeaseID == "l-fix-1" {
				fixtureExpires = resource.ExpiresAt
			}
		}
	}
	if fixtureExpires == 0 {
		t.Fatal("/v1/status missing expires_at for l-fix-1 (mac1/echo)")
	}
	return srv.URL, &statusFixture{AdminToken: admin, Raw: raw, ExpiresAt: fixtureExpires}
}

func TestStatusFixtureRendering(t *testing.T) {
	_, fx := startStatusFixtureGateway(t)
	t.Run("table", func(t *testing.T) { testRenderStatusTable(t, fx) })
	t.Run("watch", func(t *testing.T) { testStatusWatchRedrawsUntilTicksClosed(t, fx) })
}

func testRenderStatusTable(t *testing.T, fx *statusFixture) {
	var decoded map[string]any
	if err := json.Unmarshal(fx.Raw, &decoded); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if err := renderStatusTable(&buf, decoded, time.Unix(fx.ExpiresAt-240, 0)); err != nil {
		t.Fatal(err)
	}
	lines := make([]string, 0, 8)
	for _, line := range strings.Split(strings.TrimRight(buf.String(), "\n"), "\n") {
		lines = append(lines, strings.TrimRight(line, " "))
	}
	// 列宽由 tabwriter 展开（fixture 内容固定，对齐形式固定）。
	// 隔离行展示触发租约与持有者（#236）：caused by l-old holder=beth-2。
	want := []string{
		"DEVICE  STATUS            RESOURCE               STATE                                                     HOLDER    LEASE",
		"mac1    online            echo                   held                                                      alice     4m0s",
		"                          ios-sim                tool_unavailable (agent-device version mismatch)",
		"                          screen                 available",
		"mac2    version_mismatch  desktop:agent-desktop  quarantined (lock <held>, caused by l-old holder=beth-2)",
		"mac3    offline           gpu                    held                                                      tok-gone  5m0s",
		"mac4    offline",
	}
	if !reflect.DeepEqual(lines, want) {
		t.Fatalf("table mismatch:\n got=%q\nwant=%q", lines, want)
	}
}

func TestRenderStatusTableShowsUnavailableReason(t *testing.T) {
	status := map[string]any{"devices": []any{
		map[string]any{
			"name": "mac1", "status": proto.DevicePermissionMissing,
			"resources": []any{map[string]any{
				"resource": "desktop:agent-desktop", "state": "unavailable", "reason": proto.DevicePermissionMissing,
			}},
		},
	}}
	var buf bytes.Buffer
	if err := renderStatusTable(&buf, status, time.Time{}); err != nil {
		t.Fatal(err)
	}
	if got := buf.String(); !strings.Contains(got, "unavailable (permission_missing)") {
		t.Fatalf("status table=%q, want unavailable state with reason", got)
	}
}

func testStatusWatchRedrawsUntilTicksClosed(t *testing.T, fx *statusFixture) {
	var decoded map[string]any
	if err := json.Unmarshal(fx.Raw, &decoded); err != nil {
		t.Fatal(err)
	}
	ticks := make(chan time.Time, 2)
	ticks <- time.Time{}
	ticks <- time.Time{}
	close(ticks)
	nows := []time.Time{
		time.Unix(fx.ExpiresAt-240, 0),
		time.Unix(fx.ExpiresAt-180, 0),
		time.Unix(fx.ExpiresAt-60, 0),
	}
	renders := 0
	var buf bytes.Buffer
	err := runStatusWatch(&buf, func() (map[string]any, error) {
		return decoded, nil
	}, ticks, func() time.Time {
		at := nows[renders]
		renders++
		return at
	})
	if err != nil {
		t.Fatal(err)
	}
	out := buf.String()
	if n := strings.Count(out, clearScreenANSI); n != 3 {
		t.Fatalf("clear screen count=%d want 3 (one per redraw)", n)
	}
	// 按幅断言租约剩余随注入时钟推进：alice 是 mac1 的 holder，
	// tok-gone 是 mac3 的 holder 回退值。
	want := [][]string{{"4m0s", "5m0s"}, {"3m0s", "4m0s"}, {"1m0s", "2m0s"}}
	frames := strings.Split(out, clearScreenANSI)
	if len(frames) != 4 || frames[0] != "" {
		t.Fatalf("frames=%d want 3 after leading clear screen", len(frames))
	}
	for i, frame := range frames[1:] {
		found := [2]bool{}
		for _, line := range strings.Split(strings.TrimRight(frame, "\n"), "\n") {
			for j, marker := range []string{"alice", "tok-gone"} {
				if strings.Contains(line, marker) {
					found[j] = true
					if got := strings.TrimRight(line, " "); !strings.HasSuffix(got, want[i][j]) {
						t.Fatalf("frame %d line %q want lease remaining %s", i+1, got, want[i][j])
					}
				}
			}
		}
		if !found[0] || !found[1] {
			t.Fatalf("frame %d missing holders: %v", i+1, found)
		}
	}
}
