package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/zlxlabs/agent-remote-use/proto"
)

// declaredNode 是带读循环的假节点：hello 上报 resourceAdapters（存在性的
// 唯一事实源），并对网关下发的 reclaim_clear 回 OK（真实节点行为），
// 让排队出队授予走完整回收链。
type declaredNode struct {
	conn *websocket.Conn
	ctx  context.Context
}

func dialDeclaredNode(t *testing.T, h *harness, device, token string, resourceAdapters map[string]string) *declaredNode {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	wsURL := "ws" + strings.TrimPrefix(h.url, "http") + "/v1/node/ws"
	header := http.Header{"Authorization": []string{"Bearer " + token}}
	conn, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{HTTPHeader: header})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close(websocket.StatusNormalClosure, "test finished") })
	hello := encodeTestHello(t, h.g, proto.WSMessage{
		Type: "hello", ProtocolVersion: proto.ProtocolVersion, Device: device, InflightDispatchIDs: []string{},
		BootID: "boot_" + device, ResourceAdapters: resourceAdapters,
	})
	if err := conn.Write(ctx, websocket.MessageText, hello); err != nil {
		t.Fatal(err)
	}
	_, raw, err := conn.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var reply proto.WSMessage
	if err := json.Unmarshal(raw, &reply); err != nil {
		t.Fatal(err)
	}
	if reply.Type != "hello_ok" {
		t.Fatalf("node %s hello rejected: %+v", device, reply)
	}
	n := &declaredNode{conn: conn, ctx: ctx}
	go n.replyReclaims()
	return n
}

// replyReclaims 读节点指令流；按节点真实回包形状（Op 回显指令 Reason、
// Resources 原样回显、LeaseID 回带）对回收/重验请求回 OK。
func (n *declaredNode) replyReclaims() {
	var seq int64
	for {
		_, raw, err := n.conn.Read(n.ctx)
		if err != nil {
			return
		}
		var msg proto.WSMessage
		if err := json.Unmarshal(raw, &msg); err != nil || (msg.Type != proto.WSReclaim && msg.Type != proto.WSReclaimClear) {
			continue
		}
		op := msg.Op
		if msg.Type == proto.WSReclaim {
			op = msg.Reason
		}
		seq++
		targets := msg.Resources
		if len(targets) == 0 {
			targets = msg.LeaseResources
		}
		reply, err := json.Marshal(proto.WSMessage{
			Type: proto.WSReclaimResult, Op: op, LeaseID: msg.LeaseID, Device: msg.Device,
			Resources: msg.Resources, Status: proto.ReclaimOK, ReclaimID: msg.ReclaimID,
			ResourceVerdicts: readyVerdicts(seq, targets...),
		})
		if err != nil {
			return
		}
		if err := n.conn.Write(n.ctx, websocket.MessageText, reply); err != nil {
			return
		}
	}
}

func waitForQueueLen(t *testing.T, h *harness, device string, want int) {
	t.Helper()
	waitFor(t, fmt.Sprintf("queue len %d for %s", want, device), func() bool {
		h.g.mu.Lock()
		defer h.g.mu.Unlock()
		n := 0
		for _, q := range h.g.queue {
			if q.device == device {
				n++
			}
		}
		return n == want
	})
}

// 授予谓词锁死（issue #17）：资源必须由节点当前连接 hello 上报后才可授予。
// 去掉 gateway/device_status.go grantAllowsResource 里的声明检查，
// 本文件所有申请未声明资源的用例变红。
func TestGrantRequiresNodeDeclaredResource(t *testing.T) {
	t.Parallel()
	h := startGateway(t)
	nodeTok := h.addDevice(t, "mac1")
	dialDeclaredNode(t, h, "mac1", nodeTok, map[string]string{
		"echo": "echo", "browser:webbridge:work#1": "webbridge",
	})
	agent := h.createAgent(t, "mac1:desktop:agent-desktop", "mac1:browser:webbridge:work#1")

	raw := acquireBody(t, h, agent, map[string]any{
		"device": "mac1", "resources": []string{"desktop:agent-desktop"},
	}, http.StatusServiceUnavailable)
	if code := errCode(t, raw); code != proto.DEVICE_UNAVAILABLE {
		t.Fatalf("undeclared desktop code=%s body=%s, want DEVICE_UNAVAILABLE", code, raw)
	}
	if !strings.Contains(string(raw), "does not provide resource desktop:agent-desktop") {
		t.Fatalf("undeclared desktop body=%s, want reason naming the resource", raw)
	}
	// 已上报的浏览器槽位照常授予。
	ok := acquireBody(t, h, agent, map[string]any{
		"device": "mac1", "resources": []string{"browser:webbridge:work#1"},
	}, http.StatusOK)
	if got := resourcesFrom(t, ok); len(got) != 1 || got[0] != "browser:webbridge:work#1" {
		t.Fatalf("declared browser slot grant=%s", ok)
	}
	// 混合申请：任一未声明整单拒绝，不落半个租约。
	mixed := acquireBody(t, h, agent, map[string]any{
		"device": "mac1", "resources": []string{"browser:webbridge:work#1", "desktop:agent-desktop"},
	}, http.StatusServiceUnavailable)
	if code := errCode(t, mixed); code != proto.DEVICE_UNAVAILABLE {
		t.Fatalf("mixed wants code=%s body=%s, want DEVICE_UNAVAILABLE", code, mixed)
	}
}

func TestExtendRequiresDeclaredResource(t *testing.T) {
	t.Parallel()
	h := startGateway(t)
	nodeTok := h.addDevice(t, "mac1")
	dialDeclaredNode(t, h, "mac1", nodeTok, map[string]string{
		"echo": "echo", "browser:webbridge:work": "webbridge",
	})
	agent := h.createAgent(t, "mac1:desktop:agent-desktop", "mac1:browser:webbridge:work", "mac1:echo")
	leaseID := leaseIDFrom(t, acquireBody(t, h, agent, map[string]any{
		"device": "mac1", "resources": []string{"browser:webbridge:work"},
	}, http.StatusOK))

	raw := h.do(t, agent, "POST", "/v1/leases/extend", map[string]any{
		"lease_id": leaseID, "add_resources": []string{"desktop:agent-desktop"},
	}, http.StatusServiceUnavailable)
	if code := errCode(t, raw); code != proto.DEVICE_UNAVAILABLE {
		t.Fatalf("extend undeclared desktop code=%s body=%s", code, raw)
	}
	out := h.do(t, agent, "POST", "/v1/leases/extend", map[string]any{
		"lease_id": leaseID, "add_resources": []string{"echo"},
	}, http.StatusOK)
	if got := resourcesFrom(t, out); len(got) != 2 {
		t.Fatalf("extend declared echo resources=%s, want two", out)
	}
}

// 排队出队授予走同一谓词：重连后不再声明的资源在出队时 fail fast
// DEVICE_UNAVAILABLE，不会被授予。
func TestQueueGrantRequiresDeclaredResource(t *testing.T) {
	t.Parallel()
	h := startGateway(t)
	nodeTok := h.addDevice(t, "mac1")
	first := dialDeclaredNode(t, h, "mac1", nodeTok, map[string]string{"desktop:agent-desktop": "desktop"})
	holder := h.createAgent(t, "mac1:desktop:agent-desktop")
	waiter := h.createAgent(t, "mac1:desktop:agent-desktop")
	leaseID := leaseIDFrom(t, acquireBody(t, h, holder, map[string]any{
		"device": "mac1", "resources": []string{"desktop:agent-desktop"},
	}, http.StatusOK))

	queued := make(chan []byte, 1)
	go func() {
		queued <- postAcquire(t, h.url, waiter, map[string]any{
			"device": "mac1", "resources": []string{"desktop:agent-desktop"}, "wait_seconds": 30,
		})
	}()
	waitForQueueLen(t, h, "mac1", 1)

	// 节点重连：hello 不再声明 desktop。
	_ = first.conn.Close(websocket.StatusGoingAway, "reconnect")
	dialDeclaredNode(t, h, "mac1", nodeTok, map[string]string{"browser:webbridge:work": "webbridge"})

	// holder 归还：回收指令发到新连接，回 OK 后 pump 队首 waiter 条目。
	h.do(t, holder, "POST", "/v1/leases/release", map[string]any{"lease_id": leaseID}, http.StatusOK)
	select {
	case raw := <-queued:
		if code := errCode(t, raw); code != proto.DEVICE_UNAVAILABLE {
			t.Fatalf("queued grant after declaration change body=%s, want DEVICE_UNAVAILABLE", raw)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("queued entry neither granted nor failed within 10s")
	}
}

// 谓词按 hello 上报的精确资源名匹配：仅 cua、泛 desktop、双后端并存的
// 授予矩阵。声明形状与 adapter/decl 注册组合一致（cua 声明 desktop:cua）。
func TestGrantDeclaredResourceShapes(t *testing.T) {
	t.Parallel()
	adapterOf := map[string]string{"desktop:agent-desktop": "desktop", "desktop:cua": "cua", "browser:webbridge:work": "webbridge"}
	cases := []struct {
		name     string
		declared []string
		resource string
		wantOK   bool
	}{
		{name: "cua only grants cua", declared: []string{"desktop:cua"}, resource: "desktop:cua", wantOK: true},
		{name: "cua only refuses generic desktop", declared: []string{"desktop:cua"}, resource: "desktop:agent-desktop"},
		{name: "desktop only refuses cua", declared: []string{"desktop:agent-desktop"}, resource: "desktop:cua"},
		{name: "both backends grant generic desktop", declared: []string{"desktop:agent-desktop", "desktop:cua"}, resource: "desktop:agent-desktop", wantOK: true},
		{name: "both backends grant cua", declared: []string{"desktop:agent-desktop", "desktop:cua"}, resource: "desktop:cua", wantOK: true},
		{name: "old desktop name is not mapped", declared: []string{"desktop:agent-desktop"}, resource: "desktop"},
		{name: "old browser name is not mapped", declared: []string{"browser:webbridge:work"}, resource: "browser:work"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := startGateway(t)
			nodeTok := h.addDevice(t, "mac1")
			declared := make(map[string]string, len(tc.declared))
			for _, r := range tc.declared {
				declared[r] = adapterOf[r]
			}
			dialDeclaredNode(t, h, "mac1", nodeTok, declared)
			agent := h.createAgent(t, "mac1:desktop:agent-desktop", "mac1:desktop:cua", "mac1:desktop", "mac1:browser:work", "mac1:browser:webbridge:work")
			status := http.StatusOK
			if !tc.wantOK {
				status = http.StatusServiceUnavailable
			}
			raw := acquireBody(t, h, agent, map[string]any{
				"device": "mac1", "resources": []string{tc.resource},
			}, status)
			if !tc.wantOK && errCode(t, raw) != proto.DEVICE_UNAVAILABLE {
				t.Fatalf("resource %s code=%s body=%s, want DEVICE_UNAVAILABLE", tc.resource, errCode(t, raw), raw)
			}
		})
	}
}

func TestGrantPersistsBackendResourceNames(t *testing.T) {
	t.Parallel()
	h := startGateway(t)
	nodeTok := h.addDevice(t, "mac1")
	dialDeclaredNode(t, h, "mac1", nodeTok, map[string]string{
		"desktop:agent-desktop":  "desktop",
		"browser:webbridge:work": "webbridge",
		"browser:ego:work":       "ego",
	})
	agent := h.createAgent(t, "mac1:desktop:agent-desktop", "mac1:browser:webbridge:work", "mac1:browser:ego:work")
	raw := acquireBody(t, h, agent, map[string]any{
		"device": "mac1", "resources": []string{"desktop:agent-desktop", "browser:webbridge:work"},
	}, http.StatusOK)
	var granted struct {
		LeaseID string `json:"lease"`
	}
	if err := json.Unmarshal(raw, &granted); err != nil || granted.LeaseID == "" {
		t.Fatalf("grant body=%s err=%v", raw, err)
	}
	rows, err := h.g.db.Query(`SELECT resource FROM lease_resources WHERE lease_id = ? ORDER BY resource`, leaseRawID(granted.LeaseID))
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var got []string
	for rows.Next() {
		var resource string
		if err := rows.Scan(&resource); err != nil {
			t.Fatal(err)
		}
		got = append(got, resource)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0] != "browser:webbridge:work" || got[1] != "desktop:agent-desktop" {
		t.Fatalf("lease_resources=%v", got)
	}

	oldTok := h.createAgent(t, "mac1:desktop", "mac1:browser:work")
	denied := acquireBody(t, h, oldTok, map[string]any{
		"device": "mac1", "resources": []string{"desktop:agent-desktop"},
	}, http.StatusUnauthorized)
	if errCode(t, denied) != proto.UNAUTHORIZED {
		t.Fatalf("old-name token code=%s body=%s, want UNAUTHORIZED", errCode(t, denied), denied)
	}
}
