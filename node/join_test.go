package node

import (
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

	"github.com/zlxlabs/agent-remote-use/internal/tlspin"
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
	var out strings.Builder
	opts := JoinOptions{
		Addrs: []string{decoyURL, realURL}, Pin: realPin,
		PairingID: "p_unit1", Secret: "sec-unit",
		DeviceName: "u1", Offered: []string{"echo"},
		DataDir: dir, PollInterval: time.Millisecond, PollDeadline: 10 * time.Second,
		Out: &out,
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
	if cfg.Gateway != realURL || cfg.GatewayPin != realPin || cfg.Device != "dev-9" ||
		cfg.TokenFile != filepath.Join(dir, NodeTokenFilename) || fmt.Sprint(cfg.Resources) != "[echo]" {
		t.Fatalf("node.json = %s", raw)
	}
	tokb, err := os.ReadFile(filepath.Join(dir, NodeTokenFilename))
	if err != nil || strings.TrimSpace(string(tokb)) != "tok-9" {
		t.Fatalf("node.token = %s err=%v", tokb, err)
	}

	// stdout：状态与下一步命令；秘密一律不出现。
	got := out.String()
	if !strings.Contains(got, "等待控制端批准") {
		t.Fatalf("output missing waiting line:\n%s", got)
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
