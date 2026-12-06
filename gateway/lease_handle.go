package gateway

import (
	"crypto/subtle"
	"strings"

	"github.com/zlxlabs/agent-remote-use/lease"
	"github.com/zlxlabs/agent-remote-use/proto"
)

// 租约持有凭证（#215/#494）：secret 由客户端前置生成，网关只在
// POST /v1/leases 收 holder_key_hash（secret 的 SHA-256 hex，proto.HashLeaseSecret）
// 并落库；客户端出示句柄 <lease_id>.<secret> 才能以持有者身份操作租约。
// 租约号保持公开标识（status、BUSY、审计、admin 回收），secret 不进日志、
// 审计、status、BUSY、发给节点的帧。
const errLeaseHandleMsg = "lease handle required"

// parseLeaseHandle 拆出 lease_id 与 secret；不是句柄形状时返回
// UNAUTHORIZED lease handle required（裸租约号与缺 secret 同样拒绝）。
func parseLeaseHandle(raw string) (id, secret string, err error) {
	id, secret, found := strings.Cut(raw, ".")
	if !found || id == "" || secret == "" {
		return "", "", proto.NewError(proto.UNAUTHORIZED, errLeaseHandleMsg)
	}
	return id, secret, nil
}

// authorizeLeaseHandle 校验持有者出示的 secret：旧租约（holder_key_hash
// 为 NULL）一律拒绝，不做兼容；令牌一致与 secret 哈希一致（常数时间比较）。
// 哈希统一走 proto.HashLeaseSecret（与令牌哈希同一算法，#494）。
func authorizeLeaseHandle(l *lease.Lease, id *identity, secret string) error {
	if l.HolderKeyHash == "" || l.HolderTokenID != id.tokenID ||
		subtle.ConstantTimeCompare([]byte(proto.HashLeaseSecret(secret)), []byte(l.HolderKeyHash)) != 1 {
		return proto.NewError(proto.UNAUTHORIZED, errLeaseHandleMsg)
	}
	return nil
}

// holderLease 是持有者操作入口的统一前置：句柄拆解 → 取租约 → 校验
// 令牌 + secret。错误一律 UNAUTHORIZED lease handle required 或 NOT_FOUND。
func (g *Gateway) holderLease(rawHandle string, id *identity) (*lease.Lease, error) {
	leaseID, secret, err := parseLeaseHandle(rawHandle)
	if err != nil {
		return nil, err
	}
	l, err := g.getLease(leaseID)
	if err != nil {
		return nil, err
	}
	if err := authorizeLeaseHandle(l, id, secret); err != nil {
		return nil, err
	}
	return l, nil
}

// validHolderLabel 校验 holder 标签：1–64 个可打印 ASCII（含空格，不含
// 其他控制字符）。标签只用于排查展示，不参与鉴权。
func validHolderLabel(s string) bool {
	if len(s) == 0 || len(s) > 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 || s[i] > 0x7E {
			return false
		}
	}
	return true
}
