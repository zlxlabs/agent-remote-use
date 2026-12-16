// Package tlspin 是网关 SPKI 指纹固定（pin）的唯一实现：pin 格式与校验、
// 全仓唯一的 http.Client 构造点。客户端（client 包）与节点（node 包）共用；
// 网关侧经 gateway.TLSPin 产出 pin 后也用它核对格式。只 import 标准库。
package tlspin

import (
	"bytes"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/zlxlabs/agent-remote-use/proto"
)

// PinPrefix 是网关公钥指纹的前缀；指纹对象是叶子证书的
// SubjectPublicKeyInfo DER 的 SHA-256（不是整张证书），十六进制小写。
const PinPrefix = "sha256:"

// PinOf 计算 pin：叶子证书 SubjectPublicKeyInfo DER 的 SHA-256，
// 格式 sha256:<64 位小写十六进制>。
func PinOf(cert tls.Certificate) (string, error) {
	if len(cert.Certificate) == 0 {
		return "", proto.NewError(proto.INTERNAL, "certificate chain is empty")
	}
	leaf, err := x509.ParseCertificate(cert.Certificate[0])
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(leaf.RawSubjectPublicKeyInfo)
	return PinPrefix + hex.EncodeToString(sum[:]), nil
}

// parsePin 校验 pin 格式并返回期望的 SPKI 摘要字节。
func parsePin(pin string) ([]byte, error) {
	bad := func() error {
		return proto.NewError(proto.GATEWAY_PIN_INVALID, "gateway pin must be "+PinPrefix+"<64 hex chars>, for example the output of 'aru gateway tls-pin'")
	}
	rest, ok := strings.CutPrefix(pin, PinPrefix)
	if !ok || len(rest) != 64 {
		return nil, bad()
	}
	sum, err := hex.DecodeString(rest)
	if err != nil || hex.EncodeToString(sum) != rest {
		return nil, bad()
	}
	return sum, nil
}

// verifyPeerPin 是 tls.Config.VerifyPeerCertificate 回调：只认叶子证书
// SPKI 等于 pin 的服务器。设了 pin 就不走系统 CA、不校验主机名与有效期——
// pin 本身就是信任锚，比对不等时握手失败，HTTP 请求（含令牌）从未发出。
func verifyPeerPin(rawCerts [][]byte, want []byte) error {
	if len(rawCerts) == 0 {
		return proto.NewError(proto.GATEWAY_PIN_MISMATCH, "gateway sent no certificate")
	}
	leaf, err := x509.ParseCertificate(rawCerts[0])
	if err != nil {
		return proto.NewError(proto.GATEWAY_PIN_MISMATCH, "gateway certificate cannot be parsed")
	}
	sum := sha256.Sum256(leaf.RawSubjectPublicKeyInfo)
	if !bytes.Equal(sum[:], want) {
		return proto.NewError(proto.GATEWAY_PIN_MISMATCH, "gateway certificate does not match the pinned fingerprint; you may be connecting to the wrong gateway, or the gateway identity was rebuilt")
	}
	return nil
}

// PinnedHTTPClient 是全仓唯一的 http.Client 构造点（客户端与节点共用）：
// pin 为空返回普通客户端（现行行为）；pin 非空时网关 URL 必须是 https，
// transport 只认叶子 SPKI 等于 pin 的服务器。构造即校验，设了 pin 但 URL
// 不是 https 或格式非法时在此报错，任何请求都不会发出。
func PinnedHTTPClient(gatewayURL, pin string, timeout time.Duration) (*http.Client, error) {
	if pin == "" {
		return &http.Client{Timeout: timeout}, nil
	}
	want, err := parsePin(pin)
	if err != nil {
		return nil, err
	}
	u, err := url.Parse(gatewayURL)
	if err != nil {
		return nil, proto.NewError(proto.BAD_REQUEST, "invalid gateway URL: "+err.Error())
	}
	if u.Scheme != "https" {
		return nil, proto.NewError(proto.GATEWAY_PIN_REQUIRES_HTTPS, "a gateway pin requires an https:// gateway URL; refusing to send the token over plaintext")
	}
	// InsecureSkipVerify 与 VerifyPeerCertificate 成对使用：跳过系统 CA 与
	// 主机名校验，由回调单独认 pin（Go pin 校验的标准形状）。
	tr := &http.Transport{
		// Bound idle connections and release them after inactivity in long-lived clients.
		MaxIdleConnsPerHost: 2,
		IdleConnTimeout:     90 * time.Second,
		TLSClientConfig: &tls.Config{
			MinVersion:         tls.VersionTLS12,
			InsecureSkipVerify: true,
			VerifyPeerCertificate: func(rawCerts [][]byte, _ [][]*x509.Certificate) error {
				return verifyPeerPin(rawCerts, want)
			},
		},
	}
	return &http.Client{Transport: tr, Timeout: timeout}, nil
}
