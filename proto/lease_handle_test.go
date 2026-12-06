package proto

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"
)

// lease-handle-shape：NewLeaseHandle 生成 l_+32hex 的 lease_id 与 32hex
// 的 secret，二者都能通过自有形状校验；随机两次生成的句柄不重复。
// 改坏形状（长度、前缀、大小写）本测试红。
func TestNewLeaseHandleShape(t *testing.T) {
	seen := make(map[string]bool)
	for i := 0; i < 8; i++ {
		id, secret, err := NewLeaseHandle()
		if err != nil {
			t.Fatal(err)
		}
		if !ValidLeaseID(id) {
			t.Fatalf("lease id %q must be l_ + 32 lowercase hex", id)
		}
		if len(secret) != 32 || !isLowerHex(secret) {
			t.Fatalf("secret %q must be 32 lowercase hex", secret)
		}
		if seen[id] {
			t.Fatalf("duplicate lease id %q across generations", id)
		}
		seen[id] = true
	}
}

// hash-lease-secret：与令牌哈希同一算法（SHA-256 hex），网关以此落库
// holder_key_hash；改算法（如换盐、截断）本测试红。
func TestHashLeaseSecretMatchesTokenHashAlgorithm(t *testing.T) {
	got := HashLeaseSecret("abc")
	sum := sha256.Sum256([]byte("abc"))
	if got != hex.EncodeToString(sum[:]) {
		t.Fatalf("HashLeaseSecret(abc)=%q want sha256 hex %x", got, sum)
	}
	if got != strings.ToLower(got) || len(got) != 64 {
		t.Fatalf("hash must be 64 lowercase hex, got %q", got)
	}
}

// lease-handle-validation：ValidLeaseID/ValidSecretHash 只收正确形状；
// 大写 hex、错误长度、缺前缀、空串一律拒绝。网关与客户端共用这两个
// 谓词做 fail fast，改松任一分支会让非法凭证入库。
func TestLeaseHandleValidators(t *testing.T) {
	id := func(s string) string { return "l_" + s }
	valid32 := strings.Repeat("a1", 16)
	if !ValidLeaseID(id(valid32)) {
		t.Fatalf("valid lease id rejected")
	}
	for name, bad := range map[string]string{
		"missing prefix":  valid32,
		"wrong length":    id(valid32[:31]),
		"long":            id(valid32 + "a"),
		"uppercase":       id(strings.ToUpper(valid32)),
		"non-hex":         id(strings.Repeat("zz", 16)),
		"empty":           "",
		"wrong separator": "L_" + valid32,
	} {
		if ValidLeaseID(bad) {
			t.Fatalf("case %s: %q must not pass ValidLeaseID", name, bad)
		}
	}
	if !ValidSecretHash(valid32 + valid32) {
		t.Fatalf("valid hash rejected")
	}
	for name, bad := range map[string]string{
		"short":     valid32,
		"long":      valid32 + valid32 + "a",
		"uppercase": strings.ToUpper(valid32 + valid32),
		"non-hex":   strings.Repeat("g0", 32),
		"empty":     "",
	} {
		if ValidSecretHash(bad) {
			t.Fatalf("case %s: %q must not pass ValidSecretHash", name, bad)
		}
	}
}
