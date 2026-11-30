package node

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zlxlabs/agent-remote-use/gateway"
	"github.com/zlxlabs/agent-remote-use/internal/tlspin"
	"github.com/zlxlabs/agent-remote-use/proto"
)

type joinLimitClock struct{ minute atomic.Int64 }

func (c *joinLimitClock) Now() time.Time { return time.Unix(1800000000+60*c.minute.Load(), 0) }

func TestJoinRateLimitedCollectResumesSameInvitation(t *testing.T) {
	dir := t.TempDir()
	admin, err := gateway.Init(dir)
	if err != nil {
		t.Fatal(err)
	}
	clock := &joinLimitClock{}
	g, err := gateway.Open(dir, clock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = g.Close() })
	handler := g.Handler()
	adminRequest := func(method, path string, payload any, out any) {
		t.Helper()
		b, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		r := httptest.NewRequest(method, path, bytes.NewReader(b))
		r.Header.Set("Authorization", "Bearer "+admin)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), out) != nil {
			t.Fatalf("admin %s %s: status=%d", method, path, w.Code)
		}
	}
	var agent, invite map[string]string
	adminRequest("POST", "/v1/admin/tokens", map[string]string{"kind": "agent", "user": "tester"}, &agent)
	var invitation struct {
		ID     string `json:"pairing_id"`
		Secret string `json:"secret"`
	}
	adminRequest("POST", "/v1/admin/pairings", map[string]string{"grant_token_id": agent["id"]}, &invitation)

	const redeem, collect = "/v1/pair/redeem", "/v1/pair/collect"
	hits := newHitCounter()
	addr, pin := newTLSServer(t, func(w http.ResponseWriter, r *http.Request) {
		original := r.Body
		var raw bytes.Buffer
		r.Body = struct {
			io.Reader
			io.Closer
		}{io.TeeReader(original, &raw), original}
		handler.ServeHTTP(w, r)
		r.Body = io.NopCloser(&raw)
		hits.record(r)
	})
	hc, err := tlspin.PinnedHTTPClient(addr, pin, time.Second*10)
	if err != nil {
		t.Fatal(err)
	}
	// 60 次同 IP、同窗口：为第一次 join 的真实 redeem 留一个名额，collect 会收到 429。
	for i := 0; i < 59; i++ {
		if _, err := postPairJSON(hc, addr, collect, map[string]string{"pairing_id": "missing", "session_key": "k"}); !proto.Is(err, proto.PAIRING_REJECTED) {
			t.Fatalf("fill quota at %d: %v", i, err)
		}
	}
	opts := JoinOptions{
		Addrs: []string{addr}, Pin: pin, PairingID: invitation.ID, Secret: invitation.Secret,
		DeviceName: "limited", Platform: "linux", Offered: []string{"echo"}, DataDir: t.TempDir(), NoService: true,
		SelfCheckDeps: &joinSelfCheckDeps{goos: "linux", goarch: "amd64"},
	}
	if result, err := Join(opts); result != nil || !proto.Is(err, "PAIRING_RATE_LIMITED") {
		t.Fatalf("first join: result=%v err=%v", result, err)
	}
	if hits.count(redeem) != 1 || hits.count(collect) != 60 {
		t.Fatal("rate-limited join must stop without retrying")
	}
	if _, err := os.Stat(filepath.Join(opts.DataDir, NodeConfigFilename)); !os.IsNotExist(err) {
		t.Fatalf("join published node config while limited: %v", err)
	}
	var listed struct {
		Pairings []map[string]any `json:"pairings"`
	}
	adminRequest("GET", "/v1/admin/pairings", nil, &listed)
	if len(listed.Pairings) != 1 || listed.Pairings[0]["pairing_id"] != invitation.ID || listed.Pairings[0]["state"] != "pending" {
		t.Fatalf("limited collect did not preserve pending invitation: %+v", listed)
	}
	adminRequest("POST", "/v1/admin/pairings/approve", map[string]any{"pairing_id": invitation.ID, "resources": []string{"echo"}}, &invite)

	clock.minute.Add(1)
	result, err := Join(opts) // 没注入 SessionKey，必须恢复首轮真实 redeem 的随机密钥。
	if err != nil || result == nil || result.Device != "limited" || hits.count(redeem) != 1 || hits.count(collect) != 61 {
		t.Fatalf("explicit resume: result=%v err=%v redeem=%d collect=%d", result, err, hits.count(redeem), hits.count(collect))
	}
	var redeemed, collected map[string]any
	if json.Unmarshal(hits.body(redeem, 0), &redeemed) != nil || json.Unmarshal(hits.body(collect, 60), &collected) != nil ||
		redeemed["session_key"] == "" || redeemed["session_key"] == nil || collected["session_key"] != redeemed["session_key"] || collected["pairing_id"] != invitation.ID {
		t.Fatal("resumed TLS collect did not send the original redeem session key and invitation ID")
	}
}
