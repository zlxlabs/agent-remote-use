package gateway

import (
	"github.com/zlxlabs/agent-remote-use/lease"
	"github.com/zlxlabs/agent-remote-use/proto"
)

// deviceStatuses 是节点可上报的设备状态全集（设计「状态分两层」设备层）；
// 未知值拒绝，不落库。
var deviceStatuses = map[string]bool{
	proto.DeviceOnline:            true,
	proto.DeviceOffline:           true,
	proto.DeviceLocked:            true,
	proto.DevicePermissionMissing: true,
	proto.DeviceDisabled:          true,
	proto.DeviceToolUnavailable:   true,
	proto.DeviceVersionMismatch:   true,
}

func (g *Gateway) applyDeviceStatus(device, status, reason string, desktopOnly bool) error {
	if status == "" {
		return proto.NewError(proto.BAD_REQUEST, "device status required")
	}
	if !deviceStatuses[status] {
		return proto.NewError(proto.BAD_REQUEST, "unknown device status "+status)
	}
	proto.Log("-", "-", device, "device_status "+status+" "+reason)
	_, err := g.db.Exec(`UPDATE devices SET reported_status = ?, status = CASE WHEN disabled = 1 THEN ? ELSE ? END,
		last_seen = ? WHERE name = ?`, status, proto.DeviceDisabled, status, g.clock.Now().Unix(), device)
	if err != nil {
		return err
	}
	g.mu.Lock()
	g.desktopOnly[device] = desktopOnly
	g.mu.Unlock()
	// 设备恢复 online 时触发 draining 资源重验（健康检查因设备级原因
	// 失败的资源停在 draining，恢复后自动重跑）。
	if status == proto.DeviceOnline {
		g.revalidateDraining(device)
	}
	return nil
}

// deviceAllowsResource 只允许在线设备的全部资源，或 DesktopOnly 设备的浏览器资源。
// 调用方持有 g.mu；offline、disabled 及其他设备级故障始终拒绝。
func (g *Gateway) deviceAllowsResource(dev *deviceRow, resource string) bool {
	if dev.Status == proto.DeviceOnline {
		return true
	}
	if dev.Status != proto.DeviceToolUnavailable && dev.Status != proto.DevicePermissionMissing {
		return false
	}
	return g.desktopOnly[dev.Name] && lease.IsBrowser(resource)
}
