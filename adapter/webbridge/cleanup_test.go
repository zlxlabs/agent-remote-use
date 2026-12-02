package webbridge

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/zlxlabs/agent-remote-use/proto"
)

// startParkedAdapter 把适配器标成已启动但不拉子进程、不启 monitor：
// evaluate 的传输超时之外没有任何后台路径能写 a.lastError，测试观察到的
// 污染只能来自单次调用路径自身。返回的适配器必须经 t.Cleanup 关闭 server。
func startParkedAdapter(t *testing.T, server *httptest.Server, slots int, client *http.Client) *Adapter {
	t.Helper()
	port := server.Listener.Addr().(*net.TCPAddr).Port
	adapter, err := New(Config{
		DataDir: t.TempDir(),
		Profile: Profile{Name: "work", Port: port, Slots: &slots, Command: "unused", Args: []string{"--addr", "127.0.0.1:{port}"}},
		Client:  client,
	})
	if err != nil {
		t.Fatal(err)
	}
	adapter.mu.Lock()
	adapter.cmd = &exec.Cmd{Process: &os.Process{Pid: os.Getpid()}}
	adapter.port = port
	adapter.exited = make(chan struct{})
	adapter.started, adapter.startedOnce = true, true
	adapter.mu.Unlock()
	return adapter
}

func writeDaemonStatus(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(`{"extension_connected":true,"extension_id":"","extension_version":"","port":10187,"running":true,"skills":[],"tab_id_arg":true,"uptime_seconds":1,"version":"v2.0.32"}`))
}

func decodeDaemonCommand(body []byte) (action, session string, args map[string]json.RawMessage, err error) {
	var request struct {
		Action  string                     `json:"action"`
		Args    map[string]json.RawMessage `json:"args"`
		Session string                     `json:"session"`
	}
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.DisallowUnknownFields()
	if derr := decoder.Decode(&request); derr != nil || request.Action == "" || request.Args == nil || request.Session == "" {
		return "", "", nil, fmt.Errorf("invalid WebBridge command")
	}
	return request.Action, request.Session, request.Args, nil
}

// reliability-465-decouple-call-error-from-daemon-health：单次 /command 传输
// 超时只属于本次调用。evaluate 在 HTTP 层超时后（不等 monitor 探活），同一
// 槽位的 close_session 清理必须真实到达守护进程且载荷正确、清理成功；同
// profile 另一槽位的 Health/Invoke 不受污染。旧实现在 postCommand 写共享
// a.lastError 并在 Invoke 短路：cleanup 请求发不出去、另一槽位全部被拒——
// 恢复任一处改动本测试即红。
func TestPostCommandTransportErrorDoesNotPoisonAdapterHealth(t *testing.T) {
	stall := make(chan struct{})
	type capture struct {
		body string
	}
	closeCaptures := make(chan capture, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/status":
			writeDaemonStatus(w, r)
		case "/command":
			body, _ := io.ReadAll(r.Body)
			_ = r.Body.Close()
			action, _, args, derr := decodeDaemonCommand(body)
			if derr != nil {
				http.Error(w, "invalid WebBridge command", http.StatusBadRequest)
				return
			}
			if action == "evaluate" {
				select {
				case <-stall:
				case <-r.Context().Done():
				}
				return
			}
			if action == "close_session" {
				var leaked string
				if err := json.Unmarshal(args[sessionField], &leaked); err == nil && leaked != "" {
					t.Errorf("close_session args carry a session field: %q", leaked)
				}
				select {
				case closeCaptures <- capture{body: string(body)}:
				case <-r.Context().Done():
				}
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true,"data":{"success":true}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	defer close(stall)
	adapter := startParkedAdapter(t, server, 2, &http.Client{Timeout: 150 * time.Millisecond})
	slots := OpenSlots(adapter)
	slotA, slotB := slots[0], slots[1]
	slotA.LeaseGranted("lease-a")
	slotB.LeaseGranted("lease-b")

	if _, err := slotA.Invoke("evaluate", []byte(`{"session":"lease-a:work#1","code":"return 1"}`)); !proto.Is(err, proto.TOOL_UNAVAILABLE) {
		t.Fatalf("evaluate over a stalled daemon error=%v want TOOL_UNAVAILABLE", err)
	}
	adapter.mu.Lock()
	poisoned := adapter.lastError
	adapter.mu.Unlock()
	if poisoned != nil {
		t.Fatalf("single-call transport error leaked into adapter state: %v", poisoned)
	}

	if err := slotA.CleanupSession("lease-a", slotA.Resource()); err != nil {
		t.Fatalf("cleanup after evaluate transport timeout: %v", err)
	}
	select {
	case got := <-closeCaptures:
		var payload struct {
			Action  string `json:"action"`
			Session string `json:"session"`
		}
		if err := json.Unmarshal([]byte(got.body), &payload); err != nil {
			t.Fatalf("close_session body %q: %v", got.body, err)
		}
		if payload.Action != "close_session" || payload.Session != "lease-a:work#1" {
			t.Fatalf("daemon received action=%q session=%q want close_session lease-a:work#1", payload.Action, payload.Session)
		}
	default:
		t.Fatal("close_session never reached the fake daemon")
	}
	adapter.mu.Lock()
	_, stillHeld := adapter.sessions["lease-a:work#1"]
	adapter.mu.Unlock()
	if stillHeld {
		t.Fatal("confirmed close_session must drop the session record")
	}

	if err := slotB.Health(); err != nil {
		t.Fatalf("slot-b Health polluted by slot-a transport timeout: %v", err)
	}
	if _, err := slotB.Invoke("snapshot", []byte(`{"session":"lease-b:work#2"}`)); err != nil {
		t.Fatalf("slot-b Invoke polluted by slot-a transport timeout: %v", err)
	}
}

// reliability-465-cleanup-honors-reclaim-deadline：CleanupSessionContext 必须
// 把回收截止传到 close_session 的 HTTP 请求上；守护进程挂住时按 ctx 截止
// 返回，不挂满默认 HTTP 超时。旧实现用无 ctx 的 NewRequest，client.Timeout
// 大于断言界时本测试必红。
func TestCleanupSessionContextRespectsDeadline(t *testing.T) {
	stall := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/status":
			writeDaemonStatus(w, r)
		case "/command":
			_, _ = io.Copy(io.Discard, r.Body)
			_ = r.Body.Close()
			select {
			case <-stall:
			case <-r.Context().Done():
			}
			return
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	defer close(stall)
	adapter := startParkedAdapter(t, server, 1, &http.Client{Timeout: 3 * time.Second})
	slot := OpenSlots(adapter)[0]
	slot.LeaseGranted("lease-d")

	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	start := time.Now()
	err := slot.CleanupSessionContext(ctx, "lease-d", slot.Resource())
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("cleanup over a stalled daemon must fail")
	}
	if !proto.Is(err, proto.TOOL_UNAVAILABLE) {
		t.Fatalf("cleanup error=%v want TOOL_UNAVAILABLE", err)
	}
	if elapsed >= 2*time.Second {
		t.Fatalf("cleanup hung %v past the 150ms context deadline; the reclaim ctx is not reaching the HTTP request", elapsed)
	}
}

// reliability-465-cleanup-reports-daemon-rejection：先让 evaluate 传输超时
// （旧实现会把共享 a.lastError 写成传输层 TOOL_UNAVAILABLE 并短路后续调用），
// 再清理；守护进程真实拒绝 close_session 时必须如实返回上游拒绝
// （INTERNAL + 上游错误码，节点据此继续隔离），且未确认关闭不删会话记录。
func TestCleanupSessionReportsUpstreamRejectionAfterTransportError(t *testing.T) {
	stall := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/status":
			writeDaemonStatus(w, r)
		case "/command":
			body, _ := io.ReadAll(r.Body)
			_ = r.Body.Close()
			action, _, _, derr := decodeDaemonCommand(body)
			if derr != nil {
				http.Error(w, "invalid WebBridge command", http.StatusBadRequest)
				return
			}
			if action == "evaluate" {
				select {
				case <-stall:
				case <-r.Context().Done():
				}
				return
			}
			w.Header().Set("Content-Type", "application/json")
			if action == "close_session" {
				_, _ = w.Write([]byte(`{"ok":false,"error":{"code":"FAKE_CLOSE_FAILURE","message":"close_session rejected by fake daemon"}}`))
				return
			}
			_, _ = w.Write([]byte(`{"ok":true,"data":{"success":true}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	defer close(stall)
	adapter := startParkedAdapter(t, server, 1, &http.Client{Timeout: 150 * time.Millisecond})
	slot := OpenSlots(adapter)[0]
	slot.LeaseGranted("lease-r")

	if _, err := slot.Invoke("evaluate", []byte(`{"session":"lease-r:work","code":"return 1"}`)); !proto.Is(err, proto.TOOL_UNAVAILABLE) {
		t.Fatalf("evaluate over a stalled daemon error=%v want TOOL_UNAVAILABLE", err)
	}
	err := slot.CleanupSessionContext(context.Background(), "lease-r", slot.Resource())
	if err == nil || !strings.Contains(err.Error(), "FAKE_CLOSE_FAILURE") {
		t.Fatalf("cleanup error=%v want the daemon-side close_session rejection to surface as-is", err)
	}
	adapter.mu.Lock()
	_, stillHeld := adapter.sessions["lease-r:work"]
	adapter.mu.Unlock()
	if !stillHeld {
		t.Fatal("unconfirmed close_session must keep the session record (resource stays quarantined)")
	}
}
