package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"log"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/zlxlabs/agent-remote-use/proto"
)

// 卡 #215：租约持有凭证（句柄 + 持有者标签）。同一令牌下只有出示句柄的
// 调用方能操作租约；被拒方从 BUSY 与 /v1/status 看到持有者标签与到期时间；
// secret 只出现在 acquire 响应。

func acquireWithHolder(t *testing.T, h *harness, token string, body map[string]any) (string, []byte) {
	t.Helper()
	if _, ok := body["holder"]; !ok {
		body["holder"] = "A"
	}
	raw := acquireBody(t, h, token, body, http.StatusOK)
	var out struct {
		Lease string `json:"lease"`
	}
	if err := json.Unmarshal(raw, &out); err != nil || out.Lease == "" {
		t.Fatalf("acquire response missing lease handle: %s", raw)
	}
	return out.Lease, raw
}

// lease-handle-required：同一令牌下的第二个调用方对别人的租约做持有者操作，
// 只给裸租约号时全部 UNAUTHORIZED；出示句柄后同样的操作全部成功。
// 改坏 lease_handle.go 的句柄校验或任一入口的接线会红。
func TestLeaseHandleRequiredOnHolderOps(t *testing.T) {
	h := startGateway(t)
	setOnline(t, h, "mac1")
	h.declareResources(t, "mac1", "echo")
	startNode(t, h, "mac1")
	waitStatus(t, h, h.admin, "mac1", proto.DeviceOnline)
	token := h.createAgent(t, "mac1:echo")

	handle, _ := acquireWithHolder(t, h, token, map[string]any{"device": "mac1", "resource": "echo"})
	bareID := leaseRawID(handle)

	// 同一令牌 = 同一 Agent 身份；只拿公开的裸租约号必须被拒（表驱动逐入口）。
	bareCases := []struct {
		name string
		call func(leaseRef string) []byte
	}{
		{"call", func(leaseRef string) []byte {
			return h.do(t, token, "POST", "/v1/calls", map[string]any{
				"call_id": "c_bare", "lease_id": leaseRef, "resource": "echo", "tool": "echo",
				"params": json.RawMessage(`{}`),
			}, http.StatusUnauthorized)
		}},
		{"renew", func(leaseRef string) []byte {
			return h.do(t, token, "POST", "/v1/leases/renew", map[string]any{"lease_id": leaseRef}, http.StatusUnauthorized)
		}},
		{"extend", func(leaseRef string) []byte {
			return h.do(t, token, "POST", "/v1/leases/extend", map[string]any{"lease_id": leaseRef, "ttl_seconds": 60}, http.StatusUnauthorized)
		}},
		{"release", func(leaseRef string) []byte {
			return h.do(t, token, "POST", "/v1/leases/release", map[string]any{"lease_id": leaseRef}, http.StatusUnauthorized)
		}},
		{"file upload", func(leaseRef string) []byte {
			return h.do(t, token, "POST", "/v1/files?lease="+leaseRef+"&name=x.txt", strings.NewReader("x"), http.StatusUnauthorized)
		}},
		{"lease get", func(leaseRef string) []byte {
			return h.do(t, token, "GET", "/v1/leases/"+leaseRef, nil, http.StatusUnauthorized)
		}},
	}
	for _, tc := range bareCases {
		t.Run("bare/"+tc.name, func(t *testing.T) {
			raw := tc.call(bareID)
			if code := errCode(t, raw); code != proto.UNAUTHORIZED || !strings.Contains(string(raw), errLeaseHandleMsg) {
				t.Fatalf("bare lease ref want %s %s got (%s)", proto.UNAUTHORIZED, errLeaseHandleMsg, raw)
			}
		})
	}
	// 取消调用：先发起一次真实调用再取消（无句柄取消被拒）。
	h.do(t, token, "POST", "/v1/calls", map[string]any{
		"call_id": "c_cancel_h", "lease_id": handle, "resource": "echo", "tool": "echo",
		"params": json.RawMessage(`{}`),
	}, http.StatusOK)
	raw := h.do(t, token, "POST", "/v1/calls/c_cancel_h/cancel", map[string]any{"lease": bareID}, http.StatusUnauthorized)
	if code := errCode(t, raw); code != proto.UNAUTHORIZED {
		t.Fatalf("bare cancel want UNAUTHORIZED got (%s)", raw)
	}

	// 出示句柄后同样的操作全部成功。
	t.Run("handle/call", func(t *testing.T) {
		h.do(t, token, "POST", "/v1/calls", map[string]any{
			"call_id": "c_ok", "lease_id": handle, "resource": "echo", "tool": "echo",
			"params": json.RawMessage(`{}`),
		}, http.StatusOK)
	})
	t.Run("handle/renew", func(t *testing.T) {
		h.do(t, token, "POST", "/v1/leases/renew", map[string]any{"lease_id": handle}, http.StatusOK)
	})
	t.Run("handle/extend", func(t *testing.T) {
		h.do(t, token, "POST", "/v1/leases/extend", map[string]any{"lease_id": handle, "ttl_seconds": 600}, http.StatusOK)
	})
	t.Run("handle/file upload+download", func(t *testing.T) {
		put := h.do(t, token, "POST", "/v1/files?lease="+handle+"&name=x.txt", strings.NewReader("x"), http.StatusOK)
		var f struct {
			FileID string `json:"file_id"`
		}
		if err := json.Unmarshal(put, &f); err != nil || f.FileID == "" {
			t.Fatalf("file put: %s", put)
		}
		h.do(t, token, "GET", "/v1/files/"+f.FileID+"?lease="+handle, nil, http.StatusOK)
	})
	t.Run("handle/lease get", func(t *testing.T) {
		h.do(t, token, "GET", "/v1/leases/"+handle, nil, http.StatusOK)
	})
	t.Run("handle/cancel", func(t *testing.T) {
		h.do(t, token, "POST", "/v1/calls/c_cancel_h/cancel", map[string]any{"lease": handle}, http.StatusOK)
	})
	t.Run("handle/release", func(t *testing.T) {
		h.do(t, token, "POST", "/v1/leases/release", map[string]any{"lease_id": handle}, http.StatusOK)
	})
}

// busy-holder-status：被拒方申请同一资源收到 BUSY，消息含 holder 标签与
// RFC3339 到期时间；/v1/status 被持有行对所有可见令牌带 holder_label。
// 改坏 BUSY 消息拼装或 status 投影会红。
func TestLeaseBusyShowsHolderAndExpires(t *testing.T) {
	h := startGateway(t)
	h.addDevice(t, "mac1")
	setOnline(t, h, "mac1")
	h.declareResources(t, "mac1", "echo")
	holder := h.createAgent(t, "mac1:echo")
	other := h.createAgent(t, "mac1:echo")

	handle, _ := acquireWithHolder(t, h, holder, map[string]any{"device": "mac1", "resource": "echo"})

	statusRaw := h.do(t, other, "GET", "/v1/status", nil, http.StatusOK)
	var status struct {
		Devices []struct {
			Resources []map[string]any `json:"resources"`
		} `json:"devices"`
	}
	if err := json.Unmarshal(statusRaw, &status); err != nil {
		t.Fatal(err)
	}
	var expiresAt int64
	for _, d := range status.Devices {
		for _, r := range d.Resources {
			if r["resource"] == "echo" && r["state"] == statusStateHeld {
				if label, ok := r["holder_label"].(string); !ok || label != "A" {
					t.Fatalf("status held row holder_label=%v want A: %s", r["holder_label"], statusRaw)
				}
				if v, ok := r["expires_at"].(float64); ok {
					expiresAt = int64(v)
				}
			}
		}
	}
	if expiresAt == 0 {
		t.Fatalf("status held row missing expires_at: %s", statusRaw)
	}

	raw := acquireBody(t, h, other, map[string]any{"device": "mac1", "resource": "echo"}, http.StatusConflict)
	want := "held by lease " + leaseRawID(handle) + " (holder=A, expires_at="
	if !strings.Contains(string(raw), want) {
		t.Fatalf("BUSY message=%s want containing %q", raw, want)
	}
	if !strings.Contains(string(raw), "holder=A") {
		t.Fatalf("BUSY message missing holder=A: %s", raw)
	}
	// secret 不得出现在 BUSY 与 status。
	secret := handle[strings.Index(handle, ".")+1:]
	if strings.Contains(string(raw), secret) || strings.Contains(string(statusRaw), secret) {
		t.Fatalf("secret leaked in BUSY/status")
	}
}

// acquire-holder-validation：holder 缺失或含控制字符/非 ASCII 返回
// BAD_REQUEST holder required；1–64 个可打印字符合法。
func TestLeaseAcquireHolderValidation(t *testing.T) {
	h := startGateway(t)
	h.addDevice(t, "mac1")
	setOnline(t, h, "mac1")
	h.declareResources(t, "mac1", "echo")
	token := h.createAgent(t, "mac1:echo")

	for name, holder := range map[string]any{
		"missing":   nil,
		"empty":     "",
		"too long":  strings.Repeat("a", 65),
		"tab":       "a\tb",
		"non-ascii": "中文",
	} {
		t.Run(name, func(t *testing.T) {
			body := map[string]any{"device": "mac1", "resource": "echo"}
			if holder != nil {
				body["holder"] = holder
			}
			raw := h.do(t, token, "POST", "/v1/leases", body, http.StatusBadRequest)
			if code := errCode(t, raw); code != proto.BAD_REQUEST || !strings.Contains(string(raw), "holder required") {
				t.Fatalf("holder=%v want BAD_REQUEST holder required got (%s)", holder, raw)
			}
		})
	}
	acquireWithHolder(t, h, token, map[string]any{"device": "mac1", "resource": "echo", "holder": "a"})
	if !validHolderLabel(strings.Repeat("a", 64)) {
		t.Fatalf("64 printable chars must be a valid holder label")
	}
}

// secret-not-leaked：secret 只出现在 acquire 响应。网关日志、status、BUSY
// 响应体、发给节点的 lease_update 与 call 帧、calls 表与 leases 表都不含
// secret。改坏任一投影路径会红。
func TestLeaseSecretNotLeaked(t *testing.T) {
	h := startGateway(t)
	token := h.createAgent(t, "mac1:echo")
	h.addDevice(t, "mac1")
	h.declareResources(t, "mac1", "echo")
	client := captureWSClient(t, h, "mac1")
	setOnline(t, h, "mac1")

	logBuf := &bytes.Buffer{}
	prev := log.Writer()
	log.SetOutput(logBuf)
	defer log.SetOutput(prev)

	handle, acquireRaw := acquireWithHolder(t, h, token, map[string]any{"device": "mac1", "resource": "echo"})
	secret := handle[strings.Index(handle, ".")+1:]
	if secret == "" {
		t.Fatalf("no secret in handle %s", handle)
	}

	h.do(t, token, "POST", "/v1/calls", map[string]any{
		"call_id": "c_secret", "lease_id": handle, "resource": "echo", "tool": "echo",
		"params": json.RawMessage(`{"message":"hello"}`), "wait": false,
	}, http.StatusOK)

	// 收集发给节点的帧（lease_update 与 call）：读够 call 帧或超时为止。
	var frames []byte
	deadline := time.Now().Add(3 * time.Second)
	gotCall := false
	for time.Now().Before(deadline) && !gotCall {
		ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
		typ, payload, err := client.Read(ctx)
		cancel()
		if err != nil {
			continue
		}
		if typ == websocket.MessageText {
			frames = append(frames, payload...)
			if strings.Contains(string(payload), `"call"`) {
				gotCall = true
			}
		}
	}
	if !gotCall {
		t.Fatalf("no call frame observed from node connection")
	}

	busy := acquireBody(t, h, token, map[string]any{"device": "mac1", "resource": "echo"}, http.StatusConflict)
	status := h.do(t, token, "GET", "/v1/status", nil, http.StatusOK)

	// 恢复全局 writer 停写后再读 logBuf：上一测试泄漏的 node goroutine 可能
	// 仍在写全局 log（SetOutput 指向同一 buffer），边写边读是数据竞态；
	// busy/status 同步请求的日志已随响应完成落盘。
	log.SetOutput(prev)

	for name, body := range map[string][]byte{
		"busy response":   busy,
		"status response": status,
		"gateway logs":    logBuf.Bytes(),
		"node frames":     frames,
	} {
		if bytes.Contains(body, []byte(secret)) {
			t.Fatalf("secret leaked in %s: %s", name, body)
		}
	}
	var n int
	if err := h.g.db.QueryRow(`SELECT COUNT(1) FROM calls WHERE params LIKE '%' || ? || '%'`, secret).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("secret leaked into calls params, rows=%d", n)
	}
	if err := h.g.db.QueryRow(`SELECT COUNT(1) FROM leases WHERE holder_key_hash LIKE '%' || ? || '%'`, secret).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("secret stored in holder_key_hash, rows=%d", n)
	}
	// acquire 响应必须带 secret（正向断言，防恒真）。
	if !strings.Contains(string(acquireRaw), secret) {
		t.Fatalf("acquire response must carry the handle secret: %s", acquireRaw)
	}
}

// legacy-lease-rejected：直接写库构造 holder_key_hash 为 NULL 的旧租约，
// 持有者操作一律拒绝（正确形状的句柄也被拒）；admin lease revoke
// （裸租约号）仍可回收。改坏 NULL 哈希拒绝分支或 admin 回收接线会红。
func TestLegacyLeaseWithoutHashRejected(t *testing.T) {
	h := startGateway(t)
	h.addDevice(t, "mac1")
	setOnline(t, h, "mac1")
	h.declareResources(t, "mac1", "echo")
	token := h.createAgent(t, "mac1:echo")
	now := h.g.clock.Now().Unix()
	holderTokenID := func() string { id, _ := h.g.lookupToken(token); return id.tokenID }()
	if _, err := h.g.db.Exec(
		`INSERT INTO leases(id, device, holder_token_id, ttl_seconds, created_at, expires_at) VALUES ('l_legacy', 'mac1', ?, 900, ?, ?)`,
		holderTokenID, now, now+900,
	); err != nil {
		t.Fatal(err)
	}
	if _, err := h.g.db.Exec(`INSERT INTO lease_resources(lease_id, device, resource, released_at) VALUES ('l_legacy', 'mac1', 'echo', NULL)`); err != nil {
		t.Fatal(err)
	}

	for name, fn := range map[string]func(){
		"call": func() {
			h.do(t, token, "POST", "/v1/calls", map[string]any{
				"call_id": "c_legacy", "lease_id": "l_legacy.any", "resource": "echo", "tool": "echo",
				"params": json.RawMessage(`{}`),
			}, http.StatusUnauthorized)
		},
		"renew": func() {
			h.do(t, token, "POST", "/v1/leases/renew", map[string]any{"lease_id": "l_legacy.any"}, http.StatusUnauthorized)
		},
		"release": func() {
			h.do(t, token, "POST", "/v1/leases/release", map[string]any{"lease_id": "l_legacy.any"}, http.StatusUnauthorized)
		},
	} {
		t.Run(name, func(t *testing.T) { fn() })
	}

	// admin revoke 仍按裸租约号回收它。
	h.do(t, h.admin, "POST", "/v1/admin/leases/revoke", map[string]string{"lease_id": "l_legacy"}, http.StatusOK)
	var pending any
	if err := h.g.db.QueryRow(`SELECT reclaim_pending_at FROM leases WHERE id = 'l_legacy'`).Scan(&pending); err != nil {
		t.Fatal(err)
	}
	if pending == nil {
		t.Fatalf("admin revoke must mark legacy lease reclaim_pending")
	}
}
