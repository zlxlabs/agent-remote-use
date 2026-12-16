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

func (g *Gateway) applyWSDeviceStatus(sess *wsSession, msg proto.WSMessage) error {
	device := sess.device
	seenAt := g.clock.Now().Unix()
	g.mu.Lock()
	// A frame may already have passed readLoop's superseded check before takeover.
	if g.conns[device] != sess {
		g.mu.Unlock()
		return nil
	}
	statusErr := g.persistReportedDeviceStatusLocked(device, msg.Status, msg.Reason, msg.DesktopOnly, seenAt)
	var restored bool
	readinessErr := g.applyResourceReadiness(device, sess.bootID, msg.ResourceReadiness, &restored)
	var granted []*lease.Lease
	if readinessErr == nil && restored {
		granted, readinessErr = g.pumpLocked(g.clock.Now().UTC(), device)
	}
	g.mu.Unlock()
	g.pushLeaseGrants(granted)
	if statusErr != nil {
		proto.Log("-", "-", device, "device_status: "+statusErr.Error())
	} else {
		g.advanceDeviceRecovery(device, msg.Status, msg.DesktopOnly)
	}
	return readinessErr
}

func (g *Gateway) applyDeviceStatus(device, status, reason string, desktopOnly bool) error {
	seenAt := g.clock.Now().Unix()
	g.mu.Lock()
	err := g.persistReportedDeviceStatusLocked(device, status, reason, desktopOnly, seenAt)
	g.mu.Unlock()
	if err != nil {
		return err
	}
	g.advanceDeviceRecovery(device, status, desktopOnly)
	return nil
}

func (g *Gateway) persistReportedDeviceStatusLocked(device, status, reason string, desktopOnly bool, seenAt int64) error {
	if status == "" {
		return proto.NewError(proto.BAD_REQUEST, "device status required")
	}
	if !deviceStatuses[status] {
		return proto.NewError(proto.BAD_REQUEST, "unknown device status "+status)
	}
	proto.Log("-", "-", device, "device_status "+status+" "+reason)
	_, err := g.db.Exec(`UPDATE devices SET reported_status = ?, status = CASE WHEN disabled = 1 THEN ? ELSE ? END,
		last_seen = ? WHERE name = ?`, status, proto.DeviceDisabled, status, seenAt, device)
	if err != nil {
		return err
	}
	g.desktopOnly[device] = desktopOnly
	return nil
}

func (g *Gateway) advanceDeviceRecovery(device, status string, desktopOnly bool) {
	if status == proto.DeviceOnline {
		// 设备恢复 online：先推进待回收租约（locked、tool_unavailable 等期间
		// 归还的租约，节点连接未断不产生 hello，等不到补发），再重验 draining
		// 资源。resume 置 draining 并登记在飞，revalidate 的在途与 pending
		// 过滤会跳过同一批资源，不重复下发。
		g.resumePendingReclaims(device)
	}
	// 设备 online 时重验全部 draining 资源；DesktopOnly 时只重验仍可用的
	// 浏览器资源，桌面与 exec 保持 draining 等待桌面探活恢复。DesktopOnly 是
	// 部分可用：含桌面资源的待回收租约等 online 再推进，不让可用资源陪回收。
	if status == proto.DeviceOnline || desktopOnly {
		g.revalidateDraining(device)
	}
}

// deviceAllowsResource 是设备状态闸：online 全放；locked、tool_unavailable、
// permission_missing（含 SessionUnavailable 上报为 permission_missing）放行
// headless 资源（exec/fs 不依赖屏幕与会话，#313）；DesktopOnly 的部分可用
// 语义照旧放行浏览器、其它桌面后端及手机资源。offline、disabled 及其他
// 设备级故障始终拒绝。
func (g *Gateway) deviceAllowsResource(dev *deviceRow, resource string) bool {
	if dev.Status == proto.DeviceOnline {
		return true
	}
	if lease.IsHeadlessCapable(resource) {
		switch dev.Status {
		case proto.DeviceLocked, proto.DeviceToolUnavailable, proto.DevicePermissionMissing:
			return true
		}
		return false
	}
	if dev.Status != proto.DeviceToolUnavailable && dev.Status != proto.DevicePermissionMissing {
		return false
	}
	if !g.desktopOnly[dev.Name] {
		return false
	}
	return lease.DesktopOnlyAllows(resource)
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
