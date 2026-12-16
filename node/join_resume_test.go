package node

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zlxlabs/agent-remote-use/gateway"
	"github.com/zlxlabs/agent-remote-use/proto"
)

type failingJoinProtector struct{}

func (failingJoinProtector) Encrypt(string) (string, error) {
	return "", errors.New("encryption failed")
}
func (failingJoinProtector) Decrypt(string) (string, error) {
	return "", errors.New("decryption failed")
}

func TestJoinSessionRetainedUntilCredentialsPersist(t *testing.T) {
	t.Run("linux retry", func(t *testing.T) {
		hits := newHitCounter()
		addr, pin := newApprovedJoinServer(t, hits)
		dir := t.TempDir()
		tokenDir := filepath.Join(dir, NodeTokenFilename)
		if err := os.Mkdir(tokenDir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(tokenDir, "blocker"), []byte("x"), 0600); err != nil {
			t.Fatal(err)
		}
		opts := JoinOptions{Addrs: []string{addr}, Pin: pin, PairingID: "p_persist", Secret: "s_persist", DeviceName: "persist-dev", Platform: "linux", Offered: []string{"echo"}, DataDir: dir, NoService: true, SelfCheckDeps: &joinSelfCheckDeps{goos: "linux", goarch: "amd64"}}
		if _, err := Join(opts); err == nil {
			t.Fatal("expected write failure")
		}
		files, _ := filepath.Glob(filepath.Join(dir, ".join-collect-*"))
		if len(files) != 1 {
			t.Fatalf("sessions after failed write: %d", len(files))
		}
		if err := os.RemoveAll(tokenDir); err != nil {
			t.Fatal(err)
		}
		if _, err := Join(opts); err != nil {
			t.Fatalf("resume: %v", err)
		}
		files, _ = filepath.Glob(filepath.Join(dir, ".join-collect-*"))
		if len(files) != 0 || hits.count("/v1/pair/redeem") != 1 {
			t.Fatalf("sessions=%d redeem=%d", len(files), hits.count("/v1/pair/redeem"))
		}
	})
	t.Run("windows write failure and run failure", func(t *testing.T) {
		hits := newHitCounter()
		addr, pin := newApprovedJoinServer(t, hits)
		dir := t.TempDir()
		config := filepath.Join(dir, NodeConfigFilename)
		if err := os.WriteFile(config, []byte(`{"gateway":"https://old-gateway.test","gateway_pin":"sha256:`+strings.Repeat("b", 64)+`","device":"old-dev"}`), 0600); err != nil {
			t.Fatal(err)
		}
		tokenDir := filepath.Join(dir, NodeTokenFilename)
		if err := os.Mkdir(tokenDir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(tokenDir, "blocker"), []byte("x"), 0600); err != nil {
			t.Fatal(err)
		}
		lock := &joinLockFake{}
		runner := newVerbFailRunner(t, config, "/Run", 1, errors.New("run failed"))
		opts := JoinOptions{Addrs: []string{addr}, Pin: pin, PairingID: "p_winpersist", Secret: "s_winpersist", DeviceName: "persist-dev", Platform: "windows", Offered: []string{"echo"}, DataDir: dir, Runner: runner, LockAcquire: lock.acquire, PublishWindowsTask: func(ServiceInstallOptions, *WindowsTaskOwnership) (*ServiceInstallResult, bool, error) {
			return &ServiceInstallResult{DefinitionPath: filepath.Join(dir, "task.xml"), Status: ServiceInstalled}, true, nil
		}}
		if result, err := Join(opts); err == nil || result != nil {
			t.Fatalf("write failure result=%v err=%v", result, err)
		}
		files, _ := filepath.Glob(filepath.Join(dir, ".join-collect-*"))
		if len(files) != 1 {
			t.Fatalf("sessions after failed write: %d", len(files))
		}
		if err := os.RemoveAll(tokenDir); err != nil {
			t.Fatal(err)
		}
		result, err := Join(opts)
		if result == nil || err == nil || !strings.Contains(err.Error(), "run failed") {
			t.Fatalf("run failure result=%v err=%v", result, err)
		}
		files, _ = filepath.Glob(filepath.Join(dir, ".join-collect-*"))
		if len(files) != 0 || hits.count("/v1/pair/redeem") != 1 {
			t.Fatalf("sessions=%d redeem=%d", len(files), hits.count("/v1/pair/redeem"))
		}
	})
}

func TestJoinCollectInterruptedCanResume(t *testing.T) {
	for _, approved := range []bool{false, true} {
		t.Run(map[bool]string{false: "pending", true: "issued"}[approved], func(t *testing.T) {
			dir := t.TempDir()
			admin, err := gateway.Init(dir)
			if err != nil {
				t.Fatal(err)
			}
			g, err := gateway.Open(dir, &joinLimitClock{})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = g.Close() })
			handler := g.Handler()
			request := func(method, path string, payload any, token string) *httptest.ResponseRecorder {
				b, e := json.Marshal(payload)
				if e != nil {
					t.Fatal(e)
				}
				req := httptest.NewRequest(method, path, bytes.NewReader(b))
				req.Header.Set("Authorization", "Bearer "+token)
				w := httptest.NewRecorder()
				handler.ServeHTTP(w, req)
				return w
			}
			var agent map[string]string
			w := request("POST", "/v1/admin/tokens", map[string]string{"kind": "agent", "user": "tester"}, admin)
			if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &agent) != nil {
				t.Fatalf("create agent: %d", w.Code)
			}
			var invite struct {
				ID     string `json:"pairing_id"`
				Secret string `json:"secret"`
			}
			w = request("POST", "/v1/admin/pairings", map[string]string{"grant_token_id": agent["id"]}, admin)
			if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &invite) != nil {
				t.Fatalf("create invite: %d", w.Code)
			}
			data := t.TempDir()
			var redeem, collect atomic.Int32
			var firstToken string
			var savedBeforeCollect atomic.Bool
			var out strings.Builder
			var warningBeforeCollect [2]bool
			var requestBodies [2][]byte
			addr, pin := newTLSServer(t, func(w http.ResponseWriter, r *http.Request) {
				body, e := io.ReadAll(r.Body)
				if e != nil {
					t.Error(e)
					return
				}
				r.Body = io.NopCloser(bytes.NewReader(body))
				if r.URL.Path == "/v1/pair/redeem" {
					redeem.Add(1)
				}
				if r.URL.Path == "/v1/pair/collect" {
					n := collect.Add(1)
					if n <= 2 {
						requestBodies[n-1] = body
						warningBeforeCollect[n-1] = strings.Contains(out.String(), "正在用已保存的会话继续领取")
					}
					if n == 1 {
						files, _ := filepath.Glob(filepath.Join(data, ".join-collect-*"))
						savedBeforeCollect.Store(len(files) == 1)
						if approved {
							a := request("POST", "/v1/admin/pairings/approve", map[string]any{"pairing_id": invite.ID, "resources": []string{"echo"}}, admin)
							if a.Code != 200 {
								t.Errorf("approve: %d", a.Code)
							}
						}
						rec := httptest.NewRecorder()
						handler.ServeHTTP(rec, r)
						var response struct {
							Token string `json:"node_token"`
						}
						if json.Unmarshal(rec.Body.Bytes(), &response) != nil || rec.Code != 200 {
							t.Errorf("collect: %d", rec.Code)
						}
						firstToken = response.Token
						conn, _, e := w.(http.Hijacker).Hijack()
						if e != nil {
							t.Error(e)
							return
						}
						_ = conn.Close()
						return
					}
				}
				handler.ServeHTTP(w, r)
			})
			opts := JoinOptions{Addrs: []string{addr}, Pin: pin, PairingID: invite.ID, Secret: invite.Secret, DeviceName: "resume-device", Platform: "linux", Offered: []string{"echo"}, DataDir: data, NoService: true, Out: &out, SelfCheckDeps: &joinSelfCheckDeps{goos: "linux", goarch: "amd64"}}
			_, err = Join(opts)
			if err == nil || !strings.Contains(err.Error(), "join-collect-unknown") {
				t.Errorf("first join must report unknown: %v", err)
			}
			if !savedBeforeCollect.Load() {
				t.Error("session absent before first collect")
			}
			files, _ := filepath.Glob(filepath.Join(data, ".join-collect-*"))
			if len(files) != 1 {
				t.Errorf("saved sessions: %d", len(files))
			}
			if redeem.Load() != 1 || collect.Load() != 1 {
				t.Fatalf("first request counts: %d/%d", redeem.Load(), collect.Load())
			}
			if !approved {
				w = request("POST", "/v1/admin/pairings/approve", map[string]any{"pairing_id": invite.ID, "resources": []string{"echo"}}, admin)
				if w.Code != 200 {
					t.Fatalf("approve: %d", w.Code)
				}
			}
			result, err := Join(opts)
			if err != nil || result == nil {
				t.Fatalf("resume: %v", err)
			}
			if redeem.Load() != 1 || collect.Load() != 2 {
				t.Fatalf("request counts: %d/%d", redeem.Load(), collect.Load())
			}
			if warningBeforeCollect[0] || !warningBeforeCollect[1] {
				t.Fatalf("resume warning before collect: %v", warningBeforeCollect)
			}
			if !bytes.Equal(requestBodies[0], requestBodies[1]) {
				t.Fatal("resumed collect payload differs")
			}
			files, _ = filepath.Glob(filepath.Join(data, ".join-collect-*"))
			if len(files) != 0 {
				t.Fatal("completed session remains")
			}
			if approved {
				cfg, e := ReadNodeConfig(filepath.Join(data, NodeConfigFilename))
				if e != nil {
					t.Fatal(e)
				}
				token, e := ReadNodeToken(cfg)
				if e != nil {
					t.Fatal(e)
				}
				if firstToken == "" || firstToken == token {
					t.Fatal("token was not rotated")
				}
				old := request("GET", "/v1/node/files/missing", nil, firstToken)
				fresh := request("GET", "/v1/node/files/missing", nil, token)
				if old.Code != http.StatusUnauthorized || fresh.Code != http.StatusNotFound {
					t.Fatalf("token authentication old=%d fresh=%d", old.Code, fresh.Code)
				}
			}
		})
	}
	t.Run("timeout then rejected", func(t *testing.T) {
		var redeem, collect atomic.Int32
		addr, pin := newTLSServer(t, func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/v1/pair/redeem":
				redeem.Add(1)
				_, _ = io.WriteString(w, `{"state":"pending"}`)
			case "/v1/pair/collect":
				if collect.Add(1) == 1 {
					_, _ = io.WriteString(w, `{"state":"pending"}`)
				} else {
					w.WriteHeader(http.StatusBadRequest)
					_, _ = io.WriteString(w, `{"error":"PAIRING_REJECTED"}`)
				}
			}
		})
		data := t.TempDir()
		opts := JoinOptions{Addrs: []string{addr}, Pin: pin, PairingID: "p_test", Secret: "secret-test", SessionKey: "session-test", DeviceName: "device-test", Platform: "linux", Offered: []string{"echo"}, DataDir: data, NoService: true, PollInterval: time.Second, PollDeadline: time.Millisecond, SelfCheckDeps: &joinSelfCheckDeps{goos: "linux", goarch: "amd64"}}
		_, err := Join(opts)
		files, _ := filepath.Glob(filepath.Join(data, ".join-collect-*"))
		if err == nil || !strings.Contains(err.Error(), "timed out") || len(files) != 1 {
			t.Fatalf("timeout err=%v sessions=%d", err, len(files))
		}
		_, err = Join(opts)
		files, _ = filepath.Glob(filepath.Join(data, ".join-collect-*"))
		if err == nil || !strings.Contains(err.Error(), "需要新邀请") || strings.Contains(err.Error(), "device remove") || len(files) != 0 || redeem.Load() != 1 || collect.Load() != 2 {
			t.Fatalf("rejection err=%v sessions=%d requests=%d/%d", err, len(files), redeem.Load(), collect.Load())
		}
	})
	t.Run("timeout then approved", func(t *testing.T) {
		var redeem, collect atomic.Int32
		addr, pin := newTLSServer(t, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/v1/pair/redeem" {
				redeem.Add(1)
				_, _ = io.WriteString(w, `{"state":"pending"}`)
				return
			}
			if collect.Add(1) == 1 {
				_, _ = io.WriteString(w, `{"state":"pending"}`)
			} else {
				_, _ = io.WriteString(w, `{"state":"approved","device":"device-test","node_token":"token-test"}`)
			}
		})
		data := t.TempDir()
		opts := JoinOptions{Addrs: []string{addr}, Pin: pin, PairingID: "p_test", Secret: "secret-test", DeviceName: "device-test", Platform: "linux", Offered: []string{"echo"}, DataDir: data, NoService: true, PollInterval: time.Second, PollDeadline: time.Millisecond, SelfCheckDeps: &joinSelfCheckDeps{goos: "linux", goarch: "amd64"}}
		_, err := Join(opts)
		if err == nil || !strings.Contains(err.Error(), "timed out") {
			t.Fatalf("first join: %v", err)
		}
		result, err := Join(opts)
		files, _ := filepath.Glob(filepath.Join(data, ".join-collect-*"))
		if err != nil || result == nil || len(files) != 0 || redeem.Load() != 1 || collect.Load() != 2 {
			t.Fatalf("resume err=%v sessions=%d requests=%d/%d", err, len(files), redeem.Load(), collect.Load())
		}
	})

	t.Run("incomplete response body", func(t *testing.T) {
		var collects atomic.Int32
		addr, pin := newTLSServer(t, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/v1/pair/redeem" {
				_, _ = io.WriteString(w, `{"state":"pending"}`)
				return
			}
			collects.Add(1)
			conn, rw, e := w.(http.Hijacker).Hijack()
			if e != nil {
				t.Error(e)
				return
			}
			_, _ = fmt.Fprint(rw, "HTTP/1.1 200 OK\r\nContent-Length: 100\r\n\r\n{")
			_ = rw.Flush()
			_ = conn.Close()
		})
		data := t.TempDir()
		_, err := Join(JoinOptions{Addrs: []string{addr}, Pin: pin, PairingID: "p_test", Secret: "secret-test", SessionKey: "session-test", DeviceName: "device-test", Platform: "linux", Offered: []string{"echo"}, DataDir: data, NoService: true, SelfCheckDeps: &joinSelfCheckDeps{goos: "linux", goarch: "amd64"}})
		files, _ := filepath.Glob(filepath.Join(data, ".join-collect-*"))
		if err == nil || !strings.Contains(err.Error(), "join-collect-unknown") || !strings.Contains(err.Error(), "换发新令牌") || strings.Contains(err.Error(), "secret-test") || strings.Contains(err.Error(), "session-test") || len(files) != 1 || collects.Load() != 1 {
			t.Fatalf("partial response err=%v sessions=%d collects=%d", err, len(files), collects.Load())
		}
	})
	t.Run("gateway error preserves code and message", func(t *testing.T) {
		addr, pin := newTLSServer(t, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/v1/pair/redeem" {
				_, _ = io.WriteString(w, `{"state":"pending"}`)
				return
			}
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, `{"error":"PAIRING_RATE_LIMITED","message":"gateway says wait"}`)
		})
		_, err := Join(JoinOptions{Addrs: []string{addr}, Pin: pin, PairingID: "p_test", Secret: "secret-test", SessionKey: "session-test", DeviceName: "device-test", Platform: "linux", Offered: []string{"echo"}, DataDir: t.TempDir(), NoService: true, SelfCheckDeps: &joinSelfCheckDeps{goos: "linux", goarch: "amd64"}})
		if !proto.Is(err, proto.PAIRING_RATE_LIMITED) || !strings.Contains(err.Error(), "gateway says wait") || !strings.Contains(err.Error(), "会话已保留，重新运行同一条命令可继续") || strings.Contains(err.Error(), "secret-test") || strings.Contains(err.Error(), "session-test") {
			t.Fatalf("gateway error: %v", err)
		}
	})
	t.Run("invalid error response hides body", func(t *testing.T) {
		addr, pin := newTLSServer(t, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/v1/pair/redeem" {
				_, _ = io.WriteString(w, `{"state":"pending"}`)
				return
			}
			w.WriteHeader(http.StatusBadGateway)
			_, _ = io.WriteString(w, "secret-test session-test")
		})
		_, err := Join(JoinOptions{Addrs: []string{addr}, Pin: pin, PairingID: "p_test", Secret: "secret-test", SessionKey: "session-test", DeviceName: "device-test", Platform: "linux", Offered: []string{"echo"}, DataDir: t.TempDir(), NoService: true, SelfCheckDeps: &joinSelfCheckDeps{goos: "linux", goarch: "amd64"}})
		if err == nil || strings.Contains(err.Error(), "secret-test") || strings.Contains(err.Error(), "session-test") || !strings.Contains(err.Error(), "502") {
			t.Fatalf("invalid response: %v", err)
		}
	})
	t.Run("save failure stops before collect", func(t *testing.T) {
		previous := tokenProtector
		tokenProtector = failingJoinProtector{}
		t.Cleanup(func() { tokenProtector = previous })
		var collects atomic.Int32
		addr, pin := newTLSServer(t, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/v1/pair/collect" {
				collects.Add(1)
			}
			_, _ = io.WriteString(w, `{"state":"pending"}`)
		})
		_, err := Join(JoinOptions{Addrs: []string{addr}, Pin: pin, PairingID: "p_test", Secret: "secret-test", DeviceName: "device-test", Platform: "linux", Offered: []string{"echo"}, DataDir: t.TempDir(), NoService: true, SelfCheckDeps: &joinSelfCheckDeps{goos: "linux", goarch: "amd64"}})
		if err == nil || !strings.Contains(err.Error(), "邀请已兑换") || !strings.Contains(err.Error(), "需要新邀请") || collects.Load() != 0 {
			t.Fatalf("save error=%v collects=%d", err, collects.Load())
		}
	})

}
