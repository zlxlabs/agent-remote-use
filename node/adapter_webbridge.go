package node

import (
	"github.com/zlxlabs/agent-remote-use/adapter/webbridge"
	"github.com/zlxlabs/agent-remote-use/proto"
)

func init() {
	registerSessionBinder("browser:", func(resource string, params []byte, leaseID string) ([]byte, error) {
		profile, ok := webbridge.ProfileFromResource(resource)
		if !ok {
			return nil, proto.NewError(proto.BAD_REQUEST, "invalid browser profile resource")
		}
		return webbridge.BindSession(params, leaseID, profile)
	})
}

func attachWebBridge(n *Node) {
	profiles, err := webbridge.LoadProfiles(n.cfg.DataDir)
	if err != nil {
		proto.Log("-", "-", n.cfg.Device, "webbridge config: "+err.Error())
		return
	}
	for _, profile := range profiles {
		adapter, err := webbridge.New(webbridge.Config{DataDir: n.cfg.DataDir, Profile: profile})
		if err != nil {
			proto.Log("-", "-", n.cfg.Device, "webbridge profile config: "+err.Error())
			continue
		}
		resource := "browser:" + profile.Name
		n.inv[resource] = adapter
		if err := adapter.Start(); err != nil {
			proto.Log("-", "-", n.cfg.Device, "webbridge start unavailable resource="+resource+" error="+err.Error())
		}
	}
}
