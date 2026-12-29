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
	proto.DeviceVersionMismatch:   true,
}

func (g *Gateway) applyWSDeviceStatus(sess *wsSession, msg proto.WSMessage) error {
	device := sess.device
	seenAt := g.clock.Now().Unix()
	g.mu.Lock()
	// A frame may already have passed readLoop's superseded check before takeover.
	if g.conns[device] != sess {
		g.mu.Unlock()
		return nil
	}
	if err := g.persistReportedDeviceStatusLocked(device, msg.Status, msg.Reason, seenAt); err != nil {
		g.mu.Unlock()
		return err
	}
	recovered, readinessErr := g.applyResourceReadiness(device, sess.bootID, msg.ResourceReadiness)
	var granted []*lease.Lease
	var pumpErr error
	if readinessErr == nil && recovered {
		granted, pumpErr = g.pumpLocked(g.clock.Now().UTC(), device)
	}
	g.mu.Unlock()
	if pumpErr != nil {
		proto.Log("-", "-", device, "readiness-pump-failed "+pumpErr.Error())
	}
	if readinessErr != nil {
		return readinessErr
	}
	if msg.Status == proto.DeviceOnline {
		// Resume first so in-flight pending resources are excluded from revalidation.
		g.resumePendingReclaims(device)
		g.revalidateDraining(device)
	}
	g.pushLeaseGrants(granted)
	return nil
}

func (g *Gateway) persistReportedDeviceStatusLocked(device, status, reason string, seenAt int64) error {
	if status == "" {
		return proto.NewError(proto.BAD_REQUEST, "device status required")
	}
	if !deviceStatuses[status] {
		return proto.NewError(proto.BAD_REQUEST, "unknown device status "+status)
	}
	proto.Log("-", "-", device, "device_status "+status+" "+reason)
	_, err := g.db.Exec(`UPDATE devices SET reported_status = ?, status = CASE WHEN disabled = 1 THEN ? ELSE ? END,
		last_seen = ? WHERE name = ?`, status, proto.DeviceDisabled, status, seenAt, device)
	return err
}

// deviceAllowsResource gates device conditions independently of resource readiness.
// A locked or non-interactive session does not block headless resources.
func (g *Gateway) deviceAllowsResource(dev *deviceRow, resource string) bool {
	if dev.Status == proto.DeviceOnline {
		return true
	}
	return lease.IsHeadlessCapable(resource) && (dev.Status == proto.DeviceLocked || dev.Status == proto.DevicePermissionMissing)
}

// resourceDeclaredLocked 报告资源是否在该设备当前连接 hello 上报的
// ResourceAdapters 中（节点 hello 上报是资源存在性的唯一事实源，不新增
// 平行配置）。调用方持有 g.mu。
func (g *Gateway) resourceDeclaredLocked(device, resource string) bool {
	_, ok := g.resourceAdapters[device][resource]
	return ok
}

// grantAllowsResource 是授予谓词：资源必须已由该设备当前连接 hello 上报，
// 再过设备状态闸。直接申请、extend 追加资源、排队出队授予三条路径共用
// 这一个谓词；调用方持有 g.mu。不可授予时返回 DEVICE_UNAVAILABLE，原因
// 区分「资源未由节点提供」与设备状态；排队路径据此自行决定转 BUSY 继续等。
func (g *Gateway) grantAllowsResource(dev *deviceRow, resource string) error {
	if !g.resourceDeclaredLocked(dev.Name, resource) {
		return proto.NewError(proto.DEVICE_UNAVAILABLE, "device "+dev.Name+" does not provide resource "+resource)
	}
	if !g.deviceAllowsResource(dev, resource) {
		return proto.NewError(proto.DEVICE_UNAVAILABLE, "device "+dev.Name+" is "+dev.Status)
	}
	return nil
}
