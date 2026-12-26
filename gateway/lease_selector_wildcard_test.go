package gateway

import (
	"net/http"
	"testing"

	"github.com/zlxlabs/agent-remote-use/proto"
)

// correctness_empty_tag_selector_wildcard：按标签申请时空标签（空串、空白）
// 会匹配到无标签设备（hasAllTags 对空 want 恒真、对 [""] 误匹配），空平台
// 同理不该走选择器。空平台和空标签都返回 BAD_REQUEST。
// 改坏 selectorCandidates 的空值校验会红。
func TestAcquireRejectsEmptyTagSelector(t *testing.T) {
	t.Parallel()
	h := startGateway(t)
	h.addDevice(t, "mac1") // 无标签、无平台
	a := h.createAgent(t, "mac1:echo")

	// 空串标签：不得通配成「匹配一切」。（#494：补齐合法前置句柄字段，
	// 焦点在 selector 校验而非凭证校验。）
	raw := h.do(t, a, "POST", "/v1/leases", queuedBody(t, map[string]any{"holder": "t", "tags": []string{""}, "resource": "echo"}), http.StatusBadRequest)
	if code := errCode(t, raw); code != proto.BAD_REQUEST {
		t.Fatalf("empty tag want BAD_REQUEST got %s (%s)", code, raw)
	}
	// 空白标签同样拒绝（标签值不含空白）。
	raw = h.do(t, a, "POST", "/v1/leases", queuedBody(t, map[string]any{"holder": "t", "tags": []string{" "}, "resource": "echo"}), http.StatusBadRequest)
	if code := errCode(t, raw); code != proto.BAD_REQUEST {
		t.Fatalf("blank tag want BAD_REQUEST got %s (%s)", code, raw)
	}
	// 只给空平台：同样 BAD_REQUEST，而不是通配。
	raw = h.do(t, a, "POST", "/v1/leases", queuedBody(t, map[string]any{"holder": "t", "platform": "", "resource": "echo"}), http.StatusBadRequest)
	if code := errCode(t, raw); code != proto.BAD_REQUEST {
		t.Fatalf("empty platform want BAD_REQUEST got %s (%s)", code, raw)
	}
}
