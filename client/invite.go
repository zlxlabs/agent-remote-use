package client

import (
	"encoding/base64"
	"encoding/json"
	"net/url"
	"strings"
	"time"

	"github.com/zlxlabs/agent-remote-use/internal/tlspin"
	"github.com/zlxlabs/agent-remote-use/proto"
)

const invitePrefix = "aru1:"

// InviteRelease 写入邀请串 / 解码时与本机比对的 aru 版本。
// 默认与 cmd/aru 未注入 ldflags 时的 "dev" 一致；main.go 不在本卡范围。
var InviteRelease = "dev"

type Invite struct {
	V         int      `json:"v"`
	Release   string   `json:"release"`
	Addrs     []string `json:"addrs"`
	Pin       string   `json:"pin"`
	PairingID string   `json:"pairing_id"`
	Secret    string   `json:"secret"`
}

func EncodeInvite(inv Invite) (string, error) {
	inv.V = 1
	inv.Release = InviteRelease
	if err := validateInvite(inv); err != nil {
		return "", err
	}
	raw, err := json.Marshal(inv)
	if err != nil {
		return "", err
	}
	return invitePrefix + base64.RawURLEncoding.EncodeToString(raw), nil
}

func DecodeInvite(s string) (Invite, error) {
	rest, ok := strings.CutPrefix(s, invitePrefix)
	if !ok {
		return Invite{}, proto.NewError(proto.INVITE_INVALID, "invite must start with "+invitePrefix)
	}
	raw, err := base64.RawURLEncoding.DecodeString(rest)
	if err != nil {
		return Invite{}, proto.NewError(proto.INVITE_INVALID, "invite payload is not base64url")
	}
	var inv Invite
	if err := json.Unmarshal(raw, &inv); err != nil {
		return Invite{}, proto.NewError(proto.INVITE_INVALID, "invite payload is not json")
	}
	if inv.V != 1 {
		return Invite{}, proto.NewError(proto.INVITE_VERSION_MISMATCH, "invite v must be 1")
	}
	if inv.Release != InviteRelease {
		return Invite{}, proto.NewError(proto.INVITE_VERSION_MISMATCH, "invite release does not match this aru")
	}
	if err := validateInvite(inv); err != nil {
		return Invite{}, err
	}
	return inv, nil
}

func validateInvite(inv Invite) error {
	if len(inv.Addrs) == 0 || inv.Pin == "" || inv.PairingID == "" || inv.Secret == "" {
		return proto.NewError(proto.INVITE_INVALID, "invite fields addrs, pin, pairing_id, secret are required")
	}
	for _, a := range inv.Addrs {
		u, err := url.Parse(a)
		if err != nil || u.Scheme != "https" || u.Host == "" {
			return proto.NewError(proto.INVITE_INVALID, "invite addrs must be https URLs")
		}
	}
	if _, err := tlspin.PinnedHTTPClient(inv.Addrs[0], inv.Pin, time.Second); err != nil {
		return err
	}
	return nil
}
