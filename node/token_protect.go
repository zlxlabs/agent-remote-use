package node

import (
	"strings"
)

// dpapiTokenPrefix 标记 DPAPI 保护的令牌格式：dpapi1: + base64 密文
// （CryptProtectData 输出）。写入一律带前缀；读取遇到无前缀的旧明文
// 照常返回，M1/M2 已装设备不受影响。
const dpapiTokenPrefix = "dpapi1:"

// nodeTokenProtector 是节点令牌落盘/读取的加解密注入点：Windows 用当前
// 用户 DPAPI（token_protect_windows.go），其余平台恒等写明文
// （token_protect_other.go）。Decrypt 只收到去前缀后的密文载荷。
type nodeTokenProtector interface {
	Encrypt(token string) (string, error)
	Decrypt(payload string) (string, error)
}

// tokenProtector 是当前进程的令牌保护器；包级变量仅为测试注入（替换必须
// 恢复），生产路径不改它。node 包测试不用 t.Parallel，替换是安全的。
var tokenProtector = newPlatformTokenProtector()

// decodeNodeTokenBlob 识别 dpapi1: 前缀并还原明文令牌：带前缀走保护器解密
// （解不开直接报错上抛，不回退明文）；无前缀按旧明文原样返回。
func decodeNodeTokenBlob(p nodeTokenProtector, raw []byte) (string, error) {
	tok := strings.TrimSpace(string(raw))
	if !strings.HasPrefix(tok, dpapiTokenPrefix) {
		return tok, nil
	}
	return p.Decrypt(strings.TrimPrefix(tok, dpapiTokenPrefix))
}
