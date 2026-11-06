package node

import (
	"github.com/zlxlabs/agent-remote-use/adapter/webbridge"
	"github.com/zlxlabs/agent-remote-use/proto"
)

func init() {
	registerAdapterAttacher("webbridge", attachWebBridge)
	registerSessionBinder("webbridge", func(resource string, params []byte, leaseID string) ([]byte, error) {
		profile, ok := webbridge.ProfileFromResource(resource)
		if !ok {
			return nil, proto.NewError(proto.BAD_REQUEST, "invalid browser profile resource")
		}
		return webbridge.BindSession(params, leaseID, profile)
	})
}

func attachWebBridge(n *Node) error {
	profiles, err := webbridge.LoadProfiles(n.cfg.DataDir)
	if err != nil {
		return err
	}
	for _, profile := range profiles {
		adapter, err := webbridge.New(webbridge.Config{
			DataDir: n.cfg.DataDir,
			Profile: profile,
			OnLost:  n.reportWebBridgeLost,
		})
		if err != nil {
			return err
		}
		resource := "browser:" + profile.Name
		n.inv[resource] = adapter
	}
	return nil
}

func (n *Node) reportWebBridgeLost(resource, leaseID string) {
	n.reportResourceLost(proto.WSMessage{
		Type:     proto.WSResourceLost,
		Device:   n.cfg.Device,
		Resource: resource,
		LeaseID:  leaseID,
	})
}
