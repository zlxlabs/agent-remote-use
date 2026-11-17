//go:build !windows

package node

import "fmt"

// identityProtector 是非 Windows 平台的令牌保护器：写入恒等（明文落盘，
// 与 M1/M2 字节兼容）；读取遇到 dpapi1: 密文直接报错——DPAPI 密文离开
// 产生它的 Windows 用户就无法还原，fail fast 不猜。
type identityProtector struct{}

func (identityProtector) Encrypt(token string) (string, error) { return token, nil }

func (identityProtector) Decrypt(payload string) (string, error) {
	return "", fmt.Errorf("node token is dpapi-protected and can only be read by the Windows user that created it")
}

func newPlatformTokenProtector() nodeTokenProtector { return identityProtector{} }
