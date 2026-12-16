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
	"sync"
	"sync/atomic"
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

func TestUntouchedLeaseReturnsWhenExtensionDisconnected(t *testing.T) {
	var requests atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.URL.Path == "/status" {
			_, _ = io.WriteString(w, `{"running":true,"extension_connected":false}`)
			return
		}
		t.Errorf("unexpected command: %s", r.URL.Path)
	}))
	t.Cleanup(server.Close)
	adapter := startParkedAdapter(t, server, 1, server.Client())
	slot := OpenSlots(adapter)[0]
	slot.LeaseGranted("untouched")
	if err := slot.CleanupSession("untouched", slot.Resource()); err != nil {
		t.Fatalf("untouched lease cleanup: %v", err)
	}
	if got := requests.Load(); got != 0 {
		t.Fatalf("untouched cleanup made %d requests", got)
	}
}

func TestUntouchedCleanupRemovesSessionBeforeDaemonExit(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/status" {
			t.Errorf("unexpected request %s", r.URL.Path)
			return
		}
		_, _ = io.WriteString(w, `{"running":true,"extension_connected":false}`)
	}))
	t.Cleanup(server.Close)
	a := startParkedAdapter(t, server, 1, server.Client())
	lost := make(chan string, 2)
	a.cfg.CheckInterval = time.Millisecond
	a.cfg.OnLost = func(_, leaseID string) { lost <- leaseID }
	slot := OpenSlots(a)[0]
	slot.LeaseGranted("returned")
	slot.LeaseGranted("active")
	if err := slot.CleanupSession("returned", slot.Resource()); err != nil {
		t.Fatal(err)
	}
	close(a.exited)
	go a.monitor()
	var events []string
	select {
	case id := <-lost:
		events = append(events, id)
	case <-time.After(5 * time.Second):
		t.Fatal("daemon exit was not observed")
	}
	close(a.stop)
	<-a.stopped
	close(lost)
	for id := range lost {
		events = append(events, id)
	}
	if len(events) == 0 {
		t.Fatal("active lease did not report loss")
	}
	for _, id := range events {
		if id == "returned" {
			t.Fatalf("returned lease reported lost: %v", events)
		}
	}
	if err := slot.CleanupSession("active", slot.Resource()); err != nil {
		t.Fatalf("untouched lease after daemon exit: %v", err)
	}
}

func TestDisconnectedClearRequiresExplicitAdministrator(t *testing.T) {
	var connected atomic.Bool
	var failCommand atomic.Bool
	connected.Store(true)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/status" {
			if connected.Load() {
				_, _ = io.WriteString(w, statusV32Shape)
			} else {
				_, _ = io.WriteString(w, `{"running":true,"extension_connected":false}`)
			}
			return
		}
		if failCommand.Load() {
			conn, _, err := w.(http.Hijacker).Hijack()
			if err != nil {
				t.Error(err)
				return
			}
			_ = conn.Close()
			return
		}
		_, _ = io.WriteString(w, `{"ok":true,"data":{"success":true}}`)
	}))
	t.Cleanup(server.Close)
	a := startParkedAdapter(t, server, 1, server.Client())
	slot := OpenSlots(a)[0]
	for _, tc := range []struct {
		lease string
		fail  bool
	}{{"sent", false}, {"uncertain", true}} {
		slot.LeaseGranted(tc.lease)
		failCommand.Store(tc.fail)
		_, err := slot.Invoke("evaluate", []byte(`{"session":"`+tc.lease+`:work","expression":"1"}`))
		if tc.fail != (err != nil) {
			t.Fatalf("invoke %s: %v", tc.lease, err)
		}
		failCommand.Store(false)
		connected.Store(false)
		if err := slot.CleanupSession(tc.lease, slot.Resource()); err == nil {
			t.Fatalf("%s automatic cleanup succeeded", tc.lease)
		}
		if err := slot.ClearSession(tc.lease, slot.Resource()); err != nil {
			t.Fatalf("%s admin clear: %v", tc.lease, err)
		}
		connected.Store(true)
	}
	connected.Store(false)
	if err := slot.CleanupSession("before-restart", slot.Resource()); err == nil {
		t.Fatal("unknown session cleanup succeeded")
	}
	if err := slot.ClearSession("before-restart", slot.Resource()); err != nil {
		t.Fatalf("unknown session admin clear: %v", err)
	}
	connected.Store(true)
	failCommand.Store(true)
	if err := slot.ClearSession("online", slot.Resource()); err == nil {
		t.Fatal("online clear ignored close_session failure")
	}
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
			body, _ := io.ReadAll(r.Body)
			_ = r.Body.Close()
			action, _, _, _ := decodeDaemonCommand(body)
			if action != "close_session" {
				_, _ = io.WriteString(w, `{"ok":true,"data":{"success":true}}`)
				return
			}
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
	if _, err := slot.Invoke("snapshot", []byte(`{"session":"lease-d:work"}`)); err != nil {
		t.Fatal(err)
	}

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

// 卡面 #481 单测共用的 /status 形状：v2.0.32（旧版，无 capabilities）与
// v2.0.39（声明 capabilities.tab_lifecycle）。
const (
	statusV32Shape = `{"extension_connected":true,"extension_id":"","extension_version":"","port":10187,"running":true,"skills":[],"tab_id_arg":true,"uptime_seconds":1,"version":"v2.0.32"}`
	statusV39Shape = `{"extension_connected":true,"extension_id":"","extension_version":"2.0.37","port":10187,"running":true,"skills":[],"tab_id_arg":true,"uptime_seconds":1,"version":"v2.0.39","capabilities":{"tab_lifecycle":1}}`
)

// startScriptedDaemon 起一个按 action 脚本应答的假守护进程并挂 parked
// 适配器（不拉子进程、不启 monitor）；respond 返回完整响应体。
func startScriptedDaemon(t *testing.T, status string, respond func(action string, body []byte) string) *Adapter {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/status":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, status)
		case "/command":
			body, err := io.ReadAll(r.Body)
			_ = r.Body.Close()
			if err != nil {
				http.Error(w, "read body", http.StatusBadRequest)
				return
			}
			action, _, _, derr := decodeDaemonCommand(body)
			if derr != nil {
				http.Error(w, "invalid WebBridge command", http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, respond(action, body))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	return startParkedAdapter(t, server, 1, server.Client())
}

func trackOf(t *testing.T, adapter *Adapter, session string) *sessionTrack {
	t.Helper()
	adapter.mu.Lock()
	defer adapter.mu.Unlock()
	return adapter.tracks[session]
}

func requireTrackKept(t *testing.T, adapter *Adapter, session string) {
	t.Helper()
	if trackOf(t, adapter, session) == nil {
		t.Fatal("failed reclaim proof must keep the session tracking record")
	}
}

// card ①：workId A→B 后回收必须报 upstream_session_reset；agent 手动
// close_session 未过证明同样报错且不得抹追踪记录。改坏 settleCloseSession
// 的 workIdChanged 分支或手动 close_session 的记录保护会红。
func TestCleanupSessionDetectsUpstreamWorkIDReset(t *testing.T) {
	var mu sync.Mutex
	calls := 0
	adapter := startScriptedDaemon(t, statusV32Shape, func(action string, _ []byte) string {
		if action == "close_session" {
			return `{"ok":true,"data":{"success":true,"closed":0,"closedTabIds":[],"missingTabIds":[]}}`
		}
		mu.Lock()
		workID := "work-A"
		if calls > 0 {
			workID = "work-B"
		}
		calls++
		mu.Unlock()
		return fmt.Sprintf(`{"ok":true,"data":{"success":true,"workId":%q}}`, workID)
	})
	slot := OpenSlots(adapter)[0]
	params, err := BindSession([]byte(`{}`), "lease-w", "work")
	if err != nil {
		t.Fatal(err)
	}
	for i := range 2 {
		if _, err := slot.Invoke("snapshot", params); err != nil {
			t.Fatalf("snapshot %d: %v", i, err)
		}
	}
	if track := trackOf(t, adapter, "lease-w:work"); track == nil || !track.workIdChanged {
		t.Fatalf("workId A→B must mark workIdChanged, track=%+v", track)
	}
	err = slot.CleanupSession("lease-w", slot.Resource())
	if err == nil || !proto.Is(err, proto.TOOL_UNAVAILABLE) || !strings.Contains(err.Error(), "upstream_session_reset") {
		t.Fatalf("cleanup after workId A→B error=%v want TOOL_UNAVAILABLE with upstream_session_reset", err)
	}
	requireTrackKept(t, adapter, "lease-w:work")
	if _, err := adapter.Invoke("close_session", params); err == nil || !strings.Contains(err.Error(), "upstream_session_reset") {
		t.Fatalf("manual close_session error=%v want upstream_session_reset", err)
	}
	requireTrackKept(t, adapter, "lease-w:work")
}

// card ②：navigate 打开 tab 后扩展静默重载（无后续业务调用直接归还），
// close_session 返回空 closedTabIds/missingTabIds——createdTabs 未对账，
// 回收必须报 upstream_session_reset。改坏对账分支会红。
func TestCleanupSessionDetectsSilentlyResetTabs(t *testing.T) {
	adapter := startScriptedDaemon(t, statusV39Shape, func(action string, _ []byte) string {
		if action == "close_session" {
			return `{"ok":true,"data":{"success":true,"closed":0,"closedTabIds":[],"releasedTabIds":[],"handoffTabIds":[],"missingTabIds":[],"failedTabs":[],"remainingTabIds":[]}}`
		}
		if action == "navigate" {
			return `{"ok":true,"data":{"success":true,"url":"https://203.0.113.8/","tabId":101,"workId":"work-A"}}`
		}
		return `{"ok":true,"data":{"success":true,"workId":"work-A"}}`
	})
	slot := OpenSlots(adapter)[0]
	params, err := BindSession([]byte(`{"url":"https://203.0.113.8/"}`), "lease-s", "work")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := slot.Invoke("navigate", params); err != nil {
		t.Fatal(err)
	}
	if track := trackOf(t, adapter, "lease-s:work"); track == nil || !track.createdTabs[101] {
		t.Fatalf("navigate tabId must be tracked, track=%+v", track)
	}
	err = slot.CleanupSession("lease-s", slot.Resource())
	if err == nil || !strings.Contains(err.Error(), "upstream_session_reset") {
		t.Fatalf("cleanup after silent extension reload error=%v want upstream_session_reset", err)
	}
	requireTrackKept(t, adapter, "lease-s:work")
}

// card ③：close_session 把标签页放入 releasedTabIds（不传 mode explicit 时
// 聚焦窗口活跃标签页被放过）→ 回收必须报 upstream_tabs_unclosed。
func TestCleanupSessionDetectsReleasedTabs(t *testing.T) {
	adapter := startScriptedDaemon(t, statusV32Shape, func(action string, _ []byte) string {
		if action == "close_session" {
			return `{"ok":true,"data":{"success":true,"closed":0,"closedTabIds":[],"releasedTabIds":[101],"handoffTabIds":[],"missingTabIds":[],"failedTabs":[],"remainingTabIds":[]}}`
		}
		return `{"ok":true,"data":{"success":true,"workId":"work-A"}}`
	})
	slot := OpenSlots(adapter)[0]
	slot.LeaseGranted("lease-r2")
	if _, err := slot.Invoke("snapshot", []byte(`{"session":"lease-r2:work"}`)); err != nil {
		t.Fatal(err)
	}
	err := slot.CleanupSession("lease-r2", slot.Resource())
	if err == nil || !strings.Contains(err.Error(), "upstream_tabs_unclosed") {
		t.Fatalf("cleanup with releasedTabIds error=%v want upstream_tabs_unclosed", err)
	}
	if strings.Contains(err.Error(), "upstream_session_reset") {
		t.Fatalf("releasedTabIds must map to upstream_tabs_unclosed, got %v", err)
	}
}

// card ④：/status 声明 capabilities.tab_lifecycle:1 时 close_session 请求体
// 必须带 args.mode="explicit"；旧版守护进程不发 mode。断言节点实际发往
// /command 的 JSON 请求体（跨发布边界）。
func TestCloseSessionSendsExplicitModeOnlyWithTabLifecycle(t *testing.T) {
	for _, tc := range []struct {
		name     string
		status   string
		wantMode bool
	}{
		{name: "tab_lifecycle_advertised", status: statusV39Shape, wantMode: true},
		{name: "legacy_daemon", status: statusV32Shape, wantMode: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			var closeBody []byte
			adapter := startScriptedDaemon(t, tc.status, func(action string, body []byte) string {
				if action == "close_session" {
					mu.Lock()
					closeBody = append([]byte(nil), body...)
					mu.Unlock()
				}
				return `{"ok":true,"data":{"success":true,"closed":0,"closedTabIds":[],"missingTabIds":[]}}`
			})
			slot := OpenSlots(adapter)[0]
			slot.LeaseGranted("lease-m")
			if _, err := slot.Invoke("snapshot", []byte(`{"session":"lease-m:work"}`)); err != nil {
				t.Fatal(err)
			}
			if err := slot.CleanupSession("lease-m", slot.Resource()); err != nil {
				t.Fatalf("cleanup: %v", err)
			}
			mu.Lock()
			body := closeBody
			mu.Unlock()
			var payload struct {
				Action string                     `json:"action"`
				Args   map[string]json.RawMessage `json:"args"`
			}
			if err := json.Unmarshal(body, &payload); err != nil {
				t.Fatalf("actual close_session body %s: %v", body, err)
			}
			if tc.wantMode {
				if string(payload.Args[closeSessionModeField]) != `"explicit"` {
					t.Fatalf("close_session args.mode=%s want \"explicit\" when tab_lifecycle is advertised", payload.Args[closeSessionModeField])
				}
			} else if _, ok := payload.Args[closeSessionModeField]; ok {
				t.Fatalf("legacy daemon must not receive mode, args=%v", payload.Args)
			}
		})
	}
}

// card ⑤：正常关闭——createdTabs 全部落入 closedTabIds 或 missingTabIds，
// 回收干净（nil），追踪记录与会话登记删除。
func TestCleanupSessionPassesWhenLeaseTabsAccounted(t *testing.T) {
	for _, tc := range []struct {
		name     string
		response string
	}{
		{name: "closed", response: `{"ok":true,"data":{"success":true,"closed":1,"closedTabIds":[101],"releasedTabIds":[],"handoffTabIds":[],"missingTabIds":[],"failedTabs":[],"remainingTabIds":[]}}`},
		{name: "missing", response: `{"ok":true,"data":{"success":true,"closed":0,"closedTabIds":[],"releasedTabIds":[],"handoffTabIds":[],"missingTabIds":[101],"failedTabs":[],"remainingTabIds":[]}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			adapter := startScriptedDaemon(t, statusV39Shape, func(action string, _ []byte) string {
				if action == "close_session" {
					return tc.response
				}
				return `{"ok":true,"data":{"success":true,"tabId":101,"workId":"work-A"}}`
			})
			slot := OpenSlots(adapter)[0]
			params, err := BindSession([]byte(`{"url":"https://203.0.113.8/"}`), "lease-p", "work")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := slot.Invoke("navigate", params); err != nil {
				t.Fatal(err)
			}
			if err := slot.CleanupSession("lease-p", slot.Resource()); err != nil {
				t.Fatalf("clean reclaim error=%v want nil", err)
			}
			if trackOf(t, adapter, "lease-p:work") != nil {
				t.Fatal("passed proof must drop the tracking record")
			}
			adapter.mu.Lock()
			_, held := adapter.sessions["lease-p:work"]
			_, lost := adapter.lost["lease-p:work"]
			adapter.mu.Unlock()
			if held || lost {
				t.Fatalf("passed proof must drop session records, held=%v lost=%v", held, lost)
			}
		})
	}
}

// card ⑥：隔离解除闭环——workIdChanged 隔离后，管理员 ClearSession 在守护
// 进程健康且本次 close_session 无新失败时放行并清记录；close_session 仍报
// 失败时解除必须失败且记录保留（防吞错误放行）。
func TestClearSessionLiftsUpstreamSessionReset(t *testing.T) {
	t.Run("clears_after_healthy_close_session", func(t *testing.T) {
		var mu sync.Mutex
		calls := 0
		adapter := startScriptedDaemon(t, statusV39Shape, func(action string, _ []byte) string {
			if action == "close_session" {
				return `{"ok":true,"data":{"success":true,"closed":0,"closedTabIds":[],"releasedTabIds":[],"handoffTabIds":[],"missingTabIds":[],"failedTabs":[],"remainingTabIds":[]}}`
			}
			mu.Lock()
			workID := "work-A"
			if calls > 0 {
				workID = "work-B"
			}
			calls++
			mu.Unlock()
			return fmt.Sprintf(`{"ok":true,"data":{"success":true,"workId":%q}}`, workID)
		})
		slot := OpenSlots(adapter)[0]
		params, err := BindSession([]byte(`{}`), "lease-c", "work")
		if err != nil {
			t.Fatal(err)
		}
		for range 2 {
			if _, err := slot.Invoke("snapshot", params); err != nil {
				t.Fatal(err)
			}
		}
		if err := slot.CleanupSession("lease-c", slot.Resource()); err == nil || !strings.Contains(err.Error(), "upstream_session_reset") {
			t.Fatalf("cleanup error=%v want upstream_session_reset", err)
		}
		if err := adapter.ClearSession("lease-c", slot.Resource()); err != nil {
			t.Fatalf("admin clear after healthy close_session: %v", err)
		}
		if trackOf(t, adapter, "lease-c:work") != nil {
			t.Fatal("admin clear must drop the tracking record")
		}
		if err := slot.CleanupSession("lease-c", slot.Resource()); err != nil {
			t.Fatalf("cleanup after admin clear error=%v want nil", err)
		}
	})
	t.Run("fails_while_close_session_reports_failures", func(t *testing.T) {
		adapter := startScriptedDaemon(t, statusV39Shape, func(action string, _ []byte) string {
			if action == "close_session" {
				return `{"ok":true,"data":{"success":false,"closed":0,"closedTabIds":[],"releasedTabIds":[],"handoffTabIds":[],"missingTabIds":[],"failedTabs":[{"tabId":101,"error":"close failed"}],"remainingTabIds":[101]}}`
			}
			return `{"ok":true,"data":{"success":true,"tabId":101,"workId":"work-A"}}`
		})
		slot := OpenSlots(adapter)[0]
		params, err := BindSession([]byte(`{"url":"https://203.0.113.8/"}`), "lease-f", "work")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := slot.Invoke("navigate", params); err != nil {
			t.Fatal(err)
		}
		if err := adapter.ClearSession("lease-f", slot.Resource()); err == nil || !proto.Is(err, proto.TOOL_UNAVAILABLE) {
			t.Fatalf("admin clear with failing close_session error=%v want TOOL_UNAVAILABLE", err)
		}
		requireTrackKept(t, adapter, "lease-f:work")
	})
}

// 主审 Finding 1 回归：已追踪到本租约打开的标签页而 close_session 响应缺失
// 对账字段（字段丢失或 null）时，回收不得静默放行——必须报
// upstream_tabs_unclosed 并保留追踪记录。改坏 settleCloseSession 的无条件
// 对账分支（恢复仅在有对账字段时才对账）会红。
func TestCleanupSessionFailsWhenReconciliationFieldsMissing(t *testing.T) {
	adapter := startScriptedDaemon(t, statusV39Shape, func(action string, _ []byte) string {
		if action == "close_session" {
			return `{"ok":true,"data":{"success":true}}`
		}
		return `{"ok":true,"data":{"success":true,"tabId":101,"workId":"work-A"}}`
	})
	slot := OpenSlots(adapter)[0]
	params, err := BindSession([]byte(`{"url":"https://203.0.113.8/"}`), "lease-n", "work")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := slot.Invoke("navigate", params); err != nil {
		t.Fatal(err)
	}
	err = slot.CleanupSession("lease-n", slot.Resource())
	if err == nil || !proto.Is(err, proto.TOOL_UNAVAILABLE) || !strings.Contains(err.Error(), "upstream_tabs_unclosed") {
		t.Fatalf("cleanup without reconciliation fields error=%v want TOOL_UNAVAILABLE with upstream_tabs_unclosed", err)
	}
	track := trackOf(t, adapter, "lease-n:work")
	if track == nil || !track.createdTabs[101] {
		t.Fatalf("failed proof must keep tracking, track=%+v", track)
	}
}

// 旧版守护进程（无 tab_lifecycle 也无 workId）：navigate 返回的 tabId 无从
// 对账，不得追踪，回收按旧版语义放行（避免新证明对旧版流量假隔离）。
// 改坏 trackSessionCall 的能力门控会红。
func TestTrackSessionCallIgnoresTabsOnLegacyDaemon(t *testing.T) {
	adapter := startScriptedDaemon(t, statusV32Shape, func(action string, _ []byte) string {
		if action == "close_session" {
			return `{"ok":true,"data":{"success":true}}`
		}
		return `{"ok":true,"data":{"success":true,"tabId":101}}`
	})
	slot := OpenSlots(adapter)[0]
	params, err := BindSession([]byte(`{"url":"https://203.0.113.8/"}`), "legacy-l", "work")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := slot.Invoke("navigate", params); err != nil {
		t.Fatal(err)
	}
	if track := trackOf(t, adapter, "legacy-l:work"); track != nil {
		t.Fatalf("legacy daemon (no tab_lifecycle, no workId) must not be tracked, track=%+v", track)
	}
	if err := slot.CleanupSession("legacy-l", slot.Resource()); err != nil {
		t.Fatalf("legacy cleanup error=%v want nil", err)
	}
}

// 主审 Finding 2 回归（R2 收口）：close_session 顶层 ok:true 但 data 畸形、
// 缺失、null、空对象或 success:null 时，共享证明 parseCloseSessionProof
// 不得把零值/缺确认结构当「无失败信号」放行——回收与管理员解除都必须
// 如实失败且不删除任何追踪/隔离状态。改坏 parseCloseSessionProof 的解码
// 检查或正向成功判据会红。
func TestProofRejectsUnparseableCloseSessionData(t *testing.T) {
	for _, tc := range []struct{ name, response string }{
		{name: "malformed_field_type", response: `{"ok":true,"data":{"closedTabIds":"bad"}}`},
		{name: "data_not_object", response: `{"ok":true,"data":"bad"}`},
		{name: "data_missing", response: `{"ok":true}`},
		{name: "data_null", response: `{"ok":true,"data":null}`},
		{name: "data_empty_object", response: `{"ok":true,"data":{}}`},
		{name: "success_null", response: `{"ok":true,"data":{"success":null}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			adapter := startScriptedDaemon(t, statusV39Shape, func(action string, _ []byte) string {
				if action == "close_session" {
					return tc.response
				}
				return `{"ok":true,"data":{"success":true,"tabId":101,"workId":"work-A"}}`
			})
			slot := OpenSlots(adapter)[0]
			params, err := BindSession([]byte(`{"url":"https://203.0.113.8/"}`), "lease-u", "work")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := slot.Invoke("navigate", params); err != nil {
				t.Fatal(err)
			}
			err = slot.CleanupSession("lease-u", slot.Resource())
			if err == nil || !proto.Is(err, proto.TOOL_UNAVAILABLE) {
				t.Fatalf("cleanup with malformed data error=%v want TOOL_UNAVAILABLE", err)
			}
			requireTrackKept(t, adapter, "lease-u:work")
			if err := adapter.ClearSession("lease-u", slot.Resource()); err == nil || !proto.Is(err, proto.TOOL_UNAVAILABLE) {
				t.Fatalf("admin clear with malformed data error=%v want TOOL_UNAVAILABLE", err)
			}
			requireTrackKept(t, adapter, "lease-u:work")
		})
	}
}

// 主审 R2 correctness.admin_clear_ignores_released_tabs 回归：管理员解除时
// close_session 返回 releasedTabIds/handoffTabIds 非空（标签页被放过未关）
// 必须如实失败且不删除 a.tracks / a.lost；基础证明由共享
// parseCloseSessionProof 承担，覆盖两条解除路径（lost 与 tracked）。
// 改坏 parseCloseSessionProof 的标签页信号检查会红。
func TestClearSessionRejectsReleasedAndHandoffTabs(t *testing.T) {
	for _, tc := range []struct {
		name     string
		response string
	}{
		{name: "released_tabs", response: `{"ok":true,"data":{"success":true,"closed":0,"closedTabIds":[],"releasedTabIds":[101],"handoffTabIds":[],"missingTabIds":[],"failedTabs":[],"remainingTabIds":[]}}`},
		{name: "handoff_tabs", response: `{"ok":true,"data":{"success":true,"closed":0,"closedTabIds":[],"releasedTabIds":[],"handoffTabIds":[102],"missingTabIds":[],"failedTabs":[],"remainingTabIds":[]}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			adapter := startScriptedDaemon(t, statusV39Shape, func(action string, _ []byte) string {
				if action == "close_session" {
					return tc.response
				}
				return `{"ok":true,"data":{"success":true,"tabId":101,"workId":"work-A"}}`
			})
			slot := OpenSlots(adapter)[0]
			params, err := BindSession([]byte(`{"url":"https://203.0.113.8/"}`), "lease-h", "work")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := slot.Invoke("navigate", params); err != nil {
				t.Fatal(err)
			}
			adapter.mu.Lock()
			adapter.lost["lease-h:work"] = true
			adapter.mu.Unlock()
			err = adapter.ClearSession("lease-h", slot.Resource())
			if err == nil || !proto.Is(err, proto.TOOL_UNAVAILABLE) || !strings.Contains(err.Error(), "upstream_tabs_unclosed") {
				t.Fatalf("admin clear with %s error=%v want TOOL_UNAVAILABLE with upstream_tabs_unclosed", tc.name, err)
			}
			adapter.mu.Lock()
			_, stillLost := adapter.lost["lease-h:work"]
			_, stillTracked := adapter.tracks["lease-h:work"]
			adapter.mu.Unlock()
			if !stillLost || !stillTracked {
				t.Fatalf("failed admin clear must keep lost/tracked state, lost=%v tracked=%v", stillLost, stillTracked)
			}
		})
	}
}
