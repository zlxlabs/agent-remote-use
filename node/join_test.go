package node

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zlxlabs/agent-remote-use/adapter/desktop"
	"github.com/zlxlabs/agent-remote-use/internal/tlspin"
	"github.com/zlxlabs/agent-remote-use/lease"
	"github.com/zlxlabs/agent-remote-use/proto"
)

// newTLSServer 起一个自签 TLS 服务并给出其 SPKI pin（与 tlspin 同对象计算）。
// 注意 httptest 的服务端证书是 stdlib 里固定的 localhostCert：任意两台
// httptest TLS 服务的 SPKI 相同，不能用来构造「pin 不匹配」的诱饵；
// 需要不同证书时用 newSelfSignedServer。
func newTLSServer(t *testing.T, h http.HandlerFunc) (urlStr, pin string) {
	t.Helper()
	srv := httptest.NewTLSServer(h)
	t.Cleanup(srv.Close)
	sum := sha256.Sum256(srv.Certificate().RawSubjectPublicKeyInfo)
	return srv.URL, tlspin.PinPrefix + hex.EncodeToString(sum[:])
}

// newSelfSignedServer 起一个证书每次随机生成的 TLS 服务。
func newSelfSignedServer(t *testing.T, h http.Handler) (urlStr, pin string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "127.0.0.1"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:              []string{"127.0.0.1"},
		IPAddresses:           []net.IP{net.ParseIP("127.0.0.1")},
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{
		Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}},
		MinVersion:   tls.VersionTLS12,
	})
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: h}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	parsed, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(parsed.RawSubjectPublicKeyInfo)
	return "https://" + ln.Addr().String(), tlspin.PinPrefix + hex.EncodeToString(sum[:])
}

// hitCounter 记录 TLS 握手成功后真正到达 HTTP 层的请求：pin 不匹配时客户端
// 在握手阶段中止，这里必须保持 0——「请求从未发出」的服务端证据。
type hitCounter struct {
	mu   sync.Mutex
	reqs map[string][][]byte
}

func newHitCounter() *hitCounter { return &hitCounter{reqs: map[string][][]byte{}} }

func (c *hitCounter) record(r *http.Request) {
	b, _ := io.ReadAll(r.Body)
	c.mu.Lock()
	c.reqs[r.URL.Path] = append(c.reqs[r.URL.Path], b)
	c.mu.Unlock()
}

func (c *hitCounter) count(path string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.reqs[path])
}

func (c *hitCounter) body(path string, i int) []byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.reqs[path][i]
}

// TestJoinRedeemCollectAcrossAddrsWritesFiles 全链路：首地址 pin 不匹配
// （HTTP 层零命中）、次地址兑换成功；collect 两次 pending 后 approved；
// node.json / node.token 落盘字节与权限符合契约；输出含「等待控制端批准」
// 与最终命令，且不含 secret / 会话密钥 / 节点令牌。
func TestJoinRedeemCollectAcrossAddrsWritesFiles(t *testing.T) {
	hits := newHitCounter()
	redeemOK := func(w http.ResponseWriter, r *http.Request) {
		hits.record(r)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"state":"pending"}`))
	}
	collectCalls := 0
	collectOK := func(w http.ResponseWriter, r *http.Request) {
		hits.record(r)
		collectCalls++
		w.Header().Set("Content-Type", "application/json")
		if collectCalls <= 2 {
			_, _ = w.Write([]byte(`{"state":"pending"}`))
			return
		}
		_, _ = w.Write([]byte(`{"state":"approved","device":"dev-9","node_token":"tok-9"}`))
	}
	realMux := http.NewServeMux()
	realMux.HandleFunc("/v1/pair/redeem", redeemOK)
	realMux.HandleFunc("/v1/pair/collect", collectOK)
	realURL, realPin := newSelfSignedServer(t, realMux)
	decoyHits := newHitCounter()
	decoyURL, _ := newTLSServer(t, func(w http.ResponseWriter, r *http.Request) {
		decoyHits.record(r)
		w.WriteHeader(http.StatusInternalServerError)
	})

	dir := t.TempDir()
	joinPath := filepath.Join(t.TempDir(), "bin")
	var out strings.Builder
	opts := JoinOptions{
		Addrs: []string{decoyURL, realURL}, Pin: realPin,
		PairingID: "p_unit1", Secret: "sec-unit",
		DeviceName: "u1", Offered: []string{"echo"},
		DataDir: dir, PollInterval: time.Millisecond, PollDeadline: 10 * time.Second,
		Out: &out, NoService: true, AllowExec: true, EnvPath: joinPath, EnvPathSet: true,
	}
	res, err := Join(opts)
	if err != nil {
		t.Fatal(err)
	}
	if res.Gateway != realURL || res.Device != "dev-9" {
		t.Fatalf("result = %+v", res)
	}
	if hits.count("/v1/pair/redeem") != 1 || hits.count("/v1/pair/collect") != 3 {
		t.Fatalf("hits redeem=%d collect=%d, want 1/3", hits.count("/v1/pair/redeem"), hits.count("/v1/pair/collect"))
	}
	if decoyHits.count("/v1/pair/redeem") != 0 || decoyHits.count("/v1/pair/collect") != 0 {
		t.Fatal("pin mismatch decoy received HTTP requests")
	}

	// 跨发布边界：断言 join 实际发出的 redeem 请求体（producer payload）。
	var redeem map[string]any
	if err := json.Unmarshal(hits.body("/v1/pair/redeem", 0), &redeem); err != nil {
		t.Fatal(err)
	}
	sessionKey, _ := redeem["session_key"].(string)
	if redeem["pairing_id"] != "p_unit1" || redeem["secret"] != "sec-unit" ||
		redeem["device_name"] != "u1" || redeem["platform"] != runtime.GOOS {
		t.Fatalf("redeem body = %s", hits.body("/v1/pair/redeem", 0))
	}
	if fmt.Sprint(redeem["offered_resources"]) != "[echo]" {
		t.Fatalf("offered_resources = %v", redeem["offered_resources"])
	}
	if len(sessionKey) < 32 {
		t.Fatalf("session key too short: %d chars", len(sessionKey))
	}
	for i := 0; i < 3; i++ {
		var coll map[string]any
		if err := json.Unmarshal(hits.body("/v1/pair/collect", i), &coll); err != nil ||
			coll["pairing_id"] != "p_unit1" || coll["session_key"] != sessionKey {
			t.Fatalf("collect body %d = %s err=%v", i, hits.body("/v1/pair/collect", i), err)
		}
	}

	// 落盘字节与权限。
	cfgPath := filepath.Join(dir, NodeConfigFilename)
	fi, err := os.Stat(cfgPath)
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("node.json stat perm=%v err=%v", fi.Mode().Perm(), err)
	}
	ti, err := os.Stat(filepath.Join(dir, NodeTokenFilename))
	if err != nil || ti.Mode().Perm() != 0o600 {
		t.Fatalf("node.token stat perm=%v err=%v", ti.Mode().Perm(), err)
	}
	raw, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	var cfg NodeConfigFile
	if err := json.Unmarshal(raw, &cfg); err != nil {
		t.Fatal(err)
	}
	if cfg.Gateway != realURL || cfg.GatewayPin != realPin || cfg.Device != "dev-9" || cfg.Path != joinPath ||
		cfg.TokenFile != filepath.Join(dir, NodeTokenFilename) || fmt.Sprint(cfg.Resources) != "[echo]" || !cfg.AllowExec {
		t.Fatalf("node.json = %s", raw)
	}
	if !strings.Contains(string(raw), "\"allow_exec\": true") || !strings.Contains(string(raw), `"path": "`+joinPath+`"`) {
		t.Fatalf("node.json bytes missing allow_exec=true or path=%q: %s", joinPath, raw)
	}
	tokb, err := os.ReadFile(filepath.Join(dir, NodeTokenFilename))
	if err != nil || strings.TrimSpace(string(tokb)) != "tok-9" {
		t.Fatalf("node.token = %s err=%v", tokb, err)
	}

	// stdout：状态与下一步命令；秘密一律不出现。
	got := out.String()
	if !strings.Contains(got, "等待控制端批准") || !strings.Contains(got, "记录节点子进程 PATH（来源：flag）："+joinPath) {
		t.Fatalf("output missing waiting or PATH source line:\n%s", got)
	}
	lines := strings.Split(strings.TrimSpace(got), "\n")
	if last := lines[len(lines)-1]; last != "aru node run --config "+cfgPath {
		t.Fatalf("last line = %q", last)
	}
	for _, secret := range []string{"sec-unit", sessionKey, "tok-9"} {
		if strings.Contains(got, secret) {
			t.Fatalf("output leaks %q:\n%s", secret, got)
		}
	}
}

// TestJoinReusesExistingNodeConfigPath 锁重新 join 不丢弃已记录 PATH，且忽略新的调用环境。
func TestJoinReusesExistingNodeConfigPath(t *testing.T) {
	hits := newHitCounter()
	urlStr, pin := newApprovedJoinServer(t, hits)
	dir := t.TempDir()
	existingPath := filepath.Join(t.TempDir(), "existing-bin")
	if err := WriteNodeConfig(dir, NodeConfigFile{
		Gateway: "https://old.invalid", GatewayPin: "sha256:" + strings.Repeat("ab", 32),
		Device: "old-device", Path: existingPath,
	}, "old-token"); err != nil {
		t.Fatal(err)
	}
	callerPath := t.TempDir()
	t.Setenv("PATH", callerPath)
	var out strings.Builder
	_, err := Join(JoinOptions{
		Addrs: []string{urlStr}, Pin: pin, PairingID: "p-reuse-path", Secret: "secret",
		DeviceName: "reuse-path", Offered: []string{"echo"}, DataDir: dir,
		PollInterval: time.Millisecond, PollDeadline: time.Second, Out: &out, NoService: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := ReadNodeConfig(filepath.Join(dir, NodeConfigFilename))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Path != existingPath || !strings.Contains(out.String(), "记录节点子进程 PATH（来源：existing）："+existingPath) {
		t.Fatalf("joined path=%q output=%q, want existing path %q", cfg.Path, out.String(), existingPath)
	}
}

// TestJoinAllAddrsPinMismatchMakesNoRequest 全部地址 pin 不匹配：以
// GATEWAY_PIN_MISMATCH 失败，所有服务端 HTTP 层零命中，不写任何文件。
// 改坏 nextAddr（比如 pin 不匹配也停住）或改坏耗尽时的错误选择，本测试变红。
func TestJoinAllAddrsPinMismatchMakesNoRequest(t *testing.T) {
	decoy1, _ := newTLSServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	})
	decoy2, _ := newTLSServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	})
	unusedPin := tlspin.PinPrefix + strings.Repeat("ab", 32)
	dir := t.TempDir()
	_, err := Join(JoinOptions{
		Addrs: []string{decoy1, decoy2}, Pin: unusedPin,
		PairingID: "p_x", Secret: "s_x", DeviceName: "u1", Offered: []string{"echo"},
		DataDir: dir, PollInterval: time.Millisecond, PollDeadline: time.Second,
	})
	if !proto.Is(err, proto.GATEWAY_PIN_MISMATCH) {
		t.Fatalf("err = %v, want GATEWAY_PIN_MISMATCH", err)
	}
	if _, statErr := os.Stat(filepath.Join(dir, NodeConfigFilename)); !os.IsNotExist(statErr) {
		t.Fatalf("node.json written on failure: %v", statErr)
	}
}

// TestJoinRedeemRejectedFailsFast 网关回结构化错误（PAIRING_REJECTED）后
// 不得尝试下一地址：若错误地换址，第二地址（不同证书）会把最终错误改成
// GATEWAY_PIN_MISMATCH，本测试变红。
func TestJoinRedeemRejectedFailsFast(t *testing.T) {
	rejected, rejectedPin := newTLSServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":"PAIRING_REJECTED"}`))
	})
	second, _ := newTLSServer(t, func(w http.ResponseWriter, r *http.Request) {
		t.Error("second address must not be reached after a structured rejection")
		w.WriteHeader(http.StatusInternalServerError)
	})
	_, err := Join(JoinOptions{
		Addrs: []string{rejected, second}, Pin: rejectedPin,
		PairingID: "p_r", Secret: "s_r", DeviceName: "u1", Offered: []string{"echo"},
		DataDir: t.TempDir(), PollInterval: time.Millisecond, PollDeadline: time.Second,
	})
	if !proto.Is(err, proto.PAIRING_REJECTED) {
		t.Fatalf("err = %v, want PAIRING_REJECTED", err)
	}
}

// TestJoinCollectDeadlineExits collect 一直 pending 时按注入的截止退出，
// 不写文件；至少轮询两次证明在循环而非一次即退。
func TestJoinCollectDeadlineExits(t *testing.T) {
	hits := newHitCounter()
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/pair/redeem", func(w http.ResponseWriter, r *http.Request) {
		hits.record(r)
		_, _ = w.Write([]byte(`{"state":"pending"}`))
	})
	mux.HandleFunc("/v1/pair/collect", func(w http.ResponseWriter, r *http.Request) {
		hits.record(r)
		_, _ = w.Write([]byte(`{"state":"pending"}`))
	})
	urlStr, pin := newTLSServer(t, mux.ServeHTTP)
	dir := t.TempDir()
	_, err := Join(JoinOptions{
		Addrs: []string{urlStr}, Pin: pin,
		PairingID: "p_d", Secret: "s_d", DeviceName: "u1", Offered: []string{"echo"},
		DataDir: dir, PollInterval: time.Millisecond, PollDeadline: 100 * time.Millisecond,
	})
	if err == nil || !strings.Contains(err.Error(), "timed out waiting for approval") {
		t.Fatalf("err = %v, want timeout", err)
	}
	if hits.count("/v1/pair/collect") < 2 {
		t.Fatalf("collect polled %d times, want >= 2", hits.count("/v1/pair/collect"))
	}
	if _, statErr := os.Stat(filepath.Join(dir, NodeConfigFilename)); !os.IsNotExist(statErr) {
		t.Fatalf("node.json written on timeout: %v", statErr)
	}
}

// TestJoinPathPolicyBeforeRedeem locks platform-specific caller PATH handling.
func TestJoinPathPolicyBeforeRedeem(t *testing.T) {
	callerPath := t.TempDir() + string(filepath.ListSeparator)
	cases := []struct {
		name, platform string
		explicit       bool
		wantError      bool
		wantPath       bool
		wantRedeem     int
	}{
		{"windows inherits and omits caller PATH", "windows", false, false, false, 1},
		{"darwin rejects caller PATH empty entry", "darwin", false, true, false, 0},
		{"windows rejects explicit empty PATH", "windows", true, true, false, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("PATH", callerPath)
			redeemCalls := 0
			urlStr, pin := newTLSServer(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/v1/pair/redeem" {
					redeemCalls++
					_, _ = w.Write([]byte(`{"state":"pending"}`))
					return
				}
				_, _ = w.Write([]byte(`{"state":"approved","device":"path-device","node_token":"path-token"}`))
			})
			var out strings.Builder
			dataDir := t.TempDir()
			opts := JoinOptions{
				Addrs: []string{urlStr}, Pin: pin, PairingID: "p-path-policy", Secret: "secret",
				DeviceName: "path-policy", Offered: []string{"echo"}, DataDir: dataDir,
				Platform: tc.platform, EnvPathSet: tc.explicit, Out: &out, NoService: true,
				PollInterval: time.Millisecond, PollDeadline: time.Second,
				SelfCheckDeps: &joinSelfCheckDeps{goos: "linux", goarch: "amd64"},
			}
			if tc.platform == "windows" {
				opts.Runner = &windowsXMLRunner{}
				opts.LockAcquire = func(string, time.Time) (func() error, error) {
					return func() error { return nil }, nil
				}
			}
			result, err := Join(opts)
			if tc.wantError {
				if err == nil || !strings.HasPrefix(err.Error(), "node-env-path-invalid") {
					t.Fatalf("Join error = %v, want node-env-path-invalid", err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			if redeemCalls != tc.wantRedeem {
				t.Fatalf("redeem calls = %d, want %d", redeemCalls, tc.wantRedeem)
			}
			if !tc.wantError {
				raw, err := os.ReadFile(result.ConfigPath)
				if err != nil {
					t.Fatal(err)
				}
				hasPath := strings.Contains(string(raw), `"path"`)
				if hasPath != tc.wantPath {
					t.Fatalf("node.json path presence=%t, want %t: %s", hasPath, tc.wantPath, raw)
				}
				if tc.platform == "windows" && !strings.Contains(out.String(), "未记录节点子进程 PATH（windows 继承登录环境）") {
					t.Fatalf("output = %q, want inherited PATH explanation", out.String())
				}
			}
		})
	}
}

// TestJoinSelfCheckBeforeRedeem 数据目录不可建（路径被同名文件占用）时在
// 兑换前失败——redeem 零命中证明自检先于兑换，不消耗 TTL。
func TestJoinSelfCheckBeforeRedeem(t *testing.T) {
	blocked := false
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/pair/redeem", func(w http.ResponseWriter, r *http.Request) {
		blocked = true
		_, _ = w.Write([]byte(`{"state":"pending"}`))
	})
	urlStr, pin := newTLSServer(t, mux.ServeHTTP)
	fileAsDir := filepath.Join(t.TempDir(), "occupied")
	if err := os.WriteFile(fileAsDir, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := Join(JoinOptions{
		Addrs: []string{urlStr}, Pin: pin,
		PairingID: "p_c", Secret: "s_c", DeviceName: "u1", Offered: []string{"echo"},
		DataDir: fileAsDir, PollInterval: time.Millisecond, PollDeadline: time.Second,
	})
	if err == nil {
		t.Fatal("join succeeded with an unusable data dir")
	}
	if blocked {
		t.Fatal("redeem ran before the self-check passed")
	}
}

// TestNextAddrDecision 锁换址判据：pin 不匹配与传输层失败换下一地址；
// 网关已回结构化错误即停。
func TestNextAddrDecision(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"pin mismatch", proto.NewError(proto.GATEWAY_PIN_MISMATCH, "x"), true},
		{"wrapped pin mismatch", fmt.Errorf("post: %w", proto.NewError(proto.GATEWAY_PIN_MISMATCH, "x")), true},
		{"transport error", errors.New("dial tcp 127.0.0.1:1: connect: connection refused"), true},
		{"pairing rejected", proto.NewError(proto.PAIRING_REJECTED, "x"), false},
		{"bad request", proto.NewError(proto.BAD_REQUEST, "x"), false},
	}
	for _, tc := range cases {
		if got := nextAddr(tc.err); got != tc.want {
			t.Fatalf("%s: nextAddr = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// newApprovedJoinServer 起一个 redeem 立即 pending、collect 立即 approved 的
// 假网关，并记录命中，供服务安装与 desktop 申报的 join 单测复用。
func newApprovedJoinServer(t *testing.T, hits *hitCounter) (urlStr, pin string) {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/pair/redeem", func(w http.ResponseWriter, r *http.Request) {
		hits.record(r)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"state":"pending"}`))
	})
	mux.HandleFunc("/v1/pair/collect", func(w http.ResponseWriter, r *http.Request) {
		hits.record(r)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"state":"approved","device":"dev-svc","node_token":"tok-svc"}`))
	})
	return newSelfSignedServer(t, http.HandlerFunc(mux.ServeHTTP))
}

// TestJoinInstallsServiceAfterWritingConfig 锁 join 默认行为：写完
// node.json 之后才调安装器，传给它 aru 绝对路径、config 绝对路径与数据
// 目录，并要求重启以重读刚写入的凭据；成功后打印服务状态、不再打手工命令。
// 改坏调用顺序、漏传 Restart 或装完后仍打手工命令，本测试变红。
func TestJoinInstallsServiceAfterWritingConfig(t *testing.T) {
	hits := newHitCounter()
	urlStr, pin := newApprovedJoinServer(t, hits)
	dir := t.TempDir()
	var gotOpts ServiceInstallOptions
	install := func(so ServiceInstallOptions) (*ServiceInstallResult, error) {
		gotOpts = so
		if _, err := os.Stat(filepath.Join(so.DataDir, NodeConfigFilename)); err != nil {
			t.Errorf("install ran before node.json was written: %v", err)
		}
		return &ServiceInstallResult{DefinitionPath: "/Users/u/Library/LaunchAgents/com.zlxlabs.aru-node.plist", Status: ServiceInstalled}, nil
	}
	var out strings.Builder
	res, err := Join(JoinOptions{
		Addrs: []string{urlStr}, Pin: pin, PairingID: "p_svc", Secret: "s_svc",
		DeviceName: "svc-dev", Offered: []string{"echo"}, DataDir: dir,
		PollInterval: time.Millisecond, PollDeadline: time.Second,
		Out: &out, InstallService: install,
	})
	if err != nil {
		t.Fatal(err)
	}
	if gotOpts.ArUPath == "" || !filepath.IsAbs(gotOpts.ArUPath) {
		t.Fatalf("install ArUPath = %q, want absolute path", gotOpts.ArUPath)
	}
	if gotOpts.ConfigPath != filepath.Join(dir, NodeConfigFilename) || gotOpts.DataDir != dir || !gotOpts.Restart {
		t.Fatalf("install opts = %+v, want config/data paths and Restart=true", gotOpts)
	}
	if res.ConfigPath != gotOpts.ConfigPath {
		t.Fatalf("result config path = %q", res.ConfigPath)
	}
	got := out.String()
	if !strings.Contains(got, "常驻服务已安装并启动") {
		t.Fatalf("output missing installed line:\n%s", got)
	}
	if strings.Contains(got, "aru node run") {
		t.Fatalf("output must not print the manual command when the service is installed:\n%s", got)
	}
}

// TestJoinNoServiceKeepsManualCommand --no-service：不调安装器，最后一行
// 仍是 M1 的手工命令。
func TestJoinNoServiceKeepsManualCommand(t *testing.T) {
	hits := newHitCounter()
	urlStr, pin := newApprovedJoinServer(t, hits)
	dir := t.TempDir()
	installCalled := false
	var out strings.Builder
	_, err := Join(JoinOptions{
		Addrs: []string{urlStr}, Pin: pin, PairingID: "p_ns", Secret: "s_ns",
		DeviceName: "ns-dev", Offered: []string{"echo"}, DataDir: dir,
		PollInterval: time.Millisecond, PollDeadline: time.Second,
		Out: &out, NoService: true,
		InstallService: func(ServiceInstallOptions) (*ServiceInstallResult, error) {
			installCalled = true
			return nil, errors.New("must not install with --no-service")
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if installCalled {
		t.Fatal("--no-service still invoked the installer")
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if last := lines[len(lines)-1]; last != "aru node run --config "+filepath.Join(dir, NodeConfigFilename) {
		t.Fatalf("last line = %q, want the manual command", last)
	}
}

// TestJoinInstallFailurePreservesConfig 安装失败：node.json / node.token
// 已写盘保留，JoinResult 非空带 ConfigPath，错误点名「配置已写、安装失败」
// 并附手工命令。吞掉错误或删除配置，本测试变红。
func TestJoinInstallFailurePreservesConfig(t *testing.T) {
	hits := newHitCounter()
	urlStr, pin := newApprovedJoinServer(t, hits)
	dir := t.TempDir()
	res, err := Join(JoinOptions{
		Addrs: []string{urlStr}, Pin: pin, PairingID: "p_fail", Secret: "s_fail",
		DeviceName: "fail-dev", Offered: []string{"echo"}, DataDir: dir,
		PollInterval: time.Millisecond, PollDeadline: time.Second,
		InstallService: func(ServiceInstallOptions) (*ServiceInstallResult, error) {
			return nil, errors.New("boom from installer")
		},
	})
	if err == nil || !strings.Contains(err.Error(), "node config written to") ||
		!strings.Contains(err.Error(), "boom from installer") || !strings.Contains(err.Error(), "aru node run --config") {
		t.Fatalf("err = %v, want config-written + installer failure + manual command", err)
	}
	if res == nil || res.ConfigPath != filepath.Join(dir, NodeConfigFilename) {
		t.Fatalf("res = %+v, want non-nil result with config path", res)
	}
	if _, statErr := os.Stat(filepath.Join(dir, NodeConfigFilename)); statErr != nil {
		t.Fatalf("node.json lost after install failure: %v", statErr)
	}
	if _, statErr := os.Stat(filepath.Join(dir, NodeTokenFilename)); statErr != nil {
		t.Fatalf("node.token lost after install failure: %v", statErr)
	}
}

// TestJoinDarwinInstallRequiresGuiSession 行为验收 4：Mac 非 Aqua 会话时经
// 真实 InstallNodeService（darwin 流程）报
// service-install-requires-gui-session，node.json 仍保留、错误附手工命令。
func TestJoinDarwinInstallRequiresGuiSession(t *testing.T) {
	hits := newHitCounter()
	urlStr, pin := newApprovedJoinServer(t, hits)
	dir := t.TempDir()
	res, err := Join(JoinOptions{
		Addrs: []string{urlStr}, Pin: pin, PairingID: "p_gui", Secret: "s_gui",
		DeviceName: "gui-dev", Offered: []string{"echo"}, DataDir: dir,
		PollInterval: time.Millisecond, PollDeadline: time.Second,
		InstallService: func(so ServiceInstallOptions) (*ServiceInstallResult, error) {
			so.Goos = "darwin"
			so.HomeDir = t.TempDir()
			so.UID = 501
			so.Runner = &recordingRunner{}
			so.SessionKind = func(CommandRunner) error {
				return errors.New(`service-install-requires-gui-session: launchd manager is "Background", not the Aqua graphical session`)
			}
			return InstallNodeService(so)
		},
	})
	if err == nil || !strings.Contains(err.Error(), "service-install-requires-gui-session") ||
		!strings.Contains(err.Error(), "aru node run --config") {
		t.Fatalf("err = %v, want gui-session sentinel + manual command", err)
	}
	if res == nil || res.ConfigPath == "" {
		t.Fatalf("res = %+v, want non-nil result", res)
	}
	if _, statErr := os.Stat(filepath.Join(dir, NodeConfigFilename)); statErr != nil {
		t.Fatalf("node.json must survive a gui-session install failure: %v", statErr)
	}
}

// TestJoinDeclaresDesktopWhenDesktopBin 行为验收 5（join 侧）：带
// DesktopBin 时 redeem 申报 [echo desktop]，node.json 写 desktop_bin。
func TestJoinDeclaresDesktopWhenDesktopBin(t *testing.T) {
	hits := newHitCounter()
	urlStr, pin := newApprovedJoinServer(t, hits)
	dir := t.TempDir()
	bin := filepath.Join(t.TempDir(), "agent-desktop")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	_, err := Join(JoinOptions{
		Addrs: []string{urlStr}, Pin: pin, PairingID: "p_dt", Secret: "s_dt",
		DeviceName: "dt-dev", Offered: []string{"echo", lease.ResourceDesktop}, DesktopBin: bin,
		DataDir: dir, PollInterval: time.Millisecond, PollDeadline: time.Second,
		WaitPermissions: testDurationPtr(0),
		InstallService: func(ServiceInstallOptions) (*ServiceInstallResult, error) {
			return &ServiceInstallResult{DefinitionPath: dir, Status: ServiceUnchanged}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	var redeem map[string]any
	if err := json.Unmarshal(hits.body("/v1/pair/redeem", 0), &redeem); err != nil {
		t.Fatal(err)
	}
	wantOffered := fmt.Sprint([]string{"echo", lease.ResourceDesktop})
	if fmt.Sprint(redeem["offered_resources"]) != wantOffered {
		t.Fatalf("offered_resources = %v, want %s", redeem["offered_resources"], wantOffered)
	}
	raw, err := os.ReadFile(filepath.Join(dir, NodeConfigFilename))
	if err != nil {
		t.Fatal(err)
	}
	var cfg NodeConfigFile
	if err := json.Unmarshal(raw, &cfg); err != nil {
		t.Fatal(err)
	}
	if cfg.DesktopBin != bin || fmt.Sprint(cfg.Resources) != wantOffered {
		t.Fatalf("node.json = %s", raw)
	}
}

// TestJoinRejectsDesktopOfferBinMismatch desktop 申报与 desktop_bin 必须同
// 起同落：只申报无 bin、只有 bin 不申报都在兑换前拒绝（redeem 零命中）。
func TestJoinRejectsDesktopOfferBinMismatch(t *testing.T) {
	hits := newHitCounter()
	urlStr, pin := newApprovedJoinServer(t, hits)
	bin := filepath.Join(t.TempDir(), "agent-desktop")
	if err := os.WriteFile(bin, []byte("x"), 0o755); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name       string
		offered    []string
		desktopBin string
	}{
		{"desktop offered without bin", []string{"echo", lease.ResourceDesktop}, ""},
		{"bin without desktop offer", []string{"echo"}, bin},
	}
	for _, tc := range cases {
		_, err := Join(JoinOptions{
			Addrs: []string{urlStr}, Pin: pin, PairingID: "p_mm", Secret: "s_mm",
			DeviceName: "mm-dev", Offered: tc.offered, DesktopBin: tc.desktopBin,
			DataDir: t.TempDir(), PollInterval: time.Millisecond, PollDeadline: time.Second,
		})
		if err == nil || !strings.Contains(err.Error(), "desktop") {
			t.Fatalf("%s: err = %v, want desktop agreement error", tc.name, err)
		}
	}
	if hits.count("/v1/pair/redeem") != 0 {
		t.Fatal("redeem ran before the desktop agreement check")
	}
}

// TestFindDesktopBin 行为验收 5（定位规则）：aru 同目录的 agent-desktop 返回
// 绝对路径；缺失返回空串；同名目录不算。改坏定位路径（比如找 bin/ 子目录）
// 本测试变红。
func TestFindDesktopBin(t *testing.T) {
	dir := t.TempDir()
	if got := FindDesktopBin(filepath.Join(dir, "aru")); got != "" {
		t.Fatalf("missing binary: got %q, want empty", got)
	}
	bin := filepath.Join(dir, "agent-desktop")
	if err := os.WriteFile(bin, []byte("x"), 0o755); err != nil {
		t.Fatal(err)
	}
	if got := FindDesktopBin(filepath.Join(dir, "aru")); got != bin {
		t.Fatalf("got %q, want %q", got, bin)
	}
	if err := os.Remove(bin); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	if got := FindDesktopBin(filepath.Join(dir, "aru")); got != "" {
		t.Fatalf("directory named agent-desktop: got %q, want empty", got)
	}
}

// TestNodeDesktopBinRegistersDesktopAdapter 行为验收 5（node 侧）：
// --config 模式把 desktop_bin 传给 node.Config 后，desktop 适配器被注册且
// 参数就是该路径。改坏 main.go 的传递或 attachDesktop 的 DesktopBin 分支，
// 本测试变红（main.go 的传递由 cmd/aru e2e 的 config 冲突用例覆盖符号，
// 这里锁适配器注册语义）。
func TestNodeDesktopBinRegistersDesktopAdapter(t *testing.T) {
	n, err := New(Config{
		GatewayURL: "https://gw.example:8443", Token: "tok", Device: "dt-node",
		DataDir: t.TempDir(), DesktopBin: "/opt/aru/agent-desktop",
	})
	if err != nil {
		t.Fatal(err)
	}
	inv, ok := n.inv[lease.ResourceDesktop]
	if !ok {
		t.Fatal("desktop adapter not registered from desktop_bin")
	}
	a, ok := inv.(*desktop.Adapter)
	if !ok {
		t.Fatalf("inv[desktop] is %T, want *desktop.Adapter", inv)
	}
	if a.Bin != "/opt/aru/agent-desktop" {
		t.Fatalf("adapter Bin = %q, want /opt/aru/agent-desktop", a.Bin)
	}
	declared := false
	for _, d := range n.cfg.Decls {
		if d.Resource == lease.ResourceDesktop {
			declared = true
		}
	}
	if !declared {
		t.Fatalf("desktop declaration missing from hello decls: %+v", n.cfg.Decls)
	}
}

// TestRejoinPreservesFSRoots exercises the published file through the node consumer.
func TestRejoinPreservesFSRoots(t *testing.T) {
	for _, platform := range []string{"linux", "windows"} {
		t.Run(platform, func(t *testing.T) {
			hits := newHitCounter()
			url, pin := newApprovedJoinServer(t, hits)
			dir, root := t.TempDir(), t.TempDir()
			configPath := filepath.Join(dir, NodeConfigFilename)
			if err := WriteNodeConfig(dir, NodeConfigFile{Gateway: "https://old.invalid", GatewayPin: "old", Device: "old", AllowFS: true, FSRoots: []string{root}}, "old-token"); err != nil {
				t.Fatal(err)
			}
			opts := JoinOptions{Addrs: []string{url}, Pin: pin, PairingID: "p-roots", Secret: "secret", DeviceName: "device", Offered: []string{"echo"}, DataDir: dir, Platform: platform, AllowFS: true, PollInterval: time.Millisecond, PollDeadline: time.Second}
			if platform == "linux" {
				opts.EnvPath, opts.EnvPathSet, opts.NoService = t.TempDir(), true, true
			} else {
				taskName := mustWindowsJoinTaskName(t, configPath)
				opts.Runner = &windowsXMLRunner{tasks: map[string][]byte{taskName: windowsJoinOwnedTask(configPath)}}
				lock := &joinLockFake{}
				opts.LockAcquire = lock.acquire
				opts.PublishWindowsTask = func(ServiceInstallOptions, *WindowsTaskOwnership) (*ServiceInstallResult, bool, error) {
					return &ServiceInstallResult{DefinitionPath: filepath.Join(dir, "task.xml"), Status: ServiceInstalled}, true, nil
				}
			}
			if _, err := Join(opts); err != nil {
				t.Fatal(err)
			}
			raw, err := os.ReadFile(configPath)
			if err != nil {
				t.Fatal(err)
			}
			var published NodeConfigFile
			if err := json.Unmarshal(raw, &published); err != nil {
				t.Fatal(err)
			}
			if len(published.FSRoots) != 1 || published.FSRoots[0] != root {
				t.Fatalf("published roots %v, want %q; bytes=%s", published.FSRoots, root, raw)
			}
			cfg, err := ReadNodeConfig(configPath)
			if err != nil {
				t.Fatal(err)
			}
			merged, err := MergeNodeConfig(cfg, NodeRunFlags{})
			if err != nil {
				t.Fatal(err)
			}
			n := newFSNodeForTest(t, merged.AllowFS, url, dir, merged.FSRoots)
			grantFSLease(n, "L-roots", lease.ResourceFS)
			outside := filepath.Join(t.TempDir(), "outside")
			if err := os.WriteFile(outside, []byte("data"), 0600); err != nil {
				t.Fatal(err)
			}
			params, err := json.Marshal(map[string]string{"path": outside})
			if err != nil {
				t.Fatal(err)
			}
			resp := n.handleCall(proto.WSMessage{CallID: "c", DispatchID: "d", LeaseID: "L-roots", Resource: lease.ResourceFS, Tool: "stat", Params: params})
			if resp.Status != proto.CallFailed || !strings.Contains(resp.Error, "outside allowed roots") {
				t.Fatalf("outside path rejection: %+v", resp)
			}
		})
	}
	for _, oldConfig := range []bool{false, true} {
		t.Run(fmt.Sprintf("empty-roots-existing-%t", oldConfig), func(t *testing.T) {
			hits := newHitCounter()
			url, pin := newApprovedJoinServer(t, hits)
			dir := t.TempDir()
			if oldConfig {
				if err := WriteNodeConfig(dir, NodeConfigFile{Gateway: "https://old.invalid", GatewayPin: "old", Device: "old"}, "old-token"); err != nil {
					t.Fatal(err)
				}
			}
			_, err := Join(JoinOptions{Addrs: []string{url}, Pin: pin, PairingID: "p-empty", Secret: "secret", DeviceName: "device", Offered: []string{"echo"}, DataDir: dir, Platform: "linux", AllowFS: true, EnvPath: t.TempDir(), EnvPathSet: true, NoService: true, PollInterval: time.Millisecond, PollDeadline: time.Second})
			if err != nil {
				t.Fatal(err)
			}
			cfg, err := ReadNodeConfig(filepath.Join(dir, NodeConfigFilename))
			if err != nil || !cfg.AllowFS || len(cfg.FSRoots) != 0 || hits.count("/v1/pair/redeem") != 1 {
				t.Fatalf("config=%+v err=%v", cfg, err)
			}
		})
	}

}

// TestRejoinUnreadableFSRootsFailsBeforeRedeem protects the old generation.
func TestRejoinUnreadableFSRootsFailsBeforeRedeem(t *testing.T) {
	for _, platform := range []string{"linux", "windows"} {
		t.Run(platform, func(t *testing.T) {
			hits := newHitCounter()
			url, pin := newApprovedJoinServer(t, hits)
			dir := t.TempDir()
			configPath := filepath.Join(dir, NodeConfigFilename)
			old := []byte(`{"fs_roots":`)
			if err := os.WriteFile(configPath, old, 0600); err != nil {
				t.Fatal(err)
			}
			tokenPath := filepath.Join(dir, NodeTokenFilename)
			if err := os.WriteFile(tokenPath, []byte("old-token"), 0600); err != nil {
				t.Fatal(err)
			}
			installed := false
			opts := JoinOptions{Addrs: []string{url}, Pin: pin, PairingID: "p-bad", Secret: "secret", DeviceName: "device", Offered: []string{"echo"}, DataDir: dir, Platform: platform, AllowFS: true, EnvPath: t.TempDir(), EnvPathSet: true, InstallService: func(ServiceInstallOptions) (*ServiceInstallResult, error) {
				installed = true
				return &ServiceInstallResult{Status: ServiceInstalled}, nil
			}}
			_, err := Join(opts)
			if err == nil || !strings.Contains(err.Error(), "rejoin-fs-roots-unreadable") || !strings.Contains(err.Error(), configPath) {
				t.Fatalf("error=%v, want fs roots failure with path", err)
			}
			if hits.count("/v1/pair/redeem") != 0 || installed {
				t.Fatal("redeem or service installation occurred")
			}
			for path, want := range map[string]string{configPath: string(old), tokenPath: "old-token"} {
				got, err := os.ReadFile(path)
				if err != nil || string(got) != want {
					t.Fatalf("%s changed: %q, %v", path, got, err)
				}
			}
		})
	}
	for _, old := range []string{`{"fs_roots":42}`, `{"allow_fs":"invalid","fs_roots":[]}`, `null`} {
		t.Run(old, func(t *testing.T) {
			hits := newHitCounter()
			url, pin := newApprovedJoinServer(t, hits)
			dir := t.TempDir()
			configPath := filepath.Join(dir, NodeConfigFilename)
			if err := os.WriteFile(configPath, []byte(old), 0600); err != nil {
				t.Fatal(err)
			}
			_, err := Join(JoinOptions{Addrs: []string{url}, Pin: pin, PairingID: "p-invalid", Secret: "secret", DeviceName: "device", Offered: []string{"echo"}, DataDir: dir, Platform: "linux", AllowFS: true, EnvPath: t.TempDir(), EnvPathSet: true, NoService: true})
			if err == nil || !strings.Contains(err.Error(), "rejoin-fs-roots-unreadable") || !strings.Contains(err.Error(), configPath) || hits.count("/v1/pair/redeem") != 0 {
				t.Fatalf("error=%v redeem=%d", err, hits.count("/v1/pair/redeem"))
			}
			got, err := os.ReadFile(configPath)
			if err != nil || string(got) != old {
				t.Fatalf("config changed: %q, %v", got, err)
			}
		})
	}

}

// TestRejoinReadsRootsAfterApproval checks the configuration at publication time.
func TestRejoinReadsRootsAfterApproval(t *testing.T) {
	for _, platform := range []string{"linux", "windows"} {
		for _, scenario := range []string{"narrow", "from-empty", "deleted", "corrupt"} {
			t.Run(platform+"/"+scenario, func(t *testing.T) {
				dir, rootA, rootB := t.TempDir(), t.TempDir(), t.TempDir()
				path := filepath.Join(dir, NodeConfigFilename)
				roots := []string{rootA, rootB}
				if scenario == "from-empty" {
					roots = nil
				}
				old := NodeConfigFile{Gateway: "https://old.invalid", GatewayPin: "old", Device: "old", AllowFS: true, FSRoots: roots}
				if err := WriteNodeConfig(dir, old, "old-token"); err != nil {
					t.Fatal(err)
				}
				old.FSRoots = []string{rootA}
				changed, err := json.Marshal(old)
				if err != nil {
					t.Fatal(err)
				}
				if scenario == "corrupt" {
					changed = []byte(`{"fs_roots":`)
				}
				tokenBefore, err := os.ReadFile(filepath.Join(dir, NodeTokenFilename))
				if err != nil {
					t.Fatal(err)
				}
				hits := newHitCounter()
				mux := http.NewServeMux()
				mux.HandleFunc("/v1/pair/redeem", func(w http.ResponseWriter, r *http.Request) {
					hits.record(r)
					_, _ = w.Write([]byte(`{"state":"pending"}`))
				})
				mux.HandleFunc("/v1/pair/collect", func(w http.ResponseWriter, r *http.Request) {
					hits.record(r)
					var err error
					if scenario == "deleted" {
						err = os.Remove(path)
					} else {
						err = os.WriteFile(path, changed, 0600)
					}
					if err != nil {
						t.Errorf("change old config: %v", err)
					}
					_, _ = w.Write([]byte(`{"state":"approved","device":"dev-svc","node_token":"tok-svc"}`))
				})
				url, pin := newSelfSignedServer(t, mux)
				published := false
				opts := JoinOptions{Addrs: []string{url}, Pin: pin, PairingID: "p-changed", Secret: "secret", DeviceName: "device", Offered: []string{"echo"}, DataDir: dir, Platform: platform, AllowFS: true, EnvPath: t.TempDir(), EnvPathSet: true, PollInterval: time.Millisecond, PollDeadline: time.Second}
				if platform == "windows" {
					taskName := mustWindowsJoinTaskName(t, path)
					opts.Runner = &windowsXMLRunner{tasks: map[string][]byte{taskName: windowsJoinOwnedTask(path)}}
					lock := &joinLockFake{}
					opts.LockAcquire = lock.acquire
					opts.PublishWindowsTask = func(ServiceInstallOptions, *WindowsTaskOwnership) (*ServiceInstallResult, bool, error) {
						published = true
						return &ServiceInstallResult{DefinitionPath: filepath.Join(dir, "task.xml"), Status: ServiceInstalled}, true, nil
					}
				} else {
					opts.InstallService = func(ServiceInstallOptions) (*ServiceInstallResult, error) {
						published = true
						return &ServiceInstallResult{Status: ServiceInstalled}, nil
					}
				}
				_, joinErr := Join(opts)
				if hits.count("/v1/pair/collect") != 1 {
					t.Fatal("approval callback did not run")
				}
				if scenario == "deleted" || scenario == "corrupt" {
					if joinErr == nil || !strings.Contains(joinErr.Error(), "rejoin-fs-roots-unreadable") || !strings.Contains(joinErr.Error(), path) || published {
						t.Fatalf("error=%v published=%v", joinErr, published)
					}
					got, err := os.ReadFile(path)
					if scenario == "deleted" && !os.IsNotExist(err) {
						t.Fatalf("deleted config recreated: %s %v", got, err)
					}
					if scenario == "corrupt" && (err != nil || string(got) != string(changed)) {
						t.Fatalf("corrupt config changed: %s %v", got, err)
					}
					tokenAfter, err := os.ReadFile(filepath.Join(dir, NodeTokenFilename))
					if err != nil || !bytes.Equal(tokenAfter, tokenBefore) {
						t.Fatalf("token changed: before=%q after=%q err=%v", tokenBefore, tokenAfter, err)
					}
					return
				}
				if joinErr != nil {
					t.Fatal(joinErr)
				}
				raw, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				var cfg NodeConfigFile
				if err := json.Unmarshal(raw, &cfg); err != nil {
					t.Fatal(err)
				}
				if len(cfg.FSRoots) != 1 || cfg.FSRoots[0] != rootA {
					t.Fatalf("published roots=%v; bytes=%s", cfg.FSRoots, raw)
				}
			})
		}
	}
}

// TestRejoinDanglingConfigSymlinkRejectsBeforeRedeem distinguishes a missing target from a fresh install.
func TestRejoinDanglingConfigSymlinkRejectsBeforeRedeem(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, NodeConfigFilename)
	if err := os.Symlink(filepath.Join(dir, "missing.json"), path); err != nil {
		t.Fatal(err)
	}
	hits := newHitCounter()
	url, pin := newApprovedJoinServer(t, hits)
	_, err := Join(JoinOptions{Addrs: []string{url}, Pin: pin, PairingID: "p-link", Secret: "secret", DeviceName: "device", Offered: []string{"echo"}, DataDir: dir, Platform: "linux", AllowFS: true, EnvPath: t.TempDir(), EnvPathSet: true, NoService: true})
	if err == nil || !strings.Contains(err.Error(), "rejoin-fs-roots-unreadable") || !strings.Contains(err.Error(), path) || hits.count("/v1/pair/redeem") != 0 {
		t.Fatalf("error=%v redeem=%d", err, hits.count("/v1/pair/redeem"))
	}
	info, err := os.Lstat(path)
	if err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("symlink changed: %v %v", info, err)
	}
}

// TestRejoinWindowsRejectsConfigWrittenDuringPublish locks the publication gap:
// a node.json planted inside PublishWindowsTask must survive when fs is enabled.
func TestRejoinWindowsRejectsConfigWrittenDuringPublish(t *testing.T) {
	plantFile := func(path, root string) []byte {
		t.Helper()
		raw := []byte(`{"allow_fs":true,"fs_roots":["` + root + `"]}\n`)
		if err := os.WriteFile(path, raw, 0o600); err != nil {
			t.Fatal(err)
		}
		return raw
	}
	joinDuringPublish := func(t *testing.T, allowFS bool, plant func(path string)) (configPath string, err error, runs int, held bool) {
		t.Helper()
		hits := newHitCounter()
		url, pin := newApprovedJoinServer(t, hits)
		dir := t.TempDir()
		configPath = filepath.Join(dir, NodeConfigFilename)
		if err := WriteNodeConfig(dir, NodeConfigFile{Gateway: "https://old.invalid", GatewayPin: "old", Device: "old", AllowFS: true}, "old-token"); err != nil {
			t.Fatal(err)
		}
		taskName := mustWindowsJoinTaskName(t, configPath)
		runner := &windowsXMLRunner{tasks: map[string][]byte{taskName: windowsJoinOwnedTask(configPath)}}
		lock := &joinLockFake{}
		published := false
		_, err = Join(JoinOptions{
			Addrs: []string{url}, Pin: pin, PairingID: "p-gap", Secret: "secret", DeviceName: "device",
			Offered: []string{"echo"}, DataDir: dir, Platform: "windows", AllowFS: allowFS,
			PollInterval: time.Millisecond, PollDeadline: time.Second,
			Runner: runner, LockAcquire: lock.acquire,
			PublishWindowsTask: func(ServiceInstallOptions, *WindowsTaskOwnership) (*ServiceInstallResult, bool, error) {
				published = true
				plant(configPath)
				return &ServiceInstallResult{DefinitionPath: filepath.Join(dir, "task.xml"), Status: ServiceInstalled}, true, nil
			},
		})
		if !published || hits.count("/v1/pair/collect") != 1 {
			t.Fatalf("publish=%v collect=%d", published, hits.count("/v1/pair/collect"))
		}
		return configPath, err, countSchtasksVerb(runner, "/Run"), lock.holding
	}
	t.Run("narrower-file", func(t *testing.T) {
		root := t.TempDir()
		var planted []byte
		path, err, runs, held := joinDuringPublish(t, true, func(path string) {
			planted = plantFile(path, root)
		})
		if err == nil || !strings.Contains(err.Error(), "rejoin-config-changed") || !strings.Contains(err.Error(), path) {
			t.Fatalf("error=%v, want rejoin-config-changed with %s", err, path)
		}
		got, readErr := os.ReadFile(path)
		if readErr != nil || !bytes.Equal(got, planted) {
			t.Fatalf("planted config changed: got=%q err=%v", got, readErr)
		}
		if runs != 0 || held {
			t.Fatalf("runs=%d lock held=%v, want task not started and lock released", runs, held)
		}
	})
	t.Run("dangling-symlink", func(t *testing.T) {
		path, err, runs, held := joinDuringPublish(t, true, func(path string) {
			if err := os.Symlink(filepath.Join(filepath.Dir(path), "missing.json"), path); err != nil {
				t.Fatal(err)
			}
		})
		if err == nil || !strings.Contains(err.Error(), "rejoin-config-changed") || !strings.Contains(err.Error(), path) {
			t.Fatalf("error=%v, want rejoin-config-changed with %s", err, path)
		}
		info, statErr := os.Lstat(path)
		if statErr != nil || info.Mode()&os.ModeSymlink == 0 || runs != 0 || held {
			t.Fatalf("symlink=%v err=%v runs=%d held=%v", info, statErr, runs, held)
		}
	})
	t.Run("fs-disabled-overwrites", func(t *testing.T) {
		root := t.TempDir()
		var planted []byte
		path, err, runs, held := joinDuringPublish(t, false, func(path string) {
			planted = plantFile(path, root)
		})
		if err != nil || runs != 1 || held {
			t.Fatalf("error=%v runs=%d held=%v, want overwrite and one start", err, runs, held)
		}
		got, readErr := os.ReadFile(path)
		if readErr != nil || bytes.Equal(got, planted) || !bytes.Contains(got, []byte(`"device": "dev-svc"`)) {
			t.Fatalf("config was not replaced: %s err=%v", got, readErr)
		}
	})
}
