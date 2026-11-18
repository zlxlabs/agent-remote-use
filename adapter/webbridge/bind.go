package webbridge

import (
	"net"
	"strings"

	"github.com/zlxlabs/agent-remote-use/proto"
)

// CheckLoopbackBinding accepts only the WebBridge --addr value supplied by the
// node's profile configuration. It deliberately does not infer a bind address
// from the daemon's health endpoint, which is always reached through loopback.
// 导出供 aru doctor 复用：doctor 对已安装节点的 webbridge.json 必须与节点
// Start 前置检查做同一判定，不复制逻辑。
func CheckLoopbackBinding(args []string) error {
	var address string
	found := false
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--addr" {
			if found || i+1 == len(args) {
				return unavailableBindAddress()
			}
			found = true
			address = args[i+1]
			i++
			continue
		}
		if value, ok := strings.CutPrefix(arg, "--addr="); ok {
			if found || value == "" {
				return unavailableBindAddress()
			}
			found = true
			address = value
		}
	}
	if !found || address == "" {
		return unavailableBindAddress()
	}
	address = strings.ReplaceAll(address, "{port}", "0")
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return unavailableBindAddress()
	}
	ip := net.ParseIP(host)
	if ip != nil && ip.IsLoopback() {
		return nil
	}
	addressClass := "hostname_or_invalid"
	switch {
	case ip != nil && ip.IsUnspecified():
		addressClass = "unspecified"
	case ip != nil && ip.IsPrivate():
		addressClass = "private"
	case ip != nil:
		addressClass = "non_loopback"
	}
	return proto.NewError(proto.TOOL_UNAVAILABLE,
		"upstream_bind_off_loopback address_class="+addressClass)
}

func unavailableBindAddress() error {
	return proto.NewError(proto.TOOL_UNAVAILABLE,
		"upstream_bind_address_unavailable address_class=unknown binding address cannot be determined from node arguments")
}
