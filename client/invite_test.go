package client

import (
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"

	"github.com/zlxlabs/agent-remote-use/proto"
)

func validTestPin() string {
	return "sha256:" + strings.Repeat("ab", 32)
}

func TestEncodeDecodeInviteRoundTrip(t *testing.T) {
	in := Invite{
		Addrs:     []string{"https://127.0.0.1:8443", "https://10.0.0.1:8443"},
		Pin:       validTestPin(),
		PairingID: "p_abc",
		Secret:    "s3cret",
	}
	s, err := EncodeInvite(in)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(s, invitePrefix) {
		t.Fatalf("prefix: %s", s)
	}
	out, err := DecodeInvite(s)
	if err != nil {
		t.Fatal(err)
	}
	if out.V != 1 || out.Release != InviteRelease || out.PairingID != in.PairingID || out.Secret != in.Secret || out.Pin != in.Pin {
		t.Fatalf("roundtrip: %+v", out)
	}
	if len(out.Addrs) != 2 || out.Addrs[0] != in.Addrs[0] || out.Addrs[1] != in.Addrs[1] {
		t.Fatalf("addrs: %v", out.Addrs)
	}
}

func TestDecodeInviteErrors(t *testing.T) {
	good := Invite{Addrs: []string{"https://127.0.0.1:1"}, Pin: validTestPin(), PairingID: "p_1", Secret: "x"}
	enc, err := EncodeInvite(good)
	if err != nil {
		t.Fatal(err)
	}
	rawJSON := func(v any) string {
		t.Helper()
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return invitePrefix + base64.RawURLEncoding.EncodeToString(b)
	}

	cases := []struct {
		name string
		in   string
		code string
	}{
		{"prefix", "xxx" + enc[len(invitePrefix):], proto.INVITE_INVALID},
		{"v", rawJSON(map[string]any{"v": 2, "release": InviteRelease, "addrs": good.Addrs, "pin": good.Pin, "pairing_id": "p_1", "secret": "x"}), proto.INVITE_VERSION_MISMATCH},
		{"http", rawJSON(map[string]any{"v": 1, "release": InviteRelease, "addrs": []string{"http://127.0.0.1:1"}, "pin": good.Pin, "pairing_id": "p_1", "secret": "x"}), proto.INVITE_INVALID},
		{"pin", rawJSON(map[string]any{"v": 1, "release": InviteRelease, "addrs": good.Addrs, "pin": "sha256:zz", "pairing_id": "p_1", "secret": "x"}), proto.GATEWAY_PIN_INVALID},
		{"release", rawJSON(map[string]any{"v": 1, "release": "not-this-aru", "addrs": good.Addrs, "pin": good.Pin, "pairing_id": "p_1", "secret": "x"}), proto.INVITE_VERSION_MISMATCH},
	}
	for _, tc := range cases {
		_, err := DecodeInvite(tc.in)
		if !proto.Is(err, tc.code) {
			t.Fatalf("%s: want %s got %v", tc.name, tc.code, err)
		}
	}
}
