package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/zlxlabs/agent-remote-use/lease"
	"github.com/zlxlabs/agent-remote-use/proto"
)

const (
	quarantineAlertThreshold = 15 * time.Minute
	quarantineAlertRepeat    = 60 * time.Minute
	quarantineAlertInterval  = time.Minute
)

type alertKey struct {
	device   string
	resource string
	since    int64
}

type alertedResource struct {
	lastSent time.Time
	state    resourceStateRow
}

type wecomTextMessage struct {
	MsgType string `json:"msgtype"`
	Text    struct {
		Content string `json:"content"`
	} `json:"text"`
}

func alertWebhookFromEnv() (string, error) {
	value := os.Getenv("ARU_ALERT_WEBHOOK_URL")
	if value == "" {
		return "", nil
	}
	u, err := url.Parse(value)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.Fragment != "" || strings.TrimSpace(value) != value {
		return "", errors.New("ARU_ALERT_WEBHOOK_URL must be a valid https URL")
	}
	return value, nil
}

func (g *Gateway) startAlertScanner() {
	if g.alertStop != nil {
		return
	}
	stop := make(chan struct{})
	done := make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	g.alertStop = stop
	g.alertDone = done
	g.alertCancel = cancel
	go func() {
		defer close(done)
		ticker := time.NewTicker(quarantineAlertInterval)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				g.scanQuarantineAlerts(ctx)
			}
		}
	}()
}

func (g *Gateway) stopAlertScanner() {
	if g.alertStop == nil {
		return
	}
	close(g.alertStop)
	g.alertStop = nil
	g.alertCancel()
	g.alertCancel = nil
	<-g.alertDone
	g.alertDone = nil
}

// scanQuarantineAlerts snapshots the database under g.mu, then performs all HTTP
// sends after releasing g.mu. The separate alertMu serializes memory transitions.
func (g *Gateway) scanQuarantineAlerts(ctx context.Context) {
	g.mu.Lock()
	rows, err := g.db.Query(`SELECT device, resource, state, reason, since, lease_id, detail
		FROM resource_states WHERE state = ? ORDER BY device, resource`, lease.StateQuarantined)
	if err != nil {
		g.mu.Unlock()
		proto.Log("-", "-", "-", "alert-scan-failed reason=database_query_failed")
		return
	}
	var states []resourceStateRow
	for rows.Next() {
		var state resourceStateRow
		if err := rows.Scan(&state.Device, &state.Resource, &state.State, &state.Reason, &state.Since, &state.LeaseID, &state.Detail); err != nil {
			_ = rows.Close()
			g.mu.Unlock()
			proto.Log("-", "-", "-", "alert-scan-failed reason=database_scan_failed")
			return
		}
		states = append(states, state)
	}
	rowsErr := rows.Err()
	_ = rows.Close()
	g.mu.Unlock()
	if rowsErr != nil {
		proto.Log("-", "-", "-", "alert-scan-failed reason=database_scan_failed")
		return
	}
	if ctx.Err() != nil {
		return
	}

	now := g.clock.Now().UTC()
	active := make(map[alertKey]bool, len(states))
	for _, state := range states {
		active[alertKey{device: state.Device, resource: state.Resource, since: state.Since}] = true
	}
	g.alertMu.Lock()
	defer g.alertMu.Unlock()
	for key, previouslyAlerted := range g.alerted {
		if ctx.Err() != nil {
			return
		}
		if active[key] {
			continue
		}
		// sendAlert logs failures; recovery still clears memory as specified.
		_ = g.sendAlert(ctx, key.device, key.resource, quarantineAlertContent(previouslyAlerted.state, now, true))
		delete(g.alerted, key)
	}
	for _, state := range states {
		if ctx.Err() != nil {
			return
		}
		key := alertKey{device: state.Device, resource: state.Resource, since: state.Since}
		started := time.Unix(state.Since, 0).UTC()
		if now.Sub(started) < quarantineAlertThreshold {
			continue
		}
		previous, exists := g.alerted[key]
		if exists && now.Sub(previous.lastSent) < quarantineAlertRepeat {
			continue
		}
		if err := g.sendAlert(ctx, state.Device, state.Resource, quarantineAlertContent(state, now, false)); err == nil {
			g.alerted[key] = alertedResource{lastSent: now, state: state}
		}
	}
}

func quarantineAlertContent(state resourceStateRow, now time.Time, recovered bool) string {
	started := time.Unix(state.Since, 0).UTC()
	elapsed := now.Sub(started).Round(time.Second)
	detail := []rune(state.Detail)
	if len(detail) > 200 {
		detail = detail[:200]
	}
	status := "资源已隔离"
	if recovered {
		status = "资源已恢复"
	}
	return fmt.Sprintf("%s\n设备：%s\n资源：%s\n隔离原因：%s\n隔离开始时间：%s\n已持续多久：%s\nlease_id：%s\ndetail：%s\n处理提示：先查 aru status 与证据包，确认后 aru admin device clear",
		status, state.Device, state.Resource, state.Reason, started.Format(time.RFC3339), elapsed, state.LeaseID, string(detail))
}

func (g *Gateway) sendAlert(ctx context.Context, device, resource, content string) error {
	message := wecomTextMessage{MsgType: "text"}
	message.Text.Content = content
	body, err := json.Marshal(message)
	if err != nil {
		return errors.New("alert message encoding failed")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, g.alertURL, bytes.NewReader(body))
	if err != nil {
		err = errors.New("alert webhook request failed")
		proto.Log("-", "-", device, "alert-send-failed resource="+resource+" reason="+err.Error())
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
	if err != nil {
		err = errors.New("alert webhook request failed")
		proto.Log("-", "-", device, "alert-send-failed resource="+resource+" reason="+err.Error())
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		err = fmt.Errorf("alert webhook HTTP status %d", resp.StatusCode)
		proto.Log("-", "-", device, "alert-send-failed resource="+resource+" reason=http_status_"+fmt.Sprint(resp.StatusCode))
		return err
	}
	responseBody, err := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	if err != nil {
		err = errors.New("alert webhook response read failed")
		proto.Log("-", "-", device, "alert-send-failed resource="+resource+" reason=response_read_failed")
		return err
	}
	var result struct {
		ErrCode *int `json:"errcode"`
	}
	if err := json.Unmarshal(responseBody, &result); err != nil || result.ErrCode == nil {
		err = errors.New("alert webhook response is invalid")
		proto.Log("-", "-", device, "alert-send-failed resource="+resource+" reason=invalid_response")
		return err
	}
	if *result.ErrCode != 0 {
		err = fmt.Errorf("alert webhook errcode %d", *result.ErrCode)
		proto.Log("-", "-", device, "alert-send-failed resource="+resource+" reason=errcode_"+fmt.Sprint(*result.ErrCode))
		return err
	}
	return nil
}

func (g *Gateway) testAlert(ctx context.Context) error {
	if g.alertURL == "" {
		return errors.New("alert webhook is not configured")
	}
	return g.sendAlert(ctx, "-", "-", "aru 告警通道测试消息")
}

