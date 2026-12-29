package gateway

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zlxlabs/agent-remote-use/client"
	"github.com/zlxlabs/agent-remote-use/lease"
	"github.com/zlxlabs/agent-remote-use/proto"
)

const alertWebhookSentinel = "https://wecom.example.invalid/cgi-bin/webhook?key=alert-secret-sentinel"

func openAlertHarness(t *testing.T, now time.Time, webhook http.HandlerFunc) (*harness, *httptest.Server) {
	t.Helper()
	srv := httptest.NewServer(webhook)
	t.Setenv("ARU_ALERT_WEBHOOK_URL", alertWebhookSentinel)
	h := startGateway(t)
	h.g.alertURL = srv.URL + "/?key=alert-secret-sentinel"
	h.g.clock = lease.Frozen{T: now}
	return h, srv
}

func insertQuarantinedAlert(t *testing.T, g *Gateway, device, resource, reason, detail string, since int64) {
	t.Helper()
	_, err := g.db.Exec(`INSERT INTO resource_states(device, resource, state, reason, since, lease_id, detail, updated_at)
		VALUES (?, ?, 'quarantined', ?, ?, ?, ?, ?)`, device, resource, reason, since, "lease-alert-1", detail, since)
	if err != nil {
		t.Fatal(err)
	}
}

type capturedWebhookRequest struct {
	method      string
	contentType string
	body        []byte
}

func assertWecomTextRequest(t *testing.T, method, contentType string, body []byte) string {
	t.Helper()
	if method != http.MethodPost {
		t.Errorf("method=%q want POST", method)
	}
	if contentType != "application/json" {
		t.Errorf("Content-Type=%q want application/json", contentType)
	}
	var outer map[string]json.RawMessage
	if err := json.Unmarshal(body, &outer); err != nil {
		t.Fatalf("invalid webhook JSON: %v body=%s", err, body)
	}
	if len(outer) != 2 {
		t.Fatalf("top-level JSON keys=%v want msgtype,text", outer)
	}
	var msg struct {
		MsgType string `json:"msgtype"`
		Text    struct {
			Content string `json:"content"`
		} `json:"text"`
	}
	if err := json.Unmarshal(body, &msg); err != nil {
		t.Fatal(err)
	}
	if msg.MsgType != "text" || msg.Text.Content == "" {
		t.Fatalf("webhook message=%+v", msg)
	}
	var text map[string]json.RawMessage
	if err := json.Unmarshal(outer["text"], &text); err != nil || len(text) != 1 {
		t.Fatalf("text object=%s err=%v want only content", outer["text"], err)
	}
	return msg.Text.Content
}

func TestQuarantineAlertsThresholdRepeatRecoveryAndPayload(t *testing.T) {
	var mu sync.Mutex
	var received []capturedWebhookRequest
	srvHandler := func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read webhook body: %v", err)
		}
		mu.Lock()
		received = append(received, capturedWebhookRequest{method: r.Method, contentType: r.Header.Get("Content-Type"), body: append([]byte(nil), body...)})
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"errcode":0,"errmsg":"ok"}`))
	}
	start := time.Unix(1_800_000_000, 0).UTC()
	h, srv := openAlertHarness(t, start.Add(14*time.Minute), srvHandler)
	defer srv.Close()
	readReceived := func() []capturedWebhookRequest {
		mu.Lock()
		defer mu.Unlock()
		return append([]capturedWebhookRequest(nil), received...)
	}
	detail := strings.Repeat("细", 205)
	for _, resource := range []string{"echo", "desktop:cua"} {
		if err := h.g.persistBootUnavailable(h.g.db, "mac-studio", resource, "boot-alert", "probe failed"); err != nil {
			t.Fatal(err)
		}
	}
	insertQuarantinedAlert(t, h.g, "mac-studio", "desktop:cua", "reclaim_failed", detail, start.Unix())

	h.g.scanQuarantineAlerts(t.Context())
	if got := len(readReceived()); got != 0 {
		t.Fatalf("14-minute quarantine sent %d messages", got)
	}
	h.g.clock = lease.Frozen{T: start.Add(15 * time.Minute)}
	h.g.scanQuarantineAlerts(t.Context())
	gotReceived := readReceived()
	if len(gotReceived) != 1 {
		t.Fatalf("at threshold messages=%d want 1", len(gotReceived))
	}
	content := assertWecomTextRequest(t, gotReceived[0].method, gotReceived[0].contentType, gotReceived[0].body)
	for _, want := range []string{"mac-studio", "desktop:cua", "reclaim_failed", "lease-alert-1", "先查 aru status 与证据包，确认后 aru admin device clear"} {
		if !strings.Contains(content, want) {
			t.Errorf("alert content missing %q: %s", want, content)
		}
	}
	if strings.Contains(content, "probe failed") {
		t.Fatalf("boot readiness masked the quarantine alert: %s", content)
	}
	if strings.Contains(content, srv.URL) || strings.Contains(content, h.url) || strings.Contains(content, h.admin) || strings.Contains(content, "alert-secret-sentinel") || strings.Contains(content, alertWebhookSentinel) {
		t.Fatalf("webhook URL or secret leaked in content: %s", content)
	}
	if strings.Count(content, "细") != 200 {
		t.Fatalf("detail runes=%d want 200", strings.Count(content, "细"))
	}

	h.g.clock = lease.Frozen{T: start.Add(74 * time.Minute)}
	h.g.scanQuarantineAlerts(t.Context())
	if got := len(readReceived()); got != 1 {
		t.Fatalf("59 minutes after first alert messages=%d want 1", got)
	}
	h.g.clock = lease.Frozen{T: start.Add(75 * time.Minute)}
	h.g.scanQuarantineAlerts(t.Context())
	if got := len(readReceived()); got != 2 {
		t.Fatalf("60 minutes after first alert messages=%d want 2", got)
	}
	if _, err := h.g.db.Exec(`DELETE FROM resource_states WHERE device = ? AND resource = ?`, "mac-studio", "desktop:cua"); err != nil {
		t.Fatal(err)
	}
	h.g.scanQuarantineAlerts(t.Context())
	gotReceived = readReceived()
	if len(gotReceived) != 3 {
		t.Fatalf("recovery messages=%d want 3", len(gotReceived))
	}
	recovery := assertWecomTextRequest(t, gotReceived[2].method, gotReceived[2].contentType, gotReceived[2].body)
	if !strings.Contains(recovery, "资源已恢复") || !strings.Contains(recovery, "mac-studio") {
		t.Fatalf("recovery content=%s", recovery)
	}
	h.g.scanQuarantineAlerts(t.Context())
	if got := len(readReceived()); got != 3 {
		t.Fatalf("recovered resource sent again: messages=%d", got)
	}
}

func TestQuarantineAlertFailuresAreLoggedAndRetriedOnNextScan(t *testing.T) {
	var requests int
	var requestMu sync.Mutex
	srvHandler := func(w http.ResponseWriter, r *http.Request) {
		requestMu.Lock()
		requests++
		requestNumber := requests
		requestMu.Unlock()
		switch requestNumber {
		case 1:
			http.Error(w, "failure body may contain credentials", http.StatusInternalServerError)
		case 2:
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"errcode":93000,"errmsg":"private remote detail"}`))
		default:
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"errcode":0,"errmsg":"ok"}`))
		}
	}
	start := time.Unix(1_800_000_000, 0).UTC()
	h, srv := openAlertHarness(t, start.Add(quarantineAlertThreshold), srvHandler)
	defer srv.Close()
	insertQuarantinedAlert(t, h.g, "mac-studio", "echo", "reclaim_failed", "detail", start.Unix())

	var logs bytes.Buffer
	oldOutput := log.Writer()
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(oldOutput) })
	for range 3 {
		h.g.scanQuarantineAlerts(t.Context())
	}
	requestMu.Lock()
	gotRequests := requests
	requestMu.Unlock()
	if gotRequests != 3 {
		t.Fatalf("requests=%d want failure retries then success", gotRequests)
	}
	gotLog := logs.String()
	for _, want := range []string{"alert-send-failed", "http_status_500", "errcode_93000"} {
		if !strings.Contains(gotLog, want) {
			t.Errorf("log missing %q: %s", want, gotLog)
		}
	}
	for _, secret := range []string{srv.URL, "alert-secret-sentinel", alertWebhookSentinel, "private remote detail", "failure body"} {
		if strings.Contains(gotLog, secret) {
			t.Errorf("log leaked %q: %s", secret, gotLog)
		}
	}
}

func TestAlertWebhookConfigurationDisabledAndInvalid(t *testing.T) {
	t.Setenv("ARU_ALERT_WEBHOOK_URL", "")
	var logs bytes.Buffer
	oldOutput := log.Writer()
	log.SetOutput(&logs)
	g, err := Open(t.TempDir(), nil)
	log.SetOutput(oldOutput)
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()
	if g.alertStop != nil || g.alertURL != "" {
		t.Fatalf("disabled alert scanner state: stop=%v url configured=%t", g.alertStop, g.alertURL != "")
	}
	if strings.Contains(logs.String(), "alert-disabled") {
		t.Fatalf("Open-only path logged alert-disabled: %s", logs.String())
	}

	t.Setenv("ARU_ALERT_WEBHOOK_URL", alertWebhookSentinel)
	var configuredLogs bytes.Buffer
	log.SetOutput(&configuredLogs)
	configured, err := Open(t.TempDir(), nil)
	log.SetOutput(oldOutput)
	if err != nil {
		t.Fatal(err)
	}
	defer configured.Close()
	if configured.alertStop != nil || configured.alertURL == "" {
		t.Fatalf("configured Open-only alert state: stop=%v url configured=%t", configured.alertStop, configured.alertURL != "")
	}
	if strings.Contains(configuredLogs.String(), "alert-disabled") {
		t.Fatalf("configured Open-only path logged alert-disabled: %s", configuredLogs.String())
	}

	for _, invalid := range []string{"not a url", "http://wecom.example.invalid/hook", "https://user@wecom.example.invalid/hook"} {
		t.Run(fmt.Sprintf("invalid_%d", len(invalid)), func(t *testing.T) {
			t.Setenv("ARU_ALERT_WEBHOOK_URL", invalid)
			_, err := Open(t.TempDir(), nil)
			if err == nil || strings.Contains(err.Error(), invalid) {
				t.Fatalf("Open error=%v want safe invalid-URL error", err)
			}
		})
	}
}

func TestAdminAlertTestCommandUsesRealAdminEndpointAndWebhook(t *testing.T) {
	var requests int
	var lastRequest capturedWebhookRequest
	var mu sync.Mutex
	fail := false
	srvHandler := func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read webhook: %v", err)
		}
		mu.Lock()
		requests++
		lastRequest = capturedWebhookRequest{method: r.Method, contentType: r.Header.Get("Content-Type"), body: append([]byte(nil), body...)}
		failRequest := fail
		mu.Unlock()
		if failRequest {
			http.Error(w, "not exposed", http.StatusBadGateway)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"errcode":0,"errmsg":"ok"}`))
	}
	h, srv := openAlertHarness(t, time.Unix(1_800_000_000, 0), srvHandler)
	defer srv.Close()
	readWebhook := func() (int, capturedWebhookRequest) {
		mu.Lock()
		defer mu.Unlock()
		return requests, lastRequest
	}
	var op *client.Op
	for _, candidate := range client.Table() {
		if candidate.Name == "admin.alert.test" {
			copy := candidate
			op = &copy
			break
		}
	}
	if op == nil {
		t.Fatal("admin.alert.test operation missing")
	}
	var stdout bytes.Buffer
	if err := op.Run(&client.Env{Gateway: h.url, Token: h.admin, Stdout: &stdout}, nil); err != nil {
		t.Fatal(err)
	}
	gotRequests, gotRequest := readWebhook()
	if stdout.String() != "{\"ok\":true}\n" || gotRequests != 1 {
		t.Fatalf("stdout=%q webhook requests=%d", stdout.String(), gotRequests)
	}
	content := assertWecomTextRequest(t, gotRequest.method, gotRequest.contentType, gotRequest.body)
	if !strings.Contains(content, "测试消息") || strings.Contains(content, srv.URL) || strings.Contains(content, h.url) || strings.Contains(content, h.admin) || strings.Contains(content, "alert-secret-sentinel") {
		t.Fatalf("test message content=%q", content)
	}

	agent := h.createAgent(t)
	h.do(t, agent, http.MethodPost, "/v1/admin/alert/test", nil, http.StatusUnauthorized)
	if got, _ := readWebhook(); got != 1 {
		t.Fatalf("non-admin request reached webhook: requests=%d", got)
	}

	mu.Lock()
	fail = true
	mu.Unlock()
	stdout.Reset()
	err := op.Run(&client.Env{Gateway: h.url, Token: h.admin, Stdout: &stdout}, nil)
	if err == nil || !strings.Contains(err.Error(), "502") || strings.Contains(err.Error(), srv.URL) || strings.Contains(err.Error(), "alert-secret-sentinel") {
		t.Fatalf("failed command error=%v", err)
	}
	if got, _ := readWebhook(); got != 2 {
		t.Fatalf("failed selftest webhook requests=%d want 2", got)
	}
}

func TestAdminAlertTestUnconfiguredReturnsExplicitError(t *testing.T) {
	t.Setenv("ARU_ALERT_WEBHOOK_URL", "")
	h := startGateway(t)
	body := h.do(t, h.admin, http.MethodPost, "/v1/admin/alert/test", nil, http.StatusBadRequest)
	var response proto.Error
	if err := json.Unmarshal(body, &response); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(response.Message, "not configured") {
		t.Fatalf("unconfigured alert response=%+v", response)
	}
}
