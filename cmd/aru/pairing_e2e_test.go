package main

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/zlxlabs/agent-remote-use/client"
	"github.com/zlxlabs/agent-remote-use/internal/tlspin"
	"github.com/zlxlabs/agent-remote-use/proto"
	_ "modernc.org/sqlite"
)

func TestE2EPairReplaceWaitsForCredentialCutover(t *testing.T) {
	for _, release := range []bool{false, true} {
		t.Run(fmt.Sprintf("release=%t", release), func(t *testing.T) {
			dir := t.TempDir()
			admin := strings.TrimSpace(string(runCLI(t, aruBin, "gateway", "init", "--data-dir", dir)))
			gwURL, pin, _ := startGatewayTLS(t, dir)
			agentID, agentToken := e2eAgent(t, gwURL, pin, admin)
			const device = "replace-wait"
			var old struct {
				Token string `json:"token"`
			}
			if err := json.Unmarshal(runCLI(t, aruBin, "admin", "device", "add", "--name", device, "--gateway", gwURL, "--token", admin, "--gateway-pin", pin), &old); err != nil {
				t.Fatal(err)
			}
			runCLI(t, aruBin, "admin", "token", "grant", "--id", agentID, "--resources", device+":echo", "--gateway", gwURL, "--token", admin, "--gateway-pin", pin)
			oldNode := exec.Command(aruBin, "node", "run", "--gateway", gwURL, "--token", old.Token, "--device", device, "--gateway-pin", pin, "--data-dir", t.TempDir(), "--enable-echo")
			oldID := e2eDeviceTokenID(t, dir, device)
			startAndWait(t, oldNode, "connected boot_id=")
			waitStatusTLS(t, gwURL, admin, pin, device, "online")
			if err := os.WriteFile(filepath.Join(dir, "agent.token"), []byte(agentToken), 0600); err != nil {
				t.Fatal(err)
			}
			listen, err := json.Marshal(controlListenFile{Listen: []string{"127.0.0.1:8443"}, Addrs: []string{gwURL}})
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "listen.json"), listen, 0600); err != nil {
				t.Fatal(err)
			}
			configRoot := t.TempDir()
			t.Setenv("XDG_CONFIG_HOME", configRoot)
			if err := writeControlConfig(filepath.Join(configRoot, "aru", "config.json"), controlConfigFile{Gateway: gwURL, GatewayPin: pin, TokenFile: filepath.Join(dir, "agent.token")}); err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command("script", "-q", "-e", "-f", "-c", shellQuote(aruBin)+" pair --replace "+device+" --data-dir "+shellQuote(dir), "/dev/null")
			cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
			stdin, err := cmd.StdinPipe()
			if err != nil {
				t.Fatal(err)
			}
			stdout, err := cmd.StdoutPipe()
			if err != nil {
				t.Fatal(err)
			}
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) })
			lines := make(chan string, 64)
			go func() {
				scanner := bufio.NewScanner(stdout)
				for scanner.Scan() {
					lines <- scanner.Text()
				}
				close(lines)
			}()
			inviteLine := waitPairOutput(t, lines, "aru1:")
			invite, err := client.DecodeInvite(strings.TrimSpace(inviteLine))
			if err != nil {
				t.Fatal(err)
			}
			_, status := pairPOSTPinned(t, gwURL, pin, "/v1/pair/redeem", map[string]any{"pairing_id": invite.PairingID, "secret": invite.Secret, "session_key": "replace-wait-session", "device_name": device, "platform": "linux", "offered_resources": []string{"echo"}})
			if status != http.StatusOK {
				t.Fatalf("redeem status=%d", status)
			}
			waitPairOutput(t, lines, "批准替换设备")
			if _, err := stdin.Write([]byte("y\n")); err != nil {
				t.Fatal(err)
			}
			waitPairOutput(t, lines, "已批准设备")
			newToken := e2eCollect(t, gwURL, pin, invite.PairingID, "replace-wait-session")
			if err := syscall.Kill(-oldNode.Process.Pid, syscall.SIGKILL); err != nil {
				t.Fatal(err)
			}
			if _, err := oldNode.Process.Wait(); err != nil {
				t.Fatal(err)
			}
			waitStatusTLS(t, gwURL, admin, pin, device, "offline")
			restarted := exec.Command(aruBin, "node", "run", "--gateway", gwURL, "--token", old.Token, "--device", device, "--gateway-pin", pin, "--data-dir", t.TempDir(), "--enable-echo")
			startAndWait(t, restarted, "connected boot_id=")
			waitStatusTLS(t, gwURL, admin, pin, device, "online")
			if release {
				select {
				case line, ok := <-lines:
					if !ok || strings.Contains(line, "节点已连接") {
						t.Fatalf("premature exit or success: %q", line)
					}
				default:
				}
				newNode := exec.Command(aruBin, "node", "run", "--gateway", gwURL, "--token", newToken, "--device", device, "--gateway-pin", pin, "--data-dir", t.TempDir(), "--enable-echo")
				startAndWait(t, newNode, "connected boot_id=")
			}
			var output strings.Builder
			for line := range lines {
				output.WriteString(line + "\n")
			}
			err = cmd.Wait()
			api := &client.Client{Gateway: gwURL, Token: admin, Pin: pin}
			var listed struct {
				Pairings []map[string]any `json:"pairings"`
			}
			if err := api.Do("GET", "/v1/admin/pairings?pairing_id="+invite.PairingID, nil, &listed); err != nil {
				t.Fatal(err)
			}
			wantState := "approved"
			if release {
				wantState = "consumed"
			}
			if len(listed.Pairings) != 1 || listed.Pairings[0]["pairing_id"] != invite.PairingID || listed.Pairings[0]["state"] != wantState {
				t.Fatalf("targeted pairing=%v", listed.Pairings)
			}
			for _, key := range []string{"secret", "secret_hash", "session_key_hash", "node_token", "node_token_id"} {
				if _, ok := listed.Pairings[0][key]; ok {
					t.Fatalf("targeted pairing exposes %s", key)
				}
			}
			var missing pairingListResponse
			if err := api.Do("GET", "/v1/admin/pairings?pairing_id=missing", nil, &missing); !proto.Is(err, proto.NOT_FOUND) {
				t.Fatalf("missing pairing: %v", err)
			}
			agentAPI := &client.Client{Gateway: gwURL, Token: agentToken, Pin: pin}
			if err := agentAPI.Do("GET", "/v1/admin/pairings?pairing_id="+invite.PairingID, nil, &missing); err == nil {
				t.Fatal("agent accessed admin pairing status")
			}
			var defaultList struct {
				Pairings []map[string]any `json:"pairings"`
			}
			if err := api.Do("GET", "/v1/admin/pairings", nil, &defaultList); err != nil {
				t.Fatal(err)
			}
			if release {
				for _, p := range defaultList.Pairings {
					if p["pairing_id"] == invite.PairingID {
						t.Fatal("default list included consumed pairing")
					}
				}
			} else if len(defaultList.Pairings) != 1 || !reflect.DeepEqual(defaultList.Pairings[0], listed.Pairings[0]) {
				t.Fatalf("default list changed fields: %v vs %v", defaultList.Pairings, listed.Pairings)
			}
			if release {
				if err != nil || !strings.Contains(output.String(), "节点已连接") {
					t.Fatalf("committed hello: err=%v output=%s", err, output.String())
				}
			} else {
				if err == nil || strings.Contains(output.String(), "节点已连接") || !strings.Contains(output.String(), "pair-replace-not-switched") {
					t.Fatalf("blocked hello: err=%v output=%s", err, output.String())
				}
				waitStatusTLS(t, gwURL, admin, pin, device, "online")
				if e2eDeviceTokenID(t, dir, device) != oldID || e2eTokenRevoked(t, dir, oldID) {
					t.Fatal("old credential revoked before hello")
				}
			}
		})
	}
}

func TestE2EPairingHappyPathEcho(t *testing.T) {
	dir := t.TempDir()
	admin := strings.TrimSpace(string(runCLI(t, aruBin, "gateway", "init", "--data-dir", dir)))
	gwURL, pin, _ := startGatewayTLS(t, dir)

	agentRaw := runCLI(t, aruBin, "admin", "token", "create", "--kind", "agent", "--user", "u1",
		"--gateway", gwURL, "--token", admin, "--gateway-pin", pin)
	var agent struct {
		ID    string `json:"id"`
		Token string `json:"token"`
	}
	if err := json.Unmarshal(agentRaw, &agent); err != nil || agent.ID == "" || agent.Token == "" {
		t.Fatal(err, string(agentRaw))
	}

	createdRaw := runCLI(t, aruBin, "admin", "pairing", "create", "--grant-token-id", agent.ID,
		"--gateway", gwURL, "--token", admin, "--gateway-pin", pin)
	var created struct {
		PairingID string `json:"pairing_id"`
		Secret    string `json:"secret"`
		ExpiresAt int64  `json:"expires_at"`
	}
	if err := json.Unmarshal(createdRaw, &created); err != nil || created.PairingID == "" || created.Secret == "" || created.ExpiresAt == 0 {
		t.Fatalf("create fields: %s err=%v", createdRaw, err)
	}

	redeemRaw, status := pairPOSTPinned(t, gwURL, pin, "/v1/pair/redeem", map[string]any{
		"pairing_id": created.PairingID, "secret": created.Secret, "session_key": "sess-e2e",
		"device_name": "mac1", "platform": "linux", "offered_resources": []string{"echo"},
	})
	if status != http.StatusOK || !bytes.Contains(redeemRaw, []byte(`"state":"pending"`)) {
		t.Fatalf("redeem status=%d body=%s", status, redeemRaw)
	}

	listRaw := runCLI(t, aruBin, "admin", "pairing", "list", "--gateway", gwURL, "--token", admin, "--gateway-pin", pin)
	if !bytes.Contains(listRaw, []byte(created.PairingID)) || bytes.Contains(listRaw, []byte(created.Secret)) {
		t.Fatalf("list: %s", listRaw)
	}

	approveRaw := runCLI(t, aruBin, "admin", "pairing", "approve",
		"--pairing-id", created.PairingID, "--resources", "echo",
		"--gateway", gwURL, "--token", admin, "--gateway-pin", pin)
	if !bytes.Contains(approveRaw, []byte(`"state":"approved"`)) {
		t.Fatalf("approve: %s", approveRaw)
	}

	collectRaw, status := pairPOSTPinned(t, gwURL, pin, "/v1/pair/collect", map[string]any{
		"pairing_id": created.PairingID, "session_key": "sess-e2e",
	})
	if status != http.StatusOK {
		t.Fatalf("collect status=%d body=%s", status, collectRaw)
	}
	var collected struct {
		State     string `json:"state"`
		Device    string `json:"device"`
		NodeToken string `json:"node_token"`
	}
	if err := json.Unmarshal(collectRaw, &collected); err != nil || collected.State != "approved" || collected.Device != "mac1" || collected.NodeToken == "" {
		t.Fatalf("collect fields: %s err=%v", collectRaw, err)
	}

	nodeDir := t.TempDir()
	nd := exec.Command(aruBin, "node", "run",
		"--gateway", gwURL, "--token", collected.NodeToken, "--device", "mac1",
		"--gateway-pin", pin, "--data-dir", nodeDir, "--enable-echo")
	startAndWait(t, nd, "connected boot_id=")
	waitStatusTLS(t, gwURL, admin, pin, "mac1", "online")

	leaseRaw := runCLI(t, aruBin, "lease", "acquire", "--holder", "aru-test", "--device", "mac1", "--resource", "echo",
		"--gateway", gwURL, "--token", agent.Token, "--gateway-pin", pin)
	var leaseOut struct {
		LeaseID string `json:"lease"`
	}
	if err := json.Unmarshal(leaseRaw, &leaseOut); err != nil || leaseOut.LeaseID == "" {
		t.Fatal(err, string(leaseRaw))
	}
	callRaw := runCLI(t, aruBin, "call",
		"--lease", leaseOut.LeaseID, "--resource", "echo", "--tool", "echo",
		"--params", `{"message":"pairing-e2e"}`, "--call-id", "c_pair_1",
		"--gateway", gwURL, "--token", agent.Token, "--gateway-pin", pin)
	var callOut struct {
		Status string `json:"status"`
	}
	if err := json.Unmarshal(callRaw, &callOut); err != nil || callOut.Status != "SUCCEEDED" {
		t.Fatalf("call: %s err=%v", callRaw, err)
	}
	runCLI(t, aruBin, "lease", "release", "--lease", leaseOut.LeaseID,
		"--gateway", gwURL, "--token", agent.Token, "--gateway-pin", pin)

	again, status := pairPOSTPinned(t, gwURL, pin, "/v1/pair/collect", map[string]any{
		"pairing_id": created.PairingID, "session_key": "sess-e2e",
	})
	if status != http.StatusBadRequest || !bytes.Contains(again, []byte(proto.PAIRING_REJECTED)) {
		t.Fatalf("consumed collect status=%d body=%s", status, again)
	}
}

func TestE2EPairingHelloRejectDoesNotConsume(t *testing.T) {
	dir := t.TempDir()
	admin := strings.TrimSpace(string(runCLI(t, aruBin, "gateway", "init", "--data-dir", dir)))
	gwURL, pin, _ := startGatewayTLS(t, dir)
	agentID, _ := e2eAgent(t, gwURL, pin, admin)
	pairingID, _ := e2eCreateRedeemApprove(t, gwURL, pin, admin, agentID, "rejhello")
	token := e2eCollect(t, gwURL, pin, pairingID, "sess-e2e")

	hc, err := tlspin.PinnedHTTPClient(gwURL, pin, 15*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	header := http.Header{}
	header.Set("Authorization", "Bearer "+token)
	wsURL := "wss://" + strings.TrimPrefix(gwURL, "https://") + "/v1/node/ws"
	conn, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{HTTPHeader: header, HTTPClient: hc})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(websocket.StatusNormalClosure, "")
	hello, err := json.Marshal(proto.WSMessage{
		Type: "hello", ProtocolVersion: "3", Device: "rejhello", BootID: "boot_reject",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := conn.Write(ctx, websocket.MessageText, hello); err != nil {
		t.Fatal(err)
	}
	_, data, err := conn.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var reply proto.WSMessage
	if err := json.Unmarshal(data, &reply); err != nil {
		t.Fatal(err)
	}
	if reply.Type != "hello_reject" || reply.Reason != proto.DeviceVersionMismatch {
		t.Fatalf("hello reply=%+v", reply)
	}
	_ = conn.Close(websocket.StatusNormalClosure, "")

	listRaw := runCLI(t, aruBin, "admin", "pairing", "list", "--gateway", gwURL, "--token", admin, "--gateway-pin", pin)
	if !bytes.Contains(listRaw, []byte(pairingID)) || !bytes.Contains(listRaw, []byte(`"state":"approved"`)) {
		t.Fatalf("pairing should stay approved after hello_reject: %s", listRaw)
	}

	token2 := e2eCollect(t, gwURL, pin, pairingID, "sess-e2e")
	nd := exec.Command(aruBin, "node", "run",
		"--gateway", gwURL, "--token", token2, "--device", "rejhello",
		"--gateway-pin", pin, "--data-dir", t.TempDir(), "--enable-echo")
	startAndWait(t, nd, "connected boot_id=")
	waitStatusTLS(t, gwURL, admin, pin, "rejhello", "online")

	again, status := pairPOSTPinned(t, gwURL, pin, "/v1/pair/collect", map[string]any{
		"pairing_id": pairingID, "session_key": "sess-e2e",
	})
	if status != http.StatusBadRequest || !bytes.Contains(again, []byte(proto.PAIRING_REJECTED)) {
		t.Fatalf("consumed collect status=%d body=%s", status, again)
	}
}

func TestE2EPairingCollectReplayRevokesOldToken(t *testing.T) {
	dir := t.TempDir()
	admin := strings.TrimSpace(string(runCLI(t, aruBin, "gateway", "init", "--data-dir", dir)))
	gwURL, pin, _ := startGatewayTLS(t, dir)
	agentID, _ := e2eAgent(t, gwURL, pin, admin)
	pairingID, _ := e2eCreateRedeemApprove(t, gwURL, pin, admin, agentID, "box1")

	first := e2eCollect(t, gwURL, pin, pairingID, "sess-e2e")
	second := e2eCollect(t, gwURL, pin, pairingID, "sess-e2e")
	if first == second {
		t.Fatal("collect replay returned the same token")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	oldNode := exec.CommandContext(ctx, aruBin, "node", "run",
		"--gateway", gwURL, "--token", first, "--device", "box1",
		"--gateway-pin", pin, "--data-dir", t.TempDir(), "--enable-echo")
	oldOut, _ := oldNode.CombinedOutput()
	if bytes.Contains(oldOut, []byte("connected boot_id=")) {
		t.Fatalf("revoked token connected:\n%s", oldOut)
	}

	nd := exec.Command(aruBin, "node", "run",
		"--gateway", gwURL, "--token", second, "--device", "box1",
		"--gateway-pin", pin, "--data-dir", t.TempDir(), "--enable-echo")
	startAndWait(t, nd, "connected boot_id=")
	waitStatusTLS(t, gwURL, admin, pin, "box1", "online")

	st := runCLI(t, aruBin, "status", "--gateway", gwURL, "--token", admin, "--gateway-pin", pin)
	if !bytes.Contains(st, []byte("box1")) {
		t.Fatalf("missing device: %s", st)
	}
}

func TestE2EPairingExplicitReplacementRotatesLiveDeviceCredential(t *testing.T) {
	dir := t.TempDir()
	admin := strings.TrimSpace(string(runCLI(t, aruBin, "gateway", "init", "--data-dir", dir)))
	gwURL, pin, _ := startGatewayTLS(t, dir)
	agentID, _ := e2eAgent(t, gwURL, pin, admin)
	const device = "replace-live"
	deviceRaw := runCLI(t, aruBin, "admin", "device", "add", "--name", device,
		"--gateway", gwURL, "--token", admin, "--gateway-pin", pin)
	var deviceOut struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(deviceRaw, &deviceOut); err != nil || deviceOut.Token == "" {
		t.Fatalf("add device=%s err=%v", deviceRaw, err)
	}
	runCLI(t, aruBin, "admin", "token", "grant", "--id", agentID, "--resources",
		device+":echo,"+device+":desktop:agent-desktop", "--gateway", gwURL, "--token", admin, "--gateway-pin", pin)
	oldID := e2eDeviceTokenID(t, dir, device)
	before := e2ePairingDeviceGrants(t, dir, device)
	oldConn := e2ePairingHello(t, gwURL, pin, deviceOut.Token, device, "boot-old")
	defer oldConn.Close(websocket.StatusNormalClosure, "test done")

	createdRaw := runCLI(t, aruBin, "admin", "pairing", "create", "--grant-token-id", agentID,
		"--replace-device", device, "--gateway", gwURL, "--token", admin, "--gateway-pin", pin)
	var created struct {
		PairingID string `json:"pairing_id"`
		Secret    string `json:"secret"`
	}
	if err := json.Unmarshal(createdRaw, &created); err != nil || created.PairingID == "" || created.Secret == "" {
		t.Fatalf("create replace pairing=%s err=%v", createdRaw, err)
	}
	redeemRaw, status := pairPOSTPinned(t, gwURL, pin, "/v1/pair/redeem", map[string]any{
		"pairing_id": created.PairingID, "secret": created.Secret, "session_key": "replace-session",
		"device_name": device, "platform": "linux", "offered_resources": []string{"echo", "browser:work"},
	})
	if status != http.StatusOK {
		t.Fatalf("redeem status=%d body=%s", status, redeemRaw)
	}
	approveRaw := runCLI(t, aruBin, "admin", "pairing", "approve", "--pairing-id", created.PairingID,
		"--gateway", gwURL, "--token", admin, "--gateway-pin", pin)
	var approval struct {
		Replace   bool `json:"replace"`
		GrantDiff struct {
			OfferedNotGranted []string `json:"offered_not_granted"`
			GrantedNotOffered []string `json:"granted_not_offered"`
		} `json:"grant_diff"`
	}
	if err := json.Unmarshal(approveRaw, &approval); err != nil || !approval.Replace || !equalPairingE2EStrings(approval.GrantDiff.OfferedNotGranted, []string{"browser:work"}) || !equalPairingE2EStrings(approval.GrantDiff.GrantedNotOffered, []string{"desktop:agent-desktop"}) {
		t.Fatalf("approval=%s err=%v", approveRaw, err)
	}
	collectRaw, status := pairPOSTPinned(t, gwURL, pin, "/v1/pair/collect", map[string]any{
		"pairing_id": created.PairingID, "session_key": "replace-session",
	})
	if status != http.StatusOK {
		t.Fatalf("collect status=%d body=%s", status, collectRaw)
	}
	var collected struct {
		NodeToken string `json:"node_token"`
	}
	if err := json.Unmarshal(collectRaw, &collected); err != nil || collected.NodeToken == "" {
		t.Fatalf("collect=%s err=%v", collectRaw, err)
	}
	after := e2ePairingDeviceGrants(t, dir, device)
	if !equalPairingE2EStrings(before, after) {
		t.Fatalf("token_resources changed: before=%q after=%q", before, after)
	}
	if got := e2eDeviceTokenID(t, dir, device); got != oldID || e2eTokenRevoked(t, dir, oldID) {
		t.Fatalf("collect changed the current credential before hello: current=%s old=%s", got, oldID)
	}

	newConn := e2ePairingHello(t, gwURL, pin, collected.NodeToken, device, "boot-new")
	defer newConn.Close(websocket.StatusNormalClosure, "test done")
	if got := e2eDeviceTokenID(t, dir, device); got == oldID || !e2eTokenRevoked(t, dir, oldID) {
		t.Fatalf("hello did not commit credential cutover: current=%s old=%s", got, oldID)
	}
	readCtx, cancelRead := context.WithTimeout(context.Background(), 5*time.Second)
	_, _, readErr := oldConn.Read(readCtx)
	cancelRead()
	if websocket.CloseStatus(readErr) != websocket.StatusGoingAway {
		t.Fatalf("old live WebSocket was not disconnected by replacement hello: %v", readErr)
	}
	oldHTTP, err := tlspin.PinnedHTTPClient(gwURL, pin, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	oldCtx, cancelOld := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelOld()
	header := http.Header{"Authorization": []string{"Bearer " + deviceOut.Token}}
	wsURL := "wss://" + strings.TrimPrefix(gwURL, "https://") + "/v1/node/ws"
	if rejectedConn, _, err := websocket.Dial(oldCtx, wsURL, &websocket.DialOptions{HTTPHeader: header, HTTPClient: oldHTTP}); err == nil {
		_ = rejectedConn.Close(websocket.StatusNormalClosure, "unexpected")
		t.Fatal("old node token completed a WebSocket handshake after replacement")
	}
}

func e2ePairingHello(t *testing.T, gwURL, pin, token, device, bootID string) *websocket.Conn {
	t.Helper()
	hc, err := tlspin.PinnedHTTPClient(gwURL, pin, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	header := http.Header{"Authorization": []string{"Bearer " + token}}
	wsURL := "wss://" + strings.TrimPrefix(gwURL, "https://") + "/v1/node/ws"
	conn, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{HTTPHeader: header, HTTPClient: hc})
	if err != nil {
		t.Fatalf("WebSocket handshake: %v", err)
	}
	hello, err := json.Marshal(proto.WSMessage{
		Type: "hello", ProtocolVersion: proto.ProtocolVersion, Device: device, BootID: bootID,
		ResourceAdapters:    map[string]string{"echo": "echo"},
		InflightDispatchIDs: []string{},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := conn.Write(ctx, websocket.MessageText, hello); err != nil {
		_ = conn.Close(websocket.StatusNormalClosure, "test failed")
		t.Fatal(err)
	}
	_, data, err := conn.Read(ctx)
	if err != nil {
		_ = conn.Close(websocket.StatusNormalClosure, "test failed")
		t.Fatal(err)
	}
	var reply proto.WSMessage
	if err := json.Unmarshal(data, &reply); err != nil || reply.Type != "hello_ok" {
		_ = conn.Close(websocket.StatusNormalClosure, "test failed")
		t.Fatalf("hello reply=%+v err=%v", reply, err)
	}
	return conn
}

func e2ePairingDB(t *testing.T, dir string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(dir, "aru.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Error(err)
		}
	})
	return db
}

func e2eDeviceTokenID(t *testing.T, dir, device string) string {
	t.Helper()
	db := e2ePairingDB(t, dir)
	var id string
	if err := db.QueryRow(`SELECT node_token_id FROM devices WHERE name = ?`, device).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

func e2ePairingDeviceGrants(t *testing.T, dir, device string) []string {
	t.Helper()
	db := e2ePairingDB(t, dir)
	rows, err := db.Query(`SELECT token_id, device, resource FROM token_resources WHERE device = ? ORDER BY token_id, device, resource`, device)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var grants []string
	for rows.Next() {
		var tokenID, grantDevice, resource string
		if err := rows.Scan(&tokenID, &grantDevice, &resource); err != nil {
			t.Fatal(err)
		}
		grants = append(grants, tokenID+"|"+grantDevice+"|"+resource)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return grants
}

func e2eTokenRevoked(t *testing.T, dir, tokenID string) bool {
	t.Helper()
	db := e2ePairingDB(t, dir)
	var revoked sql.NullInt64
	if err := db.QueryRow(`SELECT revoked_at FROM tokens WHERE id = ?`, tokenID).Scan(&revoked); err != nil {
		t.Fatal(err)
	}
	return revoked.Valid
}

func equalPairingE2EStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestE2EPairingRejectPaths(t *testing.T) {
	dir := t.TempDir()
	admin := strings.TrimSpace(string(runCLI(t, aruBin, "gateway", "init", "--data-dir", dir)))
	gwURL, pin, _ := startGatewayTLS(t, dir)
	agentID, _ := e2eAgent(t, gwURL, pin, admin)

	lockRaw := runCLI(t, aruBin, "admin", "pairing", "create", "--grant-token-id", agentID,
		"--gateway", gwURL, "--token", admin, "--gateway-pin", pin)
	var lock struct {
		PairingID string `json:"pairing_id"`
		Secret    string `json:"secret"`
	}
	if err := json.Unmarshal(lockRaw, &lock); err != nil {
		t.Fatal(err, string(lockRaw))
	}
	for i := 0; i < 5; i++ {
		raw, status := pairPOSTPinned(t, gwURL, pin, "/v1/pair/redeem", map[string]any{
			"pairing_id": lock.PairingID, "secret": "wrong", "session_key": "k",
			"device_name": "d", "platform": "linux", "offered_resources": []string{"echo"},
		})
		if status != http.StatusBadRequest || !bytes.Contains(raw, []byte(proto.PAIRING_REJECTED)) {
			t.Fatalf("wrong secret %d status=%d body=%s", i, status, raw)
		}
	}
	raw, status := pairPOSTPinned(t, gwURL, pin, "/v1/pair/redeem", map[string]any{
		"pairing_id": lock.PairingID, "secret": lock.Secret, "session_key": "k",
		"device_name": "d", "platform": "linux", "offered_resources": []string{"echo"},
	})
	if status != http.StatusBadRequest || !bytes.Contains(raw, []byte(proto.PAIRING_REJECTED)) {
		t.Fatalf("lockout correct secret status=%d body=%s", status, raw)
	}

	expRaw := runCLI(t, aruBin, "admin", "pairing", "create", "--grant-token-id", agentID,
		"--ttl-seconds", "1", "--gateway", gwURL, "--token", admin, "--gateway-pin", pin)
	var exp struct {
		PairingID string `json:"pairing_id"`
		Secret    string `json:"secret"`
	}
	if err := json.Unmarshal(expRaw, &exp); err != nil {
		t.Fatal(err, string(expRaw))
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		raw, status = pairPOSTPinned(t, gwURL, pin, "/v1/pair/redeem", map[string]any{
			"pairing_id": exp.PairingID, "secret": exp.Secret, "session_key": "k",
			"device_name": "d", "platform": "linux", "offered_resources": []string{"echo"},
		})
		if status == http.StatusBadRequest && bytes.Contains(raw, []byte(proto.PAIRING_REJECTED)) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("expired redeem never rejected status=%d body=%s", status, raw)
		}
		time.Sleep(50 * time.Millisecond)
	}

	rejID, _ := e2eCreateAndRedeem(t, gwURL, pin, admin, agentID, "rej1")
	runCLI(t, aruBin, "admin", "pairing", "reject", "--pairing-id", rejID,
		"--gateway", gwURL, "--token", admin, "--gateway-pin", pin)
	raw, status = pairPOSTPinned(t, gwURL, pin, "/v1/pair/collect", map[string]any{
		"pairing_id": rejID, "session_key": "sess-e2e",
	})
	if status != http.StatusBadRequest || !bytes.Contains(raw, []byte(proto.PAIRING_REJECTED)) {
		t.Fatalf("reject collect status=%d body=%s", status, raw)
	}

	badID, _ := e2eCreateAndRedeem(t, gwURL, pin, admin, agentID, "bad1")
	execOut := runExpectFail(t, aruBin, "admin", "pairing", "approve",
		"--pairing-id", badID, "--resources", "exec",
		"--gateway", gwURL, "--token", admin, "--gateway-pin", pin)
	if !bytes.Contains(execOut, []byte(proto.BAD_REQUEST)) {
		t.Fatalf("exec approve: %s", execOut)
	}
	outside := runExpectFail(t, aruBin, "admin", "pairing", "approve",
		"--pairing-id", badID, "--resources", "not-offered",
		"--gateway", gwURL, "--token", admin, "--gateway-pin", pin)
	if !bytes.Contains(outside, []byte(proto.BAD_REQUEST)) {
		t.Fatalf("subset: %s", outside)
	}

	runCLI(t, aruBin, "admin", "device", "add", "--name", "dup1",
		"--gateway", gwURL, "--token", admin, "--gateway-pin", pin)
	dupID, _ := e2eCreateAndRedeem(t, gwURL, pin, admin, agentID, "dup1")
	dupOut := runExpectFail(t, aruBin, "admin", "pairing", "approve",
		"--pairing-id", dupID, "--resources", "echo",
		"--gateway", gwURL, "--token", admin, "--gateway-pin", pin)
	if !bytes.Contains(dupOut, []byte(proto.CONFLICT)) || !bytes.Contains(dupOut, []byte("device already exists")) {
		t.Fatalf("conflict must preserve duplicate-device behavior: %s", dupOut)
	}
	listRaw := runCLI(t, aruBin, "admin", "pairing", "list", "--gateway", gwURL, "--token", admin, "--gateway-pin", pin)
	if !bytes.Contains(listRaw, []byte(dupID)) || !bytes.Contains(listRaw, []byte(`"state":"pending"`)) {
		t.Fatalf("dup pairing should stay pending: %s", listRaw)
	}
}

func TestE2EPairingFailureBodiesIdentical(t *testing.T) {
	dir := t.TempDir()
	admin := strings.TrimSpace(string(runCLI(t, aruBin, "gateway", "init", "--data-dir", dir)))
	gwURL, pin, _ := startGatewayTLS(t, dir)
	agentID, _ := e2eAgent(t, gwURL, pin, admin)
	createdRaw := runCLI(t, aruBin, "admin", "pairing", "create", "--grant-token-id", agentID,
		"--gateway", gwURL, "--token", admin, "--gateway-pin", pin)
	var created struct {
		PairingID string `json:"pairing_id"`
		Secret    string `json:"secret"`
	}
	if err := json.Unmarshal(createdRaw, &created); err != nil {
		t.Fatal(err, string(createdRaw))
	}
	missing, _ := pairPOSTPinned(t, gwURL, pin, "/v1/pair/redeem", map[string]any{
		"pairing_id": "p_missing", "secret": created.Secret, "session_key": "k",
		"device_name": "d", "platform": "linux", "offered_resources": []string{"echo"},
	})
	wrong, _ := pairPOSTPinned(t, gwURL, pin, "/v1/pair/redeem", map[string]any{
		"pairing_id": created.PairingID, "secret": "nope", "session_key": "k",
		"device_name": "d", "platform": "linux", "offered_resources": []string{"echo"},
	})
	_, st := pairPOSTPinned(t, gwURL, pin, "/v1/pair/redeem", map[string]any{
		"pairing_id": created.PairingID, "secret": created.Secret, "session_key": "sess-e2e",
		"device_name": "d", "platform": "linux", "offered_resources": []string{"echo"},
	})
	if st != http.StatusOK {
		t.Fatalf("setup redeem status=%d", st)
	}
	used, _ := pairPOSTPinned(t, gwURL, pin, "/v1/pair/redeem", map[string]any{
		"pairing_id": created.PairingID, "secret": created.Secret, "session_key": "k",
		"device_name": "d", "platform": "linux", "offered_resources": []string{"echo"},
	})
	if !bytes.Equal(missing, wrong) || !bytes.Equal(wrong, used) {
		t.Fatalf("bodies differ:\n%s\n%s\n%s", missing, wrong, used)
	}
}

func TestE2EAdminTokenGrant(t *testing.T) {
	dir := t.TempDir()
	admin := strings.TrimSpace(string(runCLI(t, aruBin, "gateway", "init", "--data-dir", dir)))
	gwURL, pin, _ := startGatewayTLS(t, dir)
	agentRaw := runCLI(t, aruBin, "admin", "token", "create", "--kind", "agent", "--user", "u1",
		"--resources", "mac1:echo", "--gateway", gwURL, "--token", admin, "--gateway-pin", pin)
	var agent struct {
		ID    string `json:"id"`
		Token string `json:"token"`
	}
	if err := json.Unmarshal(agentRaw, &agent); err != nil {
		t.Fatal(err, string(agentRaw))
	}
	devRaw := runCLI(t, aruBin, "admin", "device", "add", "--name", "mac1",
		"--gateway", gwURL, "--token", admin, "--gateway-pin", pin)
	var dev struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(devRaw, &dev); err != nil {
		t.Fatal(err, string(devRaw))
	}
	nd := exec.Command(aruBin, "node", "run",
		"--gateway", gwURL, "--token", dev.Token, "--device", "mac1",
		"--gateway-pin", pin, "--data-dir", t.TempDir(), "--enable-echo")
	startAndWait(t, nd, "connected boot_id=")
	waitStatusTLS(t, gwURL, admin, pin, "mac1", "online")

	star := runExpectFail(t, aruBin, "admin", "token", "grant", "--id", agent.ID, "--resources", "*:echo",
		"--gateway", gwURL, "--token", admin, "--gateway-pin", pin)
	if !bytes.Contains(star, []byte(proto.BAD_REQUEST)) {
		t.Fatalf("wildcard: %s", star)
	}

	runCLI(t, aruBin, "admin", "token", "grant", "--id", agent.ID, "--resources", "mac2:echo",
		"--gateway", gwURL, "--token", admin, "--gateway-pin", pin)
	dev2Raw := runCLI(t, aruBin, "admin", "device", "add", "--name", "mac2",
		"--gateway", gwURL, "--token", admin, "--gateway-pin", pin)
	var dev2 struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(dev2Raw, &dev2); err != nil {
		t.Fatal(err, string(dev2Raw))
	}
	nd2 := exec.Command(aruBin, "node", "run",
		"--gateway", gwURL, "--token", dev2.Token, "--device", "mac2",
		"--gateway-pin", pin, "--data-dir", t.TempDir(), "--enable-echo")
	startAndWait(t, nd2, "connected boot_id=")
	waitStatusTLS(t, gwURL, admin, pin, "mac2", "online")
	leaseRaw := runCLI(t, aruBin, "lease", "acquire", "--holder", "aru-test", "--device", "mac2", "--resource", "echo",
		"--gateway", gwURL, "--token", agent.Token, "--gateway-pin", pin)
	var leaseOut struct {
		LeaseID string `json:"lease"`
	}
	if err := json.Unmarshal(leaseRaw, &leaseOut); err != nil || leaseOut.LeaseID == "" {
		t.Fatal(err, string(leaseRaw))
	}
}

func TestE2EInviteRoundTripAndErrors(t *testing.T) {
	pin := "sha256:" + strings.Repeat("ab", 32)
	inv := client.Invite{
		Addrs:     []string{"https://127.0.0.1:8443"},
		Pin:       pin,
		PairingID: "p_e2e",
		Secret:    "secret",
	}
	s, err := client.EncodeInvite(inv)
	if err != nil {
		t.Fatal(err)
	}
	out, err := client.DecodeInvite(s)
	if err != nil || out.PairingID != inv.PairingID || out.Secret != inv.Secret {
		t.Fatalf("roundtrip %+v err=%v", out, err)
	}
	if _, err := client.DecodeInvite("xx" + s); !proto.Is(err, proto.INVITE_INVALID) {
		t.Fatalf("prefix: %v", err)
	}
	payload := map[string]any{"v": 9, "release": client.InviteRelease, "addrs": inv.Addrs, "pin": pin, "pairing_id": "p", "secret": "s"}
	if _, err := client.DecodeInvite(inviteEncoded(t, payload)); !proto.Is(err, proto.INVITE_VERSION_MISMATCH) {
		t.Fatalf("v: %v", err)
	}
	payload = map[string]any{"v": 1, "release": client.InviteRelease, "addrs": []string{"http://127.0.0.1:1"}, "pin": pin, "pairing_id": "p", "secret": "s"}
	if _, err := client.DecodeInvite(inviteEncoded(t, payload)); !proto.Is(err, proto.INVITE_INVALID) {
		t.Fatalf("http: %v", err)
	}
	payload = map[string]any{"v": 1, "release": client.InviteRelease, "addrs": inv.Addrs, "pin": "sha256:nope", "pairing_id": "p", "secret": "s"}
	if _, err := client.DecodeInvite(inviteEncoded(t, payload)); !proto.Is(err, proto.GATEWAY_PIN_INVALID) {
		t.Fatalf("pin: %v", err)
	}
	payload = map[string]any{"v": 1, "release": "other", "addrs": inv.Addrs, "pin": pin, "pairing_id": "p", "secret": "s"}
	if _, err := client.DecodeInvite(inviteEncoded(t, payload)); !proto.Is(err, proto.INVITE_VERSION_MISMATCH) {
		t.Fatalf("release: %v", err)
	}
}

func inviteEncoded(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return "aru1:" + base64.RawURLEncoding.EncodeToString(b)
}

func pairPOSTPinned(t *testing.T, gwURL, pin, path string, in any) ([]byte, int) {
	t.Helper()
	b, err := json.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	hc, err := tlspin.PinnedHTTPClient(gwURL, pin, 15*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest(http.MethodPost, gwURL+path, bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := hc.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return raw, resp.StatusCode
}

func e2eAgent(t *testing.T, gwURL, pin, admin string) (id, token string) {
	t.Helper()
	raw := runCLI(t, aruBin, "admin", "token", "create", "--kind", "agent", "--user", "u1",
		"--gateway", gwURL, "--token", admin, "--gateway-pin", pin)
	var out struct {
		ID    string `json:"id"`
		Token string `json:"token"`
	}
	if err := json.Unmarshal(raw, &out); err != nil || out.ID == "" {
		t.Fatal(err, string(raw))
	}
	return out.ID, out.Token
}

func e2eCreateAndRedeem(t *testing.T, gwURL, pin, admin, agentID, device string) (pairingID, secret string) {
	t.Helper()
	raw := runCLI(t, aruBin, "admin", "pairing", "create", "--grant-token-id", agentID,
		"--gateway", gwURL, "--token", admin, "--gateway-pin", pin)
	var created struct {
		PairingID string `json:"pairing_id"`
		Secret    string `json:"secret"`
	}
	if err := json.Unmarshal(raw, &created); err != nil {
		t.Fatal(err, string(raw))
	}
	body, status := pairPOSTPinned(t, gwURL, pin, "/v1/pair/redeem", map[string]any{
		"pairing_id": created.PairingID, "secret": created.Secret, "session_key": "sess-e2e",
		"device_name": device, "platform": "linux", "offered_resources": []string{"echo"},
	})
	if status != http.StatusOK {
		t.Fatalf("redeem status=%d body=%s", status, body)
	}
	return created.PairingID, created.Secret
}

func e2eCreateRedeemApprove(t *testing.T, gwURL, pin, admin, agentID, device string) (pairingID, secret string) {
	t.Helper()
	pairingID, secret = e2eCreateAndRedeem(t, gwURL, pin, admin, agentID, device)
	runCLI(t, aruBin, "admin", "pairing", "approve", "--pairing-id", pairingID, "--resources", "echo",
		"--gateway", gwURL, "--token", admin, "--gateway-pin", pin)
	return pairingID, secret
}

func e2eCollect(t *testing.T, gwURL, pin, pairingID, session string) string {
	t.Helper()
	raw, status := pairPOSTPinned(t, gwURL, pin, "/v1/pair/collect", map[string]any{
		"pairing_id": pairingID, "session_key": session,
	})
	if status != http.StatusOK {
		t.Fatalf("collect status=%d body=%s", status, raw)
	}
	var out struct {
		NodeToken string `json:"node_token"`
	}
	if err := json.Unmarshal(raw, &out); err != nil || out.NodeToken == "" {
		t.Fatal(err, string(raw))
	}
	return out.NodeToken
}
