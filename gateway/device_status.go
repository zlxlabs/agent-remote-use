package gateway

import "github.com/zlxlabs/agent-remote-use/proto"

func (g *Gateway) applyDeviceStatus(device, status, reason string) error {
	if status == "" {
		return proto.NewError(proto.BAD_REQUEST, "device status required")
	}
	proto.Log("-", "-", device, "device_status "+status+" "+reason)
	_, err := g.db.Exec(`UPDATE devices SET status = ?, last_seen = ? WHERE name = ?`, status, g.clock.Now().Unix(), device)
	return err
}
