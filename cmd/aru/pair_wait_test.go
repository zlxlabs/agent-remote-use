package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/zlxlabs/agent-remote-use/client"
	"github.com/zlxlabs/agent-remote-use/internal/tlspin"
)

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
		resources, err := waitForApprovedDevice(api, deviceName, func() time.Time { return now }, func(interval time.Duration) {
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
		resources, err := waitForApprovedDevice(api, deviceName, func() time.Time { return now }, func(interval time.Duration) {
			if interval <= 0 || interval > pairPollInterval {
				t.Fatalf("timeout sleep interval=%s, want within (0,%s]", interval, pairPollInterval)
			}
			now = now.Add(interval)
		})
		wantTimeout := "pair-device-not-online: " + deviceName + " 批准成功，但 60 秒内节点未连上网关\n请到目标机执行 aru doctor 查看节点服务与网关连通性"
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

	t.Run("status request error", func(t *testing.T) {
		wantErr := errors.New("status connection refused")
		calls := 0
		api := pairWaitTestClient(t, func(*http.Request) (*http.Response, error) {
			calls++
			return nil, wantErr
		})
		_, err := waitForApprovedDevice(api, deviceName, time.Now, func(time.Duration) {
			t.Fatal("status request error must not be retried")
		})
		if !errors.Is(err, wantErr) || calls != 1 {
			t.Fatalf("waitForApprovedDevice() error=%v calls=%d, want original error once", err, calls)
		}
	})

	for _, tc := range []struct {
		name, state, want string
		deadline          int64
	}{
		{"rejected", "rejected", "rejected", 0},
		{"expired", "expired", "expired", 0},
		{"approval deadline", "approved", "expired", 199},
		{"consumed but offline", "consumed", "凭据已切换", 0},
		{"not switched", "approved", "pair-replace-not-switched", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Unix(200, 0)
			calls := 0
			api := pairWaitTestClient(t, func(r *http.Request) (*http.Response, error) {
				if r.URL.Path == "/v1/admin/pairings" {
					calls++
					if r.URL.Query().Get("pairing_id") != "p-one" {
						t.Fatal("wrong pairing requested")
					}
					body, err := json.Marshal(pairingListResponse{Pairings: []pairingInfo{{PairingID: "p-one", State: tc.state, ApproveDeadline: tc.deadline}}})
					if err != nil {
						t.Fatal(err)
					}
					return pairWaitResponse(body), nil
				}
				return pairWaitResponse(offlinePayload), nil
			})
			_, err := waitForPairDevice(api, "p-one", deviceName, func() time.Time { return now }, func(d time.Duration) { now = now.Add(d) })
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error=%v, want %s", err, tc.want)
			}
			if tc.name == "rejected" || tc.name == "expired" || tc.name == "approval deadline" {
				if calls != 1 || !now.Equal(time.Unix(200, 0)) {
					t.Fatalf("terminal state delayed: calls=%d now=%s", calls, now)
				}
			}
		})
	}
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
