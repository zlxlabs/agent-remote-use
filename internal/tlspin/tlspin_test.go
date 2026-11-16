package tlspin

import (
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zlxlabs/agent-remote-use/proto"
)

// pinOfX509 用与 PinOf 相同的对象（叶子 SPKI DER）从 *x509.Certificate 独立
// 计算期望指纹，供测试对照 httptest 服务端证书。
func pinOfX509(cert *x509.Certificate) string {
	sum := sha256.Sum256(cert.RawSubjectPublicKeyInfo)
	return PinPrefix + hex.EncodeToString(sum[:])
}

// TestParsePinRejectsBadFormats 只认 sha256: 前缀 + 64 位小写十六进制；
// 大写、缺字符、非 hex、无前缀都报 GATEWAY_PIN_INVALID。
func TestParsePinRejectsBadFormats(t *testing.T) {
	good := PinPrefix + strings.Repeat("ab", 32)
	if _, err := parsePin(good); err != nil {
		t.Fatalf("valid pin rejected: %v", err)
	}
	for _, bad := range []string{
		"",
		"nothex",
		strings.Repeat("ab", 32),
		PinPrefix + strings.Repeat("ab", 31),
		PinPrefix + strings.Repeat("AB", 32),
		PinPrefix + strings.Repeat("zz", 32),
	} {
		if _, err := parsePin(bad); !proto.Is(err, proto.GATEWAY_PIN_INVALID) {
			t.Fatalf("parsePin(%q) err=%v, want GATEWAY_PIN_INVALID", bad, err)
		}
	}
}

// TestPinnedHTTPClientRejectsPlainAndBadPin 构造期即拒绝：pin + http:// 报
// GATEWAY_PIN_REQUIRES_HTTPS；pin 格式非法报 GATEWAY_PIN_INVALID；pin 为空
// 保持普通客户端（现行默认行为，transport 不得被替换）。
func TestPinnedHTTPClientRejectsPlainAndBadPin(t *testing.T) {
	good := PinPrefix + strings.Repeat("ab", 32)
	if _, err := PinnedHTTPClient("http://127.0.0.1:9", good, time.Second); !proto.Is(err, proto.GATEWAY_PIN_REQUIRES_HTTPS) {
		t.Fatalf("pin + http: err=%v, want GATEWAY_PIN_REQUIRES_HTTPS", err)
	}
	if _, err := PinnedHTTPClient("https://127.0.0.1:9", "bogus", time.Second); !proto.Is(err, proto.GATEWAY_PIN_INVALID) {
		t.Fatalf("bad pin: err=%v, want GATEWAY_PIN_INVALID", err)
	}
	hc, err := PinnedHTTPClient("https://127.0.0.1:9", "", time.Second)
	if err != nil || hc == nil {
		t.Fatalf("empty pin: err=%v, want plain client", err)
	}
	if hc.Transport != nil {
		t.Fatalf("empty pin must keep default transport, got %T", hc.Transport)
	}
}

// countingHandler 记录 TLS 握手成功后实际到达 HTTP 层的请求数：pin 不匹配时
// 客户端在握手阶段中止，此计数必须为 0——这是「令牌从未发出」的服务端证据。
type countingHandler struct{ hits atomic.Int64 }

func (h *countingHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h.hits.Add(1)
	w.WriteHeader(http.StatusInternalServerError)
}

// TestPinnedHTTPClientVerifiesLeafSPKIOnServerSide 用 httptest 自签服务端
// 验证：正确 pin 请求成功；错误 pin 在 TLS 层失败且服务端 HTTP 请求数不增
// （改坏 verifyPeerPin 的比对对象——比如改用整张证书 DER——本测试变红）。
func TestPinnedHTTPClientVerifiesLeafSPKIOnServerSide(t *testing.T) {
	h := &countingHandler{}
	srv := httptest.NewTLSServer(h)
	defer srv.Close()
	good := pinOfX509(srv.Certificate())

	hc, err := PinnedHTTPClient(srv.URL, good, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := hc.Get(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if got := h.hits.Load(); got != 1 {
		t.Fatalf("server hits = %d, want 1 after good pin", got)
	}

	bad := PinPrefix + strings.Repeat("0", 64)
	badClient, err := PinnedHTTPClient(srv.URL, bad, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	_, err = badClient.Get(srv.URL)
	if err == nil {
		t.Fatal("bad pin request succeeded")
	}
	var pe *proto.Error
	if !errors.As(err, &pe) || pe.Code != proto.GATEWAY_PIN_MISMATCH {
		t.Fatalf("bad pin err=%v, want GATEWAY_PIN_MISMATCH in chain", err)
	}
	if got := h.hits.Load(); got != 1 {
		t.Fatalf("server hits = %d, want still 1: wrong pin must never reach HTTP layer", got)
	}

	// 未设 pin 维持标准系统 CA 校验：自签服务端被拒，错误不属于 pin 语义。
	plain, err := PinnedHTTPClient(srv.URL, "", 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	_, err = plain.Get(srv.URL)
	if err == nil {
		t.Fatal("self-signed server accepted without pin")
	}
	if errors.As(err, &pe) && strings.HasPrefix(pe.Code, "GATEWAY_PIN_") {
		t.Fatalf("no-pin path must not produce pin errors, got %s", pe.Code)
	}
}

// TestPinnedHTTPClientTrustsExactSPKIOnly 同一证书翻转一个 bit 的 pin 即拒：
// pin 校验的对象确实是被比较的字节，不是恒真回调（改坏回调恒返回 nil 时红）。
func TestPinnedHTTPClientTrustsExactSPKIOnly(t *testing.T) {
	h := &countingHandler{}
	srv := httptest.NewTLSServer(h)
	defer srv.Close()
	good := pinOfX509(srv.Certificate())
	sum, err := hex.DecodeString(strings.TrimPrefix(good, PinPrefix))
	if err != nil {
		t.Fatal(err)
	}
	sum[0] ^= 0xff
	hc, err := PinnedHTTPClient(srv.URL, PinPrefix+hex.EncodeToString(sum), 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = hc.Get(srv.URL); err == nil {
		t.Fatal("tampered pin accepted")
	}
	if got := h.hits.Load(); got != 0 {
		t.Fatalf("server hits = %d, want 0 for tampered pin", got)
	}
}

// TestPinOfIsLeafSPKINotWholeCert 锁 pin 的对象：叶子证书 SPKI DER 的摘要，
// 不是整张证书 DER 的摘要（改坏 PinOf 的输入对象时红）。
func TestPinOfIsLeafSPKINotWholeCert(t *testing.T) {
	srv := httptest.NewTLSServer(&countingHandler{})
	defer srv.Close()
	cert := tls.Certificate{Certificate: [][]byte{srv.Certificate().Raw}}
	pin, err := PinOf(cert)
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := x509.ParseCertificate(cert.Certificate[0])
	if err != nil {
		t.Fatal(err)
	}
	if pin != pinOfX509(leaf) {
		t.Fatalf("PinOf %s is not the leaf SPKI digest", pin)
	}
	whole := sha256.Sum256(cert.Certificate[0])
	if pin == PinPrefix+hex.EncodeToString(whole[:]) {
		t.Fatal("pin must be SPKI digest, not whole-certificate digest")
	}
}
