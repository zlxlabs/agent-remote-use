package gateway

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"time"

	"github.com/zlxlabs/agent-remote-use/internal/tlspin"
	"github.com/zlxlabs/agent-remote-use/proto"
)

// tlsDirName 是 dataDir 下存放网关 TLS 身份的目录名。
const tlsDirName = "tls"

// EnsureTLSIdentity 返回 dataDir 下长期 TLS 身份：tls/ 目录没有身份时生成
// ECDSA P-256 私钥与自签证书（目录 0700、私钥 0600、证书 0644），有则复用。
// 同一 dataDir 的身份长期不变，重启后 pin 不变。
func EnsureTLSIdentity(dataDir string) (tls.Certificate, error) {
	dir := filepath.Join(dataDir, tlsDirName)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return tls.Certificate{}, err
	}
	keyPath := filepath.Join(dir, "gateway-key.pem")
	certPath := filepath.Join(dir, "gateway-cert.pem")
	if _, err := os.Stat(certPath); err == nil {
		cert, err := tls.LoadX509KeyPair(certPath, keyPath)
		if err != nil {
			// 身份半损（证书在而私钥读不了）直接失败，不静默重建身份：
			// 重建会让 pin 变化，客户端 pin 校验将全体失败。
			return tls.Certificate{}, err
		}
		return cert, nil
	} else if !os.IsNotExist(err) {
		return tls.Certificate{}, err
	}
	return generateTLSIdentity(dir, keyPath, certPath)
}

// generateTLSIdentity 生成并落盘新身份。写序：先私钥后证书，以证书存在为
// 「身份完整」的判定；写证书前中断会留下无证书的私钥，下次生成整体覆盖。
func generateTLSIdentity(dir, keyPath, certPath string) (tls.Certificate, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return tls.Certificate{}, err
	}
	// pin 模式不校验主机名与有效期，SAN 与 10 年有效期只为不误导使用者；
	// KeyUsage/ExtKeyUsage 让证书在需要走系统 CA 校验时形状正确。
	tmpl := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: "aru-gateway"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().AddDate(10, 0, 0),
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		DNSNames:              []string{"localhost"},
		IPAddresses:           []net.IP{net.ParseIP("127.0.0.1")},
	}
	certDER, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return tls.Certificate{}, err
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return tls.Certificate{}, err
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certDER})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	if err := os.WriteFile(keyPath, keyPEM, 0o600); err != nil {
		return tls.Certificate{}, err
	}
	if err := os.WriteFile(certPath, certPEM, 0o644); err != nil {
		return tls.Certificate{}, err
	}
	cert, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return tls.Certificate{}, err
	}
	return cert, nil
}

// TLSPin 返回 dataDir 下已存在的网关身份的 pin。身份不存在时报错（不生成）：
// tls-pin 是只读查询，生成身份是 gateway run --tls 的职责。
func TLSPin(dataDir string) (string, error) {
	dir := filepath.Join(dataDir, tlsDirName)
	certPath := filepath.Join(dir, "gateway-cert.pem")
	if _, err := os.Stat(certPath); err != nil {
		if os.IsNotExist(err) {
			return "", proto.NewError(proto.NOT_FOUND, "no gateway TLS identity in --data-dir; run 'aru gateway run --tls' first to generate one")
		}
		return "", err
	}
	cert, err := tls.LoadX509KeyPair(certPath, filepath.Join(dir, "gateway-key.pem"))
	if err != nil {
		return "", err
	}
	return tlspin.PinOf(cert)
}

// tlsListener 把 TCP 监听升级为使用网关身份的 TLS 监听，并返回 pin 供启动日志。
func tlsListener(ln net.Listener, dataDir string) (net.Listener, string, error) {
	cert, err := EnsureTLSIdentity(dataDir)
	if err != nil {
		return nil, "", fmt.Errorf("gateway tls identity: %w", err)
	}
	pin, err := tlspin.PinOf(cert)
	if err != nil {
		return nil, "", err
	}
	conf := &tls.Config{
		Certificates: []tls.Certificate{cert},
		MinVersion:   tls.VersionTLS12,
	}
	return tls.NewListener(ln, conf), pin, nil
}
