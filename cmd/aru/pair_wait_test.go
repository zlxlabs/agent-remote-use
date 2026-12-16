package main

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/zlxlabs/agent-remote-use/client"
	"github.com/zlxlabs/agent-remote-use/internal/tlspin"
	"github.com/zlxlabs/agent-remote-use/proto"
)

func TestPairWaitConnectedDesktopStates(t *testing.T) {
	dir := t.TempDir()
	admin := strings.TrimSpace(string(runCLI(t, aruBin, "gateway", "init", "--data-dir", dir)))
	gw, pin, _ := startGatewayTLS(t, dir)
	agentID, _ := e2eAgent(t, gw, pin, admin)
	const device = "pair-desktop-state"
	id, _ := e2eCreateRedeemApprove(t, gw, pin, admin, agentID, device)
	token := e2eCollect(t, gw, pin, id, "sess-e2e")
	conn := e2ePairingHello(t, gw, pin, token, device, "boot-desktop")
	defer conn.CloseNow()
	api := &client.Client{Gateway: gw, Token: admin, Pin: pin}
	for _, state := range []string{proto.DevicePermissionMissing, proto.DeviceLocked, proto.DeviceToolUnavailable, proto.DeviceOnline} {
		t.Run(state, func(t *testing.T) {
			sendE2E(t, conn, proto.WSMessage{Type: proto.WSDeviceStatus, Status: state})
			pairWaitForReportedState(t, api, device, state)
			now := time.Unix(100, 0)
			_, gotState, err := waitForApprovedDevice(api, device, func() time.Time { return now }, func(d time.Duration) { now = now.Add(d) })
			if err != nil || gotState != state || now != time.Unix(100, 0) {
				t.Fatalf("state %s: elapsed %s, error %v", state, now.Sub(time.Unix(100, 0)), err)
			}
			payload := fetchPairWaitStatusPayload(t, gw, pin, admin)
			displayAPI := pairWaitTestClient(t, func(req *http.Request) (*http.Response, error) {
				if req.URL.Path == "/v1/admin/pairings/approve" {
					return pairWaitResponse([]byte(`{}`)), nil
				}
				return pairWaitResponse(payload), nil
			})
			read, write, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			previous := os.Stdout
			os.Stdout = write
			code := confirmPairing(displayAPI, pairingInfo{PairingID: id, DeviceName: device, OfferedResources: []string{"echo"}}, agentID, controlConfigFile{}, "", true, bufio.NewReader(strings.NewReader("y\n")))
			os.Stdout = previous
			write.Close()
			output, err := io.ReadAll(read)
			read.Close()
			if err != nil || code != 0 || !strings.Contains(string(output), "下一步：aru doctor --device "+device+" --test") || (state != proto.DeviceOnline && !strings.Contains(string(output), "当前状态："+state)) || (state == proto.DeviceOnline && strings.Contains(string(output), "当前状态：")) {
				t.Fatalf("code=%d output=%s error=%v", code, output, err)
			}
		})
	}
}

func pairWaitForReportedState(t *testing.T, api *client.Client, device, state string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		var status struct {
			Devices []struct {
				Name   string `json:"name"`
				Status string `json:"status"`
			} `json:"devices"`
		}
		if err := api.Do("GET", "/v1/status", nil, &status); err != nil {
			t.Fatal(err)
		}
		for _, d := range status.Devices {
			if d.Name == device && d.Status == state {
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("gateway did not persist %s", state)
		}
	}
}

func TestWaitForApprovedDevice(t *testing.T) {
	const deviceName = "pair-wait-device"
	offlinePayload, onlinePayload := pairWaitStatusPayloads(t, deviceName)

	t.Run("online", func(t *testing.T) {
		responses := [][]byte{offlinePayload, onlinePayload}
		var now = time.Unix(100, 0)
		calls := 0
		sleeps := 0
		api := pairWaitTestClient(t, func(*http.Request) (*http.Response, error) {
			if calls == len(responses) {
				t.Fatalf("unexpected status request %d", calls+1)
			}
			body := responses[calls]
			calls++
			return pairWaitResponse(body), nil
		})
		resources, _, err := waitForApprovedDevice(api, deviceName, func() time.Time { return now }, func(interval time.Duration) {
			if interval != pairPollInterval {
				t.Fatalf("poll interval=%s, want %s", interval, pairPollInterval)
			}
			sleeps++
			now = now.Add(interval)
		})
		if err != nil {
			t.Fatalf("waitForApprovedDevice()=(%d,%v), want online", resources, err)
		}
		if calls != 2 || sleeps != 1 {
			t.Fatalf("status calls=%d sleeps=%d, want 2 calls and 1 sleep", calls, sleeps)
		}
		var actual struct {
			Devices []struct {
				Name      string            `json:"name"`
				Resources []json.RawMessage `json:"resources"`
			} `json:"devices"`
		}
		if err := json.Unmarshal(onlinePayload, &actual); err != nil {
			t.Fatal(err)
		}
		wantResources := -1
		for _, device := range actual.Devices {
			if device.Name == deviceName {
				wantResources = len(device.Resources)
			}
		}
		if resources != wantResources {
			t.Fatalf("resource count=%d, want actual gateway fixture count %d", resources, wantResources)
		}
	})

	t.Run("timeout", func(t *testing.T) {
		now := time.Unix(200, 0)
		calls := 0
		api := pairWaitTestClient(t, func(*http.Request) (*http.Response, error) {
			calls++
			return pairWaitResponse(offlinePayload), nil
		})
		resources, _, err := waitForApprovedDevice(api, deviceName, func() time.Time { return now }, func(interval time.Duration) {
			if interval <= 0 || interval > pairPollInterval {
				t.Fatalf("timeout sleep interval=%s, want within (0,%s]", interval, pairPollInterval)
			}
			now = now.Add(interval)
		})
		wantTimeout := "pair-device-not-online: " + deviceName + " 批准成功，但 60 秒内节点未连上网关（最后状态：offline）\n请到目标机执行 aru doctor 查看节点服务与网关连通性"
		if err == nil || err.Error() != wantTimeout || resources != 0 {
			t.Fatalf("waitForApprovedDevice()=(%d,%v), want timeout error %q", resources, err, wantTimeout)
		}
		if elapsed := now.Sub(time.Unix(200, 0)); elapsed != pairOnlineTimeout {
			t.Fatalf("wait elapsed=%s, want %s", elapsed, pairOnlineTimeout)
		}
		if calls != int(pairOnlineTimeout/pairPollInterval) {
			t.Fatalf("status calls=%d, want one request per interval within the 60-second limit", calls)
		}
	})

	for _, state := range []string{proto.DeviceOffline, proto.DeviceDisabled, proto.DeviceVersionMismatch} {
		t.Run("timeout-"+state, func(t *testing.T) {
			payload := bytes.Replace(offlinePayload, []byte(`"status":"`+proto.DeviceOffline+`"`), []byte(`"status":"`+state+`"`), 1)
			now := time.Unix(100, 0)
			api := pairWaitTestClient(t, func(*http.Request) (*http.Response, error) { return pairWaitResponse(payload), nil })
			_, _, err := waitForApprovedDevice(api, deviceName, func() time.Time { return now }, func(d time.Duration) { now = now.Add(d) })
			if err == nil || !strings.Contains(err.Error(), "最后状态："+state) || now.Sub(time.Unix(100, 0)) != pairOnlineTimeout {
				t.Fatalf("state=%s err=%v elapsed=%s", state, err, now.Sub(time.Unix(100, 0)))
			}
		})
	}

	t.Run("status request error", func(t *testing.T) {
		wantErr := errors.New("status connection refused")
		calls := 0
		api := pairWaitTestClient(t, func(*http.Request) (*http.Response, error) {
			calls++
			return nil, wantErr
		})
		_, _, err := waitForApprovedDevice(api, deviceName, time.Now, func(time.Duration) {
			t.Fatal("status request error must not be retried")
		})
		if !errors.Is(err, wantErr) || calls != 1 {
			t.Fatalf("waitForApprovedDevice() error=%v calls=%d, want original error once", err, calls)
		}
	})
}

func pairWaitStatusPayloads(t *testing.T, deviceName string) ([]byte, []byte) {
	t.Helper()
	dir := t.TempDir()
	admin := strings.TrimSpace(string(runCLI(t, aruBin, "gateway", "init", "--data-dir", dir)))
	gatewayURL, pin, _ := startGatewayTLS(t, dir)
	agentID, _ := e2eAgent(t, gatewayURL, pin, admin)
	pairingID, _ := e2eCreateRedeemApprove(t, gatewayURL, pin, admin, agentID, deviceName)
	nodeToken := e2eCollect(t, gatewayURL, pin, pairingID, "sess-e2e")
	nodeCmd := exec.Command(aruBin, "node", "run", "--gateway", gatewayURL, "--gateway-pin", pin,
		"--token", nodeToken, "--device", deviceName, "--enable-echo", "--data-dir", t.TempDir())
	startAndWait(t, nodeCmd, "connected boot_id=")
	waitStatusTLS(t, gatewayURL, admin, pin, deviceName, "online")
	onlinePayload := fetchPairWaitStatusPayload(t, gatewayURL, pin, admin)
	if err := syscall.Kill(-nodeCmd.Process.Pid, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	if _, err := nodeCmd.Process.Wait(); err != nil {
		t.Fatal(err)
	}
	waitStatusTLS(t, gatewayURL, admin, pin, deviceName, "offline")
	offlinePayload := fetchPairWaitStatusPayload(t, gatewayURL, pin, admin)
	return offlinePayload, onlinePayload
}

func fetchPairWaitStatusPayload(t *testing.T, gatewayURL, pin, adminToken string) []byte {
	t.Helper()
	httpClient, err := tlspin.PinnedHTTPClient(gatewayURL, pin, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	request, err := http.NewRequest(http.MethodGet, gatewayURL+"/v1/status", nil)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer "+adminToken)
	response, err := httpClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("GET /v1/status status=%d", response.StatusCode)
	}
	payload, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	return payload
}

type pairWaitRoundTripper func(*http.Request) (*http.Response, error)

func (rt pairWaitRoundTripper) RoundTrip(request *http.Request) (*http.Response, error) {
	return rt(request)
}

func pairWaitTestClient(t *testing.T, roundTrip pairWaitRoundTripper) *client.Client {
	t.Helper()
	return &client.Client{
		Gateway: "https://pair-wait.test",
		Token:   "admin-token",
		HTTP:    &http.Client{Transport: roundTrip},
	}
}

func pairWaitResponse(payload []byte) *http.Response {
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     make(http.Header),
		Body:       io.NopCloser(bytes.NewReader(payload)),
	}
}

func TestReplacementWaitDoesNotAcceptOldOnlineNode(t *testing.T) {
	dir := t.TempDir()
	admin := strings.TrimSpace(string(runCLI(t, aruBin, "gateway", "init", "--data-dir", dir)))
	gatewayURL, pin, _ := startGatewayTLS(t, dir)
	agentID, _ := e2eAgent(t, gatewayURL, pin, admin)
	const device = "replace-wait"
	raw := runCLI(t, aruBin, "admin", "device", "add", "--name", device, "--gateway", gatewayURL, "--token", admin, "--gateway-pin", pin)
	var added struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(raw, &added); err != nil || added.Token == "" {
		t.Fatalf("device add: %v", err)
	}
	old := e2ePairingHello(t, gatewayURL, pin, added.Token, device, "boot-old")
	defer old.CloseNow()
	raw = runCLI(t, aruBin, "admin", "pairing", "create", "--grant-token-id", agentID, "--replace-device", device, "--gateway", gatewayURL, "--token", admin, "--gateway-pin", pin)
	var created struct {
		PairingID string `json:"pairing_id"`
		Secret    string `json:"secret"`
	}
	if err := json.Unmarshal(raw, &created); err != nil {
		t.Fatal(err)
	}
	body, status := pairPOSTPinned(t, gatewayURL, pin, "/v1/pair/redeem", map[string]any{"pairing_id": created.PairingID, "secret": created.Secret, "session_key": "replace-session", "device_name": device, "platform": "linux", "offered_resources": []string{"echo"}})
	if status != http.StatusOK {
		t.Fatalf("redeem: %d %s", status, body)
	}
	runCLI(t, aruBin, "admin", "pairing", "approve", "--pairing-id", created.PairingID, "--gateway", gatewayURL, "--token", admin, "--gateway-pin", pin)
	candidate := e2eCollect(t, gatewayURL, pin, created.PairingID, "replace-session")
	api := &client.Client{Gateway: gatewayURL, Token: admin, Pin: pin}
	now := time.Unix(100, 0)
	_, _, err := waitForReplacement(api, created.PairingID, device, func() time.Time { return now }, func(d time.Duration) { now = now.Add(d) })
	if err == nil || !strings.Contains(err.Error(), "pair-replace-not-switched") {
		t.Fatalf("old online node accepted as replacement: %v", err)
	}
	old.CloseNow()
	restarted := e2ePairingHello(t, gatewayURL, pin, added.Token, device, "boot-restarted")
	defer restarted.CloseNow()
	now = time.Unix(100, 0)
	_, _, err = waitForReplacement(api, created.PairingID, device, func() time.Time { return now }, func(d time.Duration) { now = now.Add(d) })
	if err == nil || !strings.Contains(err.Error(), "pair-replace-not-switched") {
		t.Fatalf("old node restart accepted as replacement: %v", err)
	}
	sendE2E(t, restarted, proto.WSMessage{Type: proto.WSDeviceStatus, Status: proto.DevicePermissionMissing})
	pairWaitForReportedState(t, api, device, proto.DevicePermissionMissing)
	now = time.Unix(100, 0)
	_, _, err = waitForReplacement(api, created.PairingID, device, func() time.Time { return now }, func(d time.Duration) { now = now.Add(d) })
	if err == nil || !strings.Contains(err.Error(), "pair-replace-not-switched") {
		t.Fatalf("old node accepted: %v", err)
	}
	restarted.CloseNow()
	pairWaitForReportedState(t, api, device, proto.DeviceOffline)
	connected := e2ePairingHello(t, gatewayURL, pin, candidate, device, "boot-new")
	defer connected.CloseNow()
	sendE2E(t, connected, proto.WSMessage{Type: proto.WSDeviceStatus, Status: proto.DevicePermissionMissing})
	pairWaitForReportedState(t, api, device, proto.DevicePermissionMissing)
	now = time.Unix(100, 0)
	_, state, err := waitForReplacement(api, created.PairingID, device, func() time.Time { return now }, func(time.Duration) { t.Fatal("connected replacement must return immediately") })
	if err != nil || state != proto.DevicePermissionMissing {
		t.Fatalf("replacement state=%s err=%v", state, err)
	}
	sendE2E(t, connected, proto.WSMessage{Type: proto.WSDeviceStatus, Status: proto.DeviceOnline})
	pairWaitForReportedState(t, api, device, proto.DeviceOnline)
	now = time.Unix(100, 0)
	if _, _, err := waitForReplacement(api, created.PairingID, device, func() time.Time { return now }, func(d time.Duration) { now = now.Add(d) }); err != nil {
		t.Fatalf("current online replacement: %v", err)
	}
	connected.CloseNow()
	waitStatusTLS(t, gatewayURL, admin, pin, device, "offline")
	now = time.Unix(100, 0)
	_, _, err = waitForReplacement(api, created.PairingID, device, func() time.Time { return now }, func(d time.Duration) { now = now.Add(d) })
	if err == nil || !strings.Contains(err.Error(), "pair-device-not-online") {
		t.Fatalf("consumed offline replacement: %v", err)
	}
	connected = e2ePairingHello(t, gatewayURL, pin, candidate, device, "boot-new-again")
	defer connected.CloseNow()
	raw = runCLI(t, aruBin, "admin", "pairing", "create", "--grant-token-id", agentID, "--replace-device", device, "--gateway", gatewayURL, "--token", admin, "--gateway-pin", pin)
	var second struct {
		PairingID string `json:"pairing_id"`
		Secret    string `json:"secret"`
	}
	if err := json.Unmarshal(raw, &second); err != nil {
		t.Fatal(err)
	}
	body, status = pairPOSTPinned(t, gatewayURL, pin, "/v1/pair/redeem", map[string]any{"pairing_id": second.PairingID, "secret": second.Secret, "session_key": "second-session", "device_name": device, "platform": "linux", "offered_resources": []string{"echo"}})
	if status != http.StatusOK {
		t.Fatalf("second redeem: %d %s", status, body)
	}
	runCLI(t, aruBin, "admin", "pairing", "approve", "--pairing-id", second.PairingID, "--gateway", gatewayURL, "--token", admin, "--gateway-pin", pin)
	secondToken := e2eCollect(t, gatewayURL, pin, second.PairingID, "second-session")
	secondConn := e2ePairingHello(t, gatewayURL, pin, secondToken, device, "boot-second")
	defer secondConn.CloseNow()
	now = time.Unix(100, 0)
	_, _, err = waitForReplacement(api, created.PairingID, device, func() time.Time { return now }, func(time.Duration) { t.Fatal("superseded must fail immediately") })
	if err == nil || !strings.Contains(err.Error(), "pair-replace-superseded") {
		t.Fatalf("superseded: %v", err)
	}
	raw = runCLI(t, aruBin, "admin", "pairing", "list", "--gateway", gatewayURL, "--token", admin, "--gateway-pin", pin)
	for _, secret := range []string{candidate, secondToken, created.Secret, second.Secret, "node_token_id", "secret_hash", "session_key_hash"} {
		if bytes.Contains(raw, []byte(secret)) {
			t.Fatal("pairing list exposed credential material")
		}
	}
	var listed pairingListResponse
	if err := json.Unmarshal(raw, &listed); err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, pairing := range listed.Pairings {
		seen[pairing.PairingID] = true
		if pairing.PairingID == created.PairingID && (pairing.CredentialCurrent == nil || *pairing.CredentialCurrent || pairing.DeviceStatus == nil || *pairing.DeviceStatus != "online") {
			t.Fatalf("superseded listing: %+v", pairing)
		}
		if pairing.PairingID == second.PairingID && (pairing.CredentialCurrent == nil || !*pairing.CredentialCurrent || pairing.DeviceStatus == nil || *pairing.DeviceStatus != "online") {
			t.Fatalf("current listing: %+v", pairing)
		}
	}
	if !seen[created.PairingID] || !seen[second.PairingID] {
		t.Fatal("consumed pairings missing from list")
	}
	currentID := e2eDeviceTokenID(t, dir, device)
	for _, token := range []string{candidate, secondToken, created.Secret, second.Secret} {
		hash := sha256.Sum256([]byte(token))
		if bytes.Contains(raw, []byte(hex.EncodeToString(hash[:]))) {
			t.Fatal("pairing list exposed a credential hash")
		}
	}
	if bytes.Contains(raw, []byte(currentID)) {
		t.Fatal("pairing list exposed node token ID")
	}
	legacy := pairWaitTestClient(t, func(*http.Request) (*http.Response, error) {
		return pairWaitResponse([]byte(`{"pairings":[{"pairing_id":"legacy","state":"approved"}]}`)), nil
	})
	_, _, err = waitForReplacement(legacy, "legacy", device, time.Now, func(time.Duration) { t.Fatal("legacy gateway must fail immediately") })
	if err == nil || !strings.Contains(err.Error(), "pair-replace-version-mismatch") {
		t.Fatalf("legacy gateway: %v", err)
	}
	hc, err := tlspin.PinnedHTTPClient(gatewayURL, pin, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	transport := hc.Transport
	hc.Transport = pairWaitRoundTripper(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == "/v1/status" {
			return nil, errors.New("status unavailable")
		}
		return transport.RoundTrip(req)
	})
	api.HTTP = hc
	if count, _, err := waitForReplacement(api, second.PairingID, device, time.Now, func(time.Duration) { t.Fatal("current replacement should succeed") }); err != nil || count != -1 {
		t.Fatalf("status display failure: count=%d error=%v", count, err)
	}
}
