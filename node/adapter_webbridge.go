package node

import (
	"github.com/zlxlabs/agent-remote-use/adapter/webbridge"
	"github.com/zlxlabs/agent-remote-use/proto"
)

func init() {
	registerAdapterAttacher("webbridge", attachWebBridge)
	registerSessionBinder("webbridge", func(resource string, params []byte, leaseID string) ([]byte, error) {
		slot, ok := webbridge.SlotNameFromResource(resource)
		if !ok {
			return nil, proto.NewError(proto.BAD_REQUEST, "invalid browser profile resource")
		}
		return webbridge.BindSession(params, leaseID, slot)
	})
}

func attachWebBridge(n *Node) error {
	profiles, err := webbridge.LoadProfiles(n.cfg.DataDir)
	if err != nil {
		return err
	}
	for _, profile := range profiles {
		adapter, err := webbridge.New(webbridge.Config{
			DataDir:       n.cfg.DataDir,
			Profile:       profile,
			OnLost:        n.reportWebBridgeLost,
			OnReadyChange: n.notifyReadinessChange,
		})
		if err != nil {
			return err
		}
		for _, slot := range webbridge.OpenSlots(adapter) {
			n.inv[slot.Resource()] = slot
		}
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
