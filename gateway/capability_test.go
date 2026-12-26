package gateway

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/zlxlabs/agent-remote-use/adapter/exec/decl"
	"github.com/zlxlabs/agent-remote-use/lease"
	"github.com/zlxlabs/agent-remote-use/proto"
)

func (h *harness) createAgentWithCaps(t *testing.T, caps string, resources ...string) string {
	t.Helper()
	raw := h.do(t, h.admin, "POST", "/v1/admin/tokens", map[string]string{
		"kind": proto.KindAgent, "user": "u1", "resources": strings.Join(resources, ","), "capabilities": caps,
	}, http.StatusOK)
	var out struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	return out.Token
}

// insertLeaseForToken 以指定令牌为 holder 直接落库一条活跃租约（不经 HTTP：
// 设备离线时不授予租约，能力闸测试只需要租约行存在）。
func (h *harness) insertLeaseForToken(t *testing.T, plainToken string, device string, resources ...string) *lease.Lease {
	t.Helper()
	id, err := h.g.lookupToken(plainToken)
	if err != nil {
		t.Fatal(err)
	}
	l := lease.Acquire(h.g.clock.Now().UTC(), "l_"+id.tokenID, device, id.tokenID, resources, 0)
	// 模拟网关签发持有凭证（#215）：调用入口要求出示句柄。
	l.HolderKeyHash = hashToken("handle-secret")
	if err := h.g.insertLease(l); err != nil {
		t.Fatal(err)
	}
	for _, resource := range resources {
		for _, decl := range h.g.decls {
			if declarationResourceMatches(decl.Resource, resource) {
				h.bindResourceAdapter(t, device, resource, decl.Name)
				break
			}
		}
	}
	return l
}

// 反例 5（接口约束）：没有 exec 能力的令牌调用执行命令被拒绝。
// 有 exec 能力的令牌过能力闸（走到节点不在线的 DEVICE_UNAVAILABLE）。
func TestExecCallWithoutCapabilityDenied(t *testing.T) {
	t.Parallel()
	h := startGateway(t)
	plainAgent := h.createAgentWithCaps(t, "", "mac1:desktop:agent-desktop", "mac1:exec")
	// 有能力令牌用独立设备，避开 lease_resources 活跃唯一索引的互斥。
	plainExec := h.createAgentWithCaps(t, "exec", "mac2:exec")
	l := h.insertLeaseForToken(t, plainAgent, "mac1", "desktop:agent-desktop", "exec")
	l2 := h.insertLeaseForToken(t, plainExec, "mac2", "exec")

	callReq := map[string]any{
		"call_id":  "c_e5",
		"lease_id": l.ID + ".handle-secret",
		"resource": "exec",
		"tool":     decl.Declaration.Actions[0].Name,
		"params":   map[string]any{"argv": []string{"true"}},
	}
	raw := h.do(t, plainAgent, "POST", "/v1/calls", callReq, http.StatusBadRequest)
	if !strings.Contains(string(raw), proto.CAPABILITY_DENIED) {
		t.Fatalf("want CAPABILITY_DENIED, got %s", raw)
	}

	// 有能力令牌：能力闸通过，卡在节点不在线（顺序证明闸在真实执行前放行）。
	callReq = map[string]any{
		"call_id":  "c_e5b",
		"lease_id": l2.ID + ".handle-secret",
		"resource": "exec",
		"tool":     decl.Declaration.Actions[0].Name,
		"params":   map[string]any{"argv": []string{"true"}},
	}
	raw = h.do(t, plainExec, "POST", "/v1/calls", callReq, http.StatusServiceUnavailable)
	if !strings.Contains(string(raw), proto.DEVICE_UNAVAILABLE) {
		t.Fatalf("want DEVICE_UNAVAILABLE past the capability gate, got %s", raw)
	}
}

// 改坏 gateway/capability.go 的能力闸（如恒放行或放错动作）会红。
func TestCheckCapabilityDeniesUndeclared(t *testing.T) {
	t.Parallel()
	h := startGateway(t)
	g := h.g
	id := &identity{tokenID: "tok_x", kind: proto.KindAgent, user: "u1", capabilities: ""}
	h.bindResourceAdapter(t, "mac1", "exec", "exec")
	h.bindResourceAdapter(t, "mac1", "echo", "echo")
	if err := g.checkCapability(id, "mac1", "exec", decl.Declaration.Actions[0].Name); err == nil || !proto.Is(err, proto.CAPABILITY_DENIED) {
		t.Fatalf("want CAPABILITY_DENIED, got %v", err)
	}
	id.capabilities = "exec"
	if err := g.checkCapability(id, "mac1", "exec", decl.Declaration.Actions[0].Name); err != nil {
		t.Fatalf("exec-capability token should pass: %v", err)
	}
	// ui 能力隐含放行：无声明的令牌可以调 echo 动作。
	if err := g.checkCapability(id, "mac1", "echo", "echo"); err != nil {
		t.Fatalf("ui capability should be implicit: %v", err)
	}
	id.capabilities = ""
	if err := g.checkCapability(id, "mac1", "echo", "echo"); err != nil {
		t.Fatalf("ui capability should be implicit for plain token: %v", err)
	}
}

func TestParseCapabilities(t *testing.T) {
	t.Parallel()
	if caps, err := parseCapabilities(""); err != nil || len(caps) != 0 {
		t.Fatalf("empty: %v %v", caps, err)
	}
	caps, err := parseCapabilities("exec,raw,exec")
	if err != nil || strings.Join(caps, ",") != "exec,raw" {
		t.Fatalf("dedupe: %v %v", caps, err)
	}
	if _, err := parseCapabilities("ui"); err == nil {
		t.Fatal("ui must not be declarable")
	}
	if _, err := parseCapabilities("exec;drop"); err == nil {
		t.Fatal("unknown capability must be rejected")
	}
	if _, err := parseCapabilities(" exec"); err == nil {
		t.Fatal("whitespace must be rejected")
	}
	// #313：full 预设展开为全部非默认能力，可与单项混用并去重；
	// 未知值仍拒绝。
	caps, err = parseCapabilities("full")
	if err != nil || strings.Join(caps, ",") != "raw,exec,fs" {
		t.Fatalf("full preset: %v %v", caps, err)
	}
	caps, err = parseCapabilities("full,exec")
	if err != nil || strings.Join(caps, ",") != "raw,exec,fs" {
		t.Fatalf("full with repeated single: %v %v", caps, err)
	}
	caps, err = parseCapabilities("exec,full")
	if err != nil || strings.Join(caps, ",") != "exec,raw,fs" {
		t.Fatalf("single before full keeps order: %v %v", caps, err)
	}
	if _, err := parseCapabilities("full,power"); err == nil {
		t.Fatal("full mixed with unknown capability must be rejected")
	}
}

// 审计打码：exec 调用的 secrets 真值只存 HMAC，argv 明文保留；同值同 HMAC、
// 异值异 HMAC；未声明白名单的动作（echo）整字段 HMAC。
func TestAuditParamsMasksExecSecrets(t *testing.T) {
	t.Parallel()
	h := startGateway(t)
	g := h.g
	params := json.RawMessage(`{"argv":["curl","-u","user:aru-secret:pw"],"secrets":{"pw":"hunter2"}}`)
	h.bindResourceAdapter(t, "mac1", "exec", "exec")
	h.bindResourceAdapter(t, "mac1", "echo", "echo")
	out, err := g.auditParams("mac1", "exec", "exec", params)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, "hunter2") {
		t.Fatalf("secret value leaked into audit params: %s", out)
	}
	if !strings.Contains(out, `"argv":["curl","-u","user:aru-secret:pw"]`) {
		t.Fatalf("argv not kept in plaintext: %s", out)
	}
	var m struct {
		Secrets map[string]string `json:"secrets"`
	}
	if err := json.Unmarshal([]byte(out), &m); err != nil {
		t.Fatal(err, out)
	}
	if !strings.HasPrefix(m.Secrets["pw"], "hmac:") {
		t.Fatalf("secret not replaced by hmac: %s", out)
	}
	again, _ := g.auditParams("mac1", "exec", "exec", params)
	var m2 struct {
		Secrets map[string]string `json:"secrets"`
	}
	_ = json.Unmarshal([]byte(again), &m2)
	if m2.Secrets["pw"] != m.Secrets["pw"] {
		t.Fatal("same secret must map to same hmac")
	}
	other, _ := g.auditParams("mac1", "exec", "exec", json.RawMessage(`{"argv":["x"],"secrets":{"pw":"different"}}`))
	var m3 struct {
		Secrets map[string]string `json:"secrets"`
	}
	_ = json.Unmarshal([]byte(other), &m3)
	if m3.Secrets["pw"] == m.Secrets["pw"] {
		t.Fatal("different secrets must map to different hmacs")
	}
	echo, err := g.auditParams("mac1", "echo", "echo", json.RawMessage(`{"message":"hunter2"}`))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(echo, "hunter2") {
		t.Fatalf("echo params leaked into audit: %s", echo)
	}
	if !strings.Contains(echo, "hmac:") {
		t.Fatalf("echo params not HMAC-masked: %s", echo)
	}
	// #313：env 不在 AuditPlainFields——整字段 HMAC，值里的真值与
	// aru-secret 占位符引用都不落明文。把 env 加进声明白名单会红。
	withEnv, err := g.auditParams("mac1", "exec", "exec", json.RawMessage(`{"argv":["x"],"env":{"TOKEN":"hunter2"}}`))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(withEnv, "hunter2") {
		t.Fatalf("env value leaked into audit params: %s", withEnv)
	}
	var envMask struct {
		Env string `json:"env"`
	}
	if err := json.Unmarshal([]byte(withEnv), &envMask); err != nil {
		t.Fatal(err, withEnv)
	}
	if !strings.HasPrefix(envMask.Env, "hmac:") {
		t.Fatalf("env field was not HMAC-masked as a unit: %s", withEnv)
	}
}

func TestAuditParamsDefaultHMACWithoutWhitelist(t *testing.T) {
	t.Parallel()
	h := startGateway(t)
	h.bindResourceAdapter(t, "mac1", "echo", "echo")
	got, err := h.g.auditParams("mac1", "echo", "echo", json.RawMessage(`{"message":"SYNTHETIC_AUDIT_SECRET","nested":{"secret":"SYNTHETIC_AUDIT_SECRET"}}`))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(got, "SYNTHETIC_AUDIT_SECRET") {
		t.Fatalf("unlisted fields leaked into audit: %s", got)
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal([]byte(got), &m); err != nil {
		t.Fatal(err, got)
	}
	var message string
	if err := json.Unmarshal(m["message"], &message); err != nil || !strings.HasPrefix(message, "hmac:") {
		t.Fatalf("message audit value=%q err=%v", message, err)
	}
	var nested string
	if err := json.Unmarshal(m["nested"], &nested); err != nil || !strings.HasPrefix(nested, "hmac:") {
		t.Fatalf("nested object was not HMAC-masked as a unit: %q err=%v", nested, err)
	}
}

func TestAuditParamsKeepsWhitelistedFields(t *testing.T) {
	t.Parallel()
	h := startGateway(t)
	h.bindResourceAdapter(t, "mac1", "desktop:agent-desktop", "desktop")
	got, err := h.g.auditParams("mac1", "desktop:agent-desktop", "type", json.RawMessage(`{"ref":"e-1","text":"SYNTHETIC_AUDIT_SECRET","headed":true}`))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(got, "SYNTHETIC_AUDIT_SECRET") {
		t.Fatalf("type.text leaked into audit: %s", got)
	}
	if !strings.Contains(got, `"ref":"e-1"`) {
		t.Fatalf("whitelisted ref was not stored plaintext: %s", got)
	}
	if !strings.Contains(got, `"headed":true`) {
		t.Fatalf("whitelisted headed was not stored plaintext: %s", got)
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal([]byte(got), &m); err != nil {
		t.Fatal(err, got)
	}
	var text string
	if err := json.Unmarshal(m["text"], &text); err != nil || !strings.HasPrefix(text, "hmac:") {
		t.Fatalf("type.text audit value=%q err=%v", text, err)
	}
}

func TestEgoAuditStoresOnlyScriptHMAC(t *testing.T) {
	t.Parallel()
	h := startGateway(t)
	h.bindResourceAdapter(t, "mac1", "browser:ego:work", "ego")
	plain := h.createAgentWithCaps(t, "", "mac1:browser:ego:work")
	id, err := h.g.lookupToken(plain)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.g.checkCapability(id, "mac1", "browser:ego:work", "run_script"); err == nil || !proto.Is(err, proto.CAPABILITY_DENIED) {
		t.Fatalf("ego run_script without exec capability: %v", err)
	}
	id.capabilities = "exec"
	if err := h.g.checkCapability(id, "mac1", "browser:ego:work", "run_script"); err != nil {
		t.Fatalf("ego run_script with exec capability: %v", err)
	}
	fields, ok := h.g.fileFields("mac1", "browser:ego:work", "run_script")
	if !ok || len(fields.Input) != 1 || fields.Input[0] != "files" || len(fields.Output) != 5 || fields.Output[0] != "output" || fields.Output[1] != "stdout_overflow" || fields.Output[2] != "stderr_overflow" || fields.Output[3] != "stdout_file" || fields.Output[4] != "stderr_file" {
		t.Fatalf("ego file fields=%+v ok=%v", fields, ok)
	}
	if err := h.g.checkFileRefs(id, "mac1", "browser:ego:work", "run_script", json.RawMessage(`{"script":"x","output":"/agent/path"}`)); err == nil || !proto.Is(err, proto.INVALID_FILE_REF) {
		t.Fatalf("Agent-supplied ego output path precheck=%v", err)
	}
	if err := h.g.checkFileRefs(id, "mac1", "browser:ego:work", "run_script", json.RawMessage(`{"script":"x","files":["/agent/path"]}`)); err == nil || !proto.Is(err, proto.INVALID_FILE_REF) {
		t.Fatalf("literal ego input path precheck=%v", err)
	}
	params := json.RawMessage(`{"script":"sensitive browser contents","files":["aru-file:file1"]}`)
	masked, err := h.g.auditParams("mac1", "browser:ego:work", "run_script", params)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(masked, "sensitive browser contents") {
		t.Fatalf("script leaked into audit params: %s", masked)
	}
	var got map[string]json.RawMessage
	if err := json.Unmarshal([]byte(masked), &got); err != nil {
		t.Fatal(err)
	}
	var script string
	if err := json.Unmarshal(got["script"], &script); err != nil || !strings.HasPrefix(script, "hmac:") {
		t.Fatalf("script audit value=%q err=%v", script, err)
	}
	if _, ok := got["files"]; !ok {
		t.Fatalf("non-script file reference was dropped: %s", masked)
	}
}

func TestWebBridgeEvaluateRequiresRawCapability(t *testing.T) {
	t.Parallel()
	h := startGateway(t)
	// 两个令牌同 user：一个只有 ui 场景（无 raw），一个声明 raw；白名单都
	// 覆盖 browser:webbridge:default 实例资源。
	noRaw := h.createAgentWithCaps(t, "", "mac1:browser:webbridge:default")
	withRaw := h.createAgentWithCaps(t, "raw", "mac2:browser:webbridge:default")
	lNoRaw := h.insertLeaseForToken(t, noRaw, "mac1", "browser:webbridge:default")
	lRaw := h.insertLeaseForToken(t, withRaw, "mac2", "browser:webbridge:default")
	h.bindResourceAdapter(t, "mac1", "browser:webbridge:default", "webbridge")
	h.bindResourceAdapter(t, "mac2", "browser:webbridge:default", "webbridge")

	callReq := func(leaseID, callID string) map[string]any {
		return map[string]any{
			"call_id":  callID,
			"lease_id": leaseID,
			"resource": "browser:webbridge:default",
			"tool":     "evaluate",
			"params":   map[string]any{"expression": "1+1"},
		}
	}
	raw := h.do(t, noRaw, "POST", "/v1/calls", callReq(lNoRaw.ID+".handle-secret", "c_wb_raw"), http.StatusBadRequest)
	if !strings.Contains(string(raw), proto.CAPABILITY_DENIED) {
		t.Fatalf("evaluate without raw capability: want CAPABILITY_DENIED, got %s", raw)
	}
	// 有 raw 能力的令牌过能力闸（卡在节点不在线的 DEVICE_UNAVAILABLE），
	// 证明拒绝来自能力缺失而不是动作或资源不合法。
	h.do(t, withRaw, "POST", "/v1/calls", callReq(lRaw.ID+".handle-secret", "c_wb_ok"), http.StatusServiceUnavailable)
}
