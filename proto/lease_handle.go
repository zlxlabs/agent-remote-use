package proto

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"strings"
)

// 租约句柄（#494 客户端前置生成）：调用方在发 POST /v1/leases 前本地生成
// lease_id 与 secret，句柄 <lease_id>.<secret> 在请求发出前已落调用方手中；
// 请求体只带 lease_id 与 holder_key_hash（secret 的 SHA-256 hex）。网关不再
// 生成 secret、不在响应里返回句柄——响应一旦丢失（超时、断连、写出失败），
// 调用方仍凭本地句柄 GET/release 认领，消灭孤儿租约。secret 明文只存在
// 调用方侧，网关只见哈希（与令牌同一哈希方式）。

// NewLeaseHandle 生成新的租约句柄：lease_id（l_ + 32 小写 hex，与 NewID
// 同形）与 secret（32 小写 hex）。secret 明文只留在调用方，不发给网关。
func NewLeaseHandle() (id, secret string, err error) {
	var leaseRaw [16]byte
	if _, err = rand.Read(leaseRaw[:]); err != nil {
		return "", "", err
	}
	var secretRaw [16]byte
	if _, err = rand.Read(secretRaw[:]); err != nil {
		return "", "", err
	}
	return "l_" + hex.EncodeToString(leaseRaw[:]), hex.EncodeToString(secretRaw[:]), nil
}

// HashLeaseSecret 计算持有凭证哈希：secret 的 SHA-256 hex（与网关令牌
// 哈希 hashToken 完全一致）。网关把它落库为 holder_key_hash。
func HashLeaseSecret(secret string) string {
	s := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(s[:])
}

// ValidLeaseID 校验客户端提交的 lease_id 形状：l_ + 32 小写 hex。
func ValidLeaseID(id string) bool {
	return len(id) == 34 && strings.HasPrefix(id, "l_") && isLowerHex(id[2:])
}

// ValidSecretHash 校验客户端提交的 holder_key_hash 形状：64 小写 hex。
func ValidSecretHash(h string) bool {
	return len(h) == 64 && isLowerHex(h)
}

func isLowerHex(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}
