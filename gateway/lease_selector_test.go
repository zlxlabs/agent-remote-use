package gateway

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/zlxlabs/agent-remote-use/lease"
	"github.com/zlxlabs/agent-remote-use/proto"
)

// addDeviceTags 加设备并写入平台与标签（admin device add 的选择器字段），
// 返回节点令牌。
func addDeviceTags(t *testing.T, h *harness, name, platform string, tags []string) string {
	t.Helper()
	raw := h.do(t, h.admin, "POST", "/v1/admin/devices",
		map[string]any{"name": name, "platform": platform, "tags": tags}, http.StatusOK)
	var out struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(raw, &out); err != nil || out.Token == "" {
		t.Fatal(err, string(raw))
	}
	return out.Token
}

// selectorAcquire 发起选择器申请并返回租约响应体。
func selectorAcquire(t *testing.T, h *harness, token string, body map[string]any, wantStatus int) []byte {
	t.Helper()
	return h.do(t, token, "POST", "/v1/leases", body, wantStatus)
}

func deviceFrom(t *testing.T, raw []byte) string {
	t.Helper()
	var out struct {
		Device string `json:"device"`
	}
	if err := json.Unmarshal(raw, &out); err != nil || out.Device == "" {
		t.Fatalf("no device in %s", raw)
	}
	return out.Device
}

// selectorHabitat 建三台设备的固定现场：win1(windows,vm) win2(windows) mac1(darwin,vm)，
// 全部置 online，返回持有全部六条资源白名单的 agent 令牌。
func selectorHabitat(t *testing.T, h *harness) string {
	t.Helper()
	addDeviceTags(t, h, "win1", "windows", []string{"vm"})
	addDeviceTags(t, h, "win2", "windows", nil)
	addDeviceTags(t, h, "mac1", "darwin", []string{"vm"})
	setOnline(t, h, "win1")
	setOnline(t, h, "win2")
	setOnline(t, h, "mac1")
	for _, name := range []string{"win1", "win2", "mac1"} {
		h.declareResources(t, name, "desktop", "echo")
	}
	return h.createAgent(t,
		"win1:desktop", "win1:echo",
		"win2:desktop", "win2:echo",
		"mac1:desktop", "mac1:echo")
}

// TestSelectorPlatformAndTagMatch 锁死平台/标签匹配与全忙跳过：
// 平台相等匹配；标签全包含（AND）；平台+标签取交集；
// 第一台忙时自动选下一台可用设备（一次申请只限一台，同一令牌的
// 两次申请也算两个持有者）；无匹配报 NO_MATCH。
// 改坏 selectorCandidates 的过滤或遍历会红。
func TestSelectorPlatformAndTagMatch(t *testing.T) {
	h := startGateway(t)
	agent := selectorHabitat(t, h)
	other := h.createAgent(t,
		"win1:desktop", "win1:echo",
		"win2:desktop", "win2:echo",
		"mac1:desktop", "mac1:echo")

	raw := selectorAcquire(t, h, agent, map[string]any{"platform": "windows", "resources": []string{"echo"}}, http.StatusOK)
	if got := deviceFrom(t, raw); got != "win1" {
		t.Fatalf("platform=windows got %s want win1", got)
	}
	// win1 已被另一持有者占用：同选择器跳到 win2。
	raw = selectorAcquire(t, h, other, map[string]any{"platform": "windows", "resources": []string{"echo"}}, http.StatusOK)
	if got := deviceFrom(t, raw); got != "win2" {
		t.Fatalf("win1 busy, platform=windows got %s want win2", got)
	}
	raw = selectorAcquire(t, h, other, map[string]any{"platform": "darwin", "tags": []string{"vm"}, "resources": []string{"echo"}}, http.StatusOK)
	if got := deviceFrom(t, raw); got != "mac1" {
		t.Fatalf("platform=darwin tag=vm got %s want mac1", got)
	}

	// 三态之 NO_MATCH：平台或标签无匹配。
	raw = selectorAcquire(t, h, agent, map[string]any{"platform": "linux", "resources": []string{"echo"}}, http.StatusNotFound)
	if code := errCode(t, raw); code != proto.NO_MATCH {
		t.Fatalf("platform=linux want NO_MATCH got %s (%s)", code, raw)
	}
	raw = selectorAcquire(t, h, agent, map[string]any{"tags": []string{"nosuch"}, "resources": []string{"echo"}}, http.StatusNotFound)
	if code := errCode(t, raw); code != proto.NO_MATCH {
		t.Fatalf("tag=nosuch want NO_MATCH got %s (%s)", code, raw)
	}

	// 匹配设备全部忙：win1 被 agent 自持（同一令牌的两次申请也算两个持有者），
	// win2、mac1 被 other 持有。
	raw = selectorAcquire(t, h, agent, map[string]any{"platform": "windows", "resources": []string{"echo"}}, http.StatusConflict)
	if code := errCode(t, raw); code != proto.BUSY {
		t.Fatalf("platform=windows want BUSY (win1 self-held, win2 held) got %s (%s)", code, raw)
	}
	raw = selectorAcquire(t, h, agent, map[string]any{"platform": "darwin", "tags": []string{"vm"}, "resources": []string{"echo"}}, http.StatusConflict)
	if code := errCode(t, raw); code != proto.BUSY {
		t.Fatalf("darwin+vm want BUSY (mac1 held) got %s (%s)", code, raw)
	}
}

// TestSelectorThreeStatesBusyAll 锁死三态之 BUSY：匹配设备全部忙时报 BUSY
// 且原因保留（被哪个租约占用）。改坏失败分类（把 BUSY 误报成
// DEVICE_UNAVAILABLE）会红。
func TestSelectorThreeStatesBusyAll(t *testing.T) {
	h := startGateway(t)
	agent := selectorHabitat(t, h)

	acquireBody(t, h, agent, map[string]any{"device": "win1", "resources": []string{"desktop"}}, http.StatusOK)
	acquireBody(t, h, agent, map[string]any{"device": "win2", "resources": []string{"desktop"}}, http.StatusOK)
	raw := selectorAcquire(t, h, agent, map[string]any{"platform": "windows", "resources": []string{"desktop"}}, http.StatusConflict)
	if code := errCode(t, raw); code != proto.BUSY {
		t.Fatalf("all busy want BUSY got %s (%s)", code, raw)
	}
}

// TestSelectorThreeStatesUnavailable 锁死三态之 DEVICE_UNAVAILABLE：
// 匹配设备全部 offline 不进队列立即报；资源全部 quarantined 同样报。
// 改坏「离线不排队」（把 offline 当 BUSY 可排队）会红。
func TestSelectorThreeStatesUnavailable(t *testing.T) {
	h := startGateway(t)
	addDeviceTags(t, h, "win1", "windows", nil)
	addDeviceTags(t, h, "win2", "windows", nil)
	agent := h.createAgent(t, "win1:echo", "win2:echo")

	raw := selectorAcquire(t, h, agent, map[string]any{"platform": "windows", "resources": []string{"echo"}, "wait_seconds": 5}, http.StatusServiceUnavailable)
	if code := errCode(t, raw); code != proto.DEVICE_UNAVAILABLE {
		t.Fatalf("all offline want DEVICE_UNAVAILABLE got %s (%s)", code, raw)
	}

	// 资源 quarantined：互斥延续，同样 DEVICE_UNAVAILABLE。
	setOnline(t, h, "win1")
	setOnline(t, h, "win2")
	h.declareResources(t, "win1", "echo")
	h.declareResources(t, "win2", "echo")
	if err := h.g.setResourceState("win1", "echo", lease.StateQuarantined); err != nil {
		t.Fatal(err)
	}
	if err := h.g.setResourceState("win2", "echo", lease.StateQuarantined); err != nil {
		t.Fatal(err)
	}
	raw = selectorAcquire(t, h, agent, map[string]any{"platform": "windows", "resources": []string{"echo"}}, http.StatusServiceUnavailable)
	if code := errCode(t, raw); code != proto.DEVICE_UNAVAILABLE {
		t.Fatalf("all quarantined want DEVICE_UNAVAILABLE got %s (%s)", code, raw)
	}
}

// TestSelectorAuthBoundary 锁死授权与选择器的边界：不在令牌白名单内的
// 候选不参与匹配（改坏授权过滤会把租约授到未授权设备上，红）；候选
// 存在但全部未授权时点名 UNAUTHORIZED，不报 NO_MATCH。
func TestSelectorAuthBoundary(t *testing.T) {
	h := startGateway(t)
	addDeviceTags(t, h, "win1", "windows", nil)
	addDeviceTags(t, h, "win2", "windows", nil)

	// 白名单只有 win1:echo：win1 offline，不得错拿未授权的 win2。
	limited := h.createAgent(t, "win1:echo")
	raw := selectorAcquire(t, h, limited, map[string]any{"platform": "windows", "resources": []string{"echo"}}, http.StatusServiceUnavailable)
	if code := errCode(t, raw); code != proto.DEVICE_UNAVAILABLE {
		t.Fatalf("authorized device offline want DEVICE_UNAVAILABLE got %s (%s)", code, raw)
	}

	// 两台都 online 但令牌没有任何 windows 白名单：UNAUTHORIZED。
	stranger := h.createAgent(t, "mac1:echo")
	setOnline(t, h, "win1")
	setOnline(t, h, "win2")
	raw = selectorAcquire(t, h, stranger, map[string]any{"platform": "windows", "resources": []string{"echo"}}, http.StatusUnauthorized)
	if code := errCode(t, raw); code != proto.UNAUTHORIZED {
		t.Fatalf("no whitelist match want UNAUTHORIZED got %s (%s)", code, raw)
	}
}

// TestSelectorRequestValidation 锁死请求校验与设备元数据写入：
// device 与 platform/tags 互斥；三选一缺一不可；admin device add
// 校验平台/标签字符并落库。改坏校验顺序或 setDeviceMeta 会红。
func TestSelectorRequestValidation(t *testing.T) {
	h := startGateway(t)
	agent := h.createAgent(t, "win1:echo")

	raw := selectorAcquire(t, h, agent, map[string]any{"device": "win1", "platform": "windows", "resources": []string{"echo"}}, http.StatusBadRequest)
	if code := errCode(t, raw); code != proto.BAD_REQUEST {
		t.Fatalf("device+platform want BAD_REQUEST got %s (%s)", code, raw)
	}
	raw = selectorAcquire(t, h, agent, map[string]any{"resources": []string{"echo"}}, http.StatusBadRequest)
	if code := errCode(t, raw); code != proto.BAD_REQUEST {
		t.Fatalf("no selector want BAD_REQUEST got %s (%s)", code, raw)
	}

	// admin device add：非法标签拒绝；合法写入后落库可查。
	raw = h.do(t, h.admin, "POST", "/v1/admin/devices",
		map[string]any{"name": "bad", "platform": "win dows"}, http.StatusBadRequest)
	if code := errCode(t, raw); code != proto.BAD_REQUEST {
		t.Fatalf("platform with space want BAD_REQUEST got %s (%s)", code, raw)
	}
	raw = h.do(t, h.admin, "POST", "/v1/admin/devices",
		map[string]any{"name": "bad", "tags": []string{"a,b"}}, http.StatusBadRequest)
	if code := errCode(t, raw); code != proto.BAD_REQUEST {
		t.Fatalf("tag with comma want BAD_REQUEST got %s (%s)", code, raw)
	}
	addDeviceTags(t, h, "win1", "windows", []string{"vm", "ci"})
	var platform, tags string
	if err := h.g.db.QueryRow(`SELECT platform, tags FROM devices WHERE name = 'win1'`).Scan(&platform, &tags); err != nil {
		t.Fatal(err)
	}
	if platform != "windows" || tags != "vm,ci" {
		t.Fatalf("device meta platform=%q tags=%q want windows vm,ci", platform, tags)
	}
}
