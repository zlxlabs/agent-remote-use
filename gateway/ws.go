package gateway

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
	"github.com/zlxlabs/agent-remote-use/lease"
	"github.com/zlxlabs/agent-remote-use/proto"
)

// 测试暂停点：鉴权已过、尚未写入任何设备状态。生产路径保持 nil。
// Claim 保证并发 hello 只有第一个停住，后续连接（换发后的新节点）不被同一 hold 拦住。
var (
	testWSRegisterEntered chan struct{}
	testWSRegisterHold    chan struct{}
	testWSRegisterClaim   uint32
)

type wsSession struct {
	mu           sync.Mutex
	conn         *websocket.Conn
	device       string
	tokenID      string
	bootID       string
	writeEntered chan struct{}
	blockWrite   chan struct{}
	gen          int64
	superseded   atomic.Bool // hello 已接管，不再向旧会话发新调用。
}

func (s *wsSession) write(msg proto.WSMessage) error {
	if s.blockWrite != nil {
		s.writeEntered <- struct{}{}
		<-s.blockWrite
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.writeLocked(msg)
}

func (s *wsSession) writeLocked(msg proto.WSMessage) error {
	if msg.Type == "call" && s.superseded.Load() {
		return proto.NewError(proto.DEVICE_UNAVAILABLE, "node session replaced")
	}
	b, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	if len(b) > proto.MaxWSMessage {
		return proto.NewError(proto.BAD_REQUEST, "websocket message exceeds 16MiB")
	}
	return s.conn.Write(context.Background(), websocket.MessageText, b)
}

func (s *wsSession) close(reason string) {
	s.mu.Lock()
	conn := s.conn
	s.mu.Unlock()
	if conn != nil {
		_ = conn.Close(websocket.StatusGoingAway, reason)
	}
}

func (g *Gateway) handleWS(w http.ResponseWriter, r *http.Request) {
	id, err := g.authenticate(r, []string{proto.KindNode})
	if err != nil {
		writeErr(w, err)
		return
	}
	dev, err := g.getDevice(id.device)
	if err != nil {
		if proto.Is(err, proto.NO_MATCH) {
			writeErr(w, proto.NewError(proto.UNAUTHORIZED, "token is not the current node token"))
			return
		}
		writeErr(w, err)
		return
	}
	if dev.NodeTokenID != id.tokenID {
		writeErr(w, proto.NewError(proto.UNAUTHORIZED, "token is not the current node token"))
		return
	}
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
	if err != nil {
		proto.Log("-", "-", id.device, "ws accept: "+err.Error())
		return
	}
	conn.SetReadLimit(proto.MaxWSMessage)
	defer conn.Close(websocket.StatusNormalClosure, "")

	typ, data, err := conn.Read(r.Context())
	if err != nil {
		proto.Log("-", "-", id.device, "ws hello read: "+err.Error())
		_ = conn.Close(websocket.StatusMessageTooBig, "message exceeds 16MiB or hello failed")
		return
	}
	if typ != websocket.MessageText {
		_ = conn.Close(websocket.StatusUnsupportedData, "text required")
		return
	}
	var hello proto.WSMessage
	if err := json.Unmarshal(data, &hello); err != nil {
		_ = conn.Close(websocket.StatusPolicyViolation, "invalid json")
		return
	}
	if hello.Type != "hello" {
		_ = conn.Close(websocket.StatusPolicyViolation, "hello required")
		return
	}
	if hello.Device != id.device {
		_ = conn.Close(websocket.StatusPolicyViolation, "device mismatch")
		return
	}
	sess := &wsSession{conn: conn, device: id.device, tokenID: id.tokenID, bootID: hello.BootID}
	if testWSRegisterHold != nil && atomic.CompareAndSwapUint32(&testWSRegisterClaim, 0, 1) {
		if testWSRegisterEntered != nil {
			testWSRegisterEntered <- struct{}{}
		}
		<-testWSRegisterHold
		atomic.StoreUint32(&testWSRegisterClaim, 0)
	}
	g.mu.Lock()
	current, err := g.nodeTokenCurrent(id.tokenID, id.device)
	if err != nil {
		g.mu.Unlock()
		proto.Log("-", "-", id.device, "ws register token check: "+err.Error())
		return
	}
	if !current {
		g.mu.Unlock()
		_ = conn.Close(websocket.StatusPolicyViolation, "token revoked")
		return
	}
	if hello.ProtocolVersion != proto.ProtocolVersion {
		_ = g.setDeviceStatus(id.device, proto.DeviceVersionMismatch, hello.ProtocolVersion, hello.BootID)
		g.mu.Unlock()
		reject := proto.WSMessage{
			Type:           "hello_reject",
			Reason:         proto.DeviceVersionMismatch,
			GatewayVersion: proto.ProtocolVersion,
			NodeVersion:    hello.ProtocolVersion,
		}
		_ = sess.write(reject)
		proto.Log("-", "-", id.device, "version_mismatch node="+hello.ProtocolVersion+" gateway="+proto.ProtocolVersion)
		_ = conn.Close(websocket.StatusPolicyViolation, proto.DeviceVersionMismatch)
		return
	}
	if hello.InflightDispatchIDs == nil {
		g.mu.Unlock()
		_ = conn.Close(websocket.StatusPolicyViolation, "inflight_dispatch_ids array required")
		return
	}
	for _, dispatchID := range hello.InflightDispatchIDs {
		if dispatchID == "" {
			g.mu.Unlock()
			_ = conn.Close(websocket.StatusPolicyViolation, "empty inflight dispatch ID")
			return
		}
	}
	// 逐资源校验：未知适配器、资源不匹配或声明摘要漂移只拒绝该资源（不写入
	// 授予映射、写 tool_unavailable 原因），不再整台 hello_reject 拒掉设备。
	accepted, rejectedDecls := g.filterResourceAdapters(hello.ResourceAdapters, hello.AdapterDigests)
	for _, r := range rejectedDecls {
		proto.Log("-", "-", id.device, "resource_adapter_rejected resource="+r.Resource+" reason="+r.Reason)
	}
	// 声明先于 online 发布（授予谓词读声明在 g.mu 内、读设备状态走库）：
	// 保证 online 可见时声明必然可见，重连换声明的空窗内不会按旧声明授予。
	g.resourceAdapters[id.device] = accepted
	// 断连/重启对账以网关记录为准，必须在 setDeviceStatus 覆盖 boot_id 之前：
	// boot 变更判丢失租约走非正常回收（标待回收），与离线期间标记的待回收
	// 一起由连接注册后的 resumePendingReclaims 补发。
	// reconcileOnHello 只走库、不取 g.mu，必须留在本锁内：放锁后再对账
	// 会让已换发令牌的新 hello 先登记，旧连接仍能按旧 boot_id 标待回收。
	g.reconcileOnHello(id.device, hello.BootID)
	if err := g.markPairingConsumed(id.tokenID, id.device); err != nil {
		g.mu.Unlock()
		proto.Log("-", "-", id.device, "pairing consume: "+err.Error())
		_ = conn.Close(websocket.StatusInternalError, "pairing consume failed")
		return
	}
	// 只清除上一启动代内的故障；回收判定保留下来。新 hello 的失败
	// 和待探活提示必须在 online 可见前处理完。
	if err := g.resetReadiness(id.device, hello.BootID); err != nil {
		g.mu.Unlock()
		proto.Log("-", "-", id.device, "hello readiness boot reset: "+err.Error())
		_ = conn.Close(websocket.StatusInternalError, "resource readiness reset failed")
		return
	}
	if err := g.applyResourceReadiness(id.device, hello.BootID, hello.ResourceReadiness); err != nil {
		g.mu.Unlock()
		proto.Log("-", "-", id.device, "hello resource_readiness: "+err.Error())
		_ = conn.Close(websocket.StatusInternalError, "resource readiness failed")
		return
	}
	// 被拒资源在节点就绪帧之后落库：网关的逐资源裁决是权威，覆盖节点自报的
	// 同资源就绪状态；writeToolUnavailable 的条件更新不碰 quarantined/draining。
	for _, r := range rejectedDecls {
		if err := g.writeToolUnavailable(id.device, r.Resource, r.Reason); err != nil {
			g.mu.Unlock()
			proto.Log("-", "-", id.device, "hello adapter rejection readiness: "+err.Error())
			_ = conn.Close(websocket.StatusInternalError, "resource readiness failed")
			return
		}
	}
	pendingReadiness, err := g.pendingReclaimReadiness(id.device, accepted)
	if err != nil {
		g.mu.Unlock()
		proto.Log("-", "-", id.device, "hello pending readiness: "+err.Error())
		_ = conn.Close(websocket.StatusInternalError, "pending readiness failed")
		return
	}
	if err := g.setDeviceStatus(id.device, proto.DeviceOnline, hello.ProtocolVersion, hello.BootID); err != nil {
		g.mu.Unlock()
		proto.Log("-", "-", id.device, "status: "+err.Error())
		return
	}
	// 调用对账与派发登记、新会话发布共用 g.mu：无论 boot ID 是否变化，
	// 只保留节点确认还在途的调用。回收对账仍按 boot ID 独立处理。
	lost, err := reconcileCallStatuses(g.db, id.device, hello.InflightDispatchIDs)
	if err != nil {
		g.mu.Unlock()
		proto.Log("-", "-", id.device, "hello call reconciliation: "+err.Error())
		_ = conn.Close(websocket.StatusInternalError, "call reconciliation failed")
		return
	}
	for _, dispatchID := range lost {
		g.deliverCallLocked(proto.WSMessage{DispatchID: dispatchID, Status: proto.LOST})
	}
	old := g.conns[id.device]
	if old != nil {
		old.superseded.Store(true)
		sess.gen = old.gen + 1
	} else {
		sess.gen = 1
	}
	// 会话在锁内发布，但只锁本会话的 writer 直到 hello_ok 发完。
	// 并发派发不能抢在 hello_ok 前写帧，也不会用网络写阻塞 g.mu。
	sess.mu.Lock()
	g.conns[id.device] = sess
	// 新会话接管：旧连接的回收/重验结果不会再被消费，清掉在飞登记，
	// 由下面的补发与重连后的上报重建。
	delete(g.reclaimInFlight, id.device)
	g.desktopOnly[id.device] = false
	g.leaseSeqs[id.device] = 0
	leases, _ := g.loadActiveLeases()
	g.mu.Unlock()
	err = sess.writeLocked(proto.WSMessage{Type: "hello_ok", ProtocolVersion: proto.ProtocolVersion, ResourceReadiness: pendingReadiness})
	sess.mu.Unlock()
	if old != nil {
		old.close("replaced")
	}
	if err != nil {
		proto.Log("-", "-", id.device, "hello_ok: "+err.Error())
		g.dropConn(id.device, sess)
		return
	}
	for _, l := range leases {
		if l.Device == id.device {
			g.pushLeaseTo(sess, l, "grant")
		}
	}
	g.resumePendingReclaims(id.device)
	g.revalidateDraining(id.device)
	proto.Log("-", "-", id.device, "node online boot_id="+hello.BootID)
	g.readLoop(r.Context(), sess)
	g.dropConn(id.device, sess)
}

func (g *Gateway) readLoop(ctx context.Context, sess *wsSession) {
	for {
		typ, data, err := sess.conn.Read(ctx)
		if err != nil {
			proto.Log("-", "-", sess.device, "ws read: "+err.Error())
			return
		}
		if typ != websocket.MessageText {
			continue
		}
		var msg proto.WSMessage
		if err := json.Unmarshal(data, &msg); err != nil {
			proto.Log("-", "-", sess.device, "ws json: "+err.Error())
			continue
		}
		if msg.Type == proto.WSCallResult {
			accepted, _, err := g.persistCallResult(sess.device, msg)
			if err != nil {
				proto.Log(msg.CallID, msg.LeaseID, sess.device, "call result persist: "+err.Error())
				return
			}
			if !accepted {
				proto.Log(msg.CallID, msg.LeaseID, sess.device, "call result without matching dispatch")
				continue
			}
			if err := sess.write(proto.WSMessage{Type: proto.WSCallResultAck, DispatchID: msg.DispatchID}); err != nil {
				proto.Log(msg.CallID, msg.LeaseID, sess.device, "call result ack: "+err.Error())
				return
			}
		}
		if msg.Type == proto.WSReclaimResult && msg.Device == sess.device {
			if msg.ErrorCode == proto.BUSY {
				// Register the original ID before processing the next wire frame.
				g.applyReclaimResult(msg)
			} else if len(msg.ReclaimStuckCalls) > 0 || slices.ContainsFunc(msg.ResourceVerdicts, func(v proto.ResourceVerdict) bool {
				return v.FailedStep == proto.ReclaimStepInflight
			}) {
				// Persist the quarantine and call evidence before reading its heal.
				if msg.BootID != "" && msg.BootID != sess.bootID {
					proto.Log("-", msg.LeaseID, sess.device, "reclaim_result boot_id does not match session")
					continue
				}
				msg.BootID = sess.bootID
				g.applyReclaimResult(msg)
			} else {
				go g.applyReclaimResult(msg)
			}
		}
		if msg.Type == proto.WSReclaimHealed {
			if msg.BootID == "" || msg.BootID != sess.bootID {
				proto.Log("-", msg.LeaseID, sess.device, "reclaim-self-heal rejected boot_id does not match session")
				continue
			}
			go g.applyReclaimHeal(sess.device, msg)
		}
		if msg.Type == proto.WSResourceLost {
			go g.handleResourceLost(sess.device, msg)
		}
		if msg.Type == proto.WSDeviceStatus {
			if err := g.applyDeviceStatus(sess.device, msg.Status, msg.Reason, msg.DesktopOnly); err != nil {
				proto.Log("-", "-", sess.device, "device_status: "+err.Error())
			}
			if err := g.applyResourceReadiness(sess.device, sess.bootID, msg.ResourceReadiness); err != nil {
				proto.Log("-", "-", sess.device, "device_status readiness: "+err.Error())
			}
		}
	}
}

func (g *Gateway) handleResourceLost(device string, msg proto.WSMessage) {
	if msg.LeaseID == "" || msg.Resource == "" {
		proto.Log("-", msg.LeaseID, device, "resource_lost invalid lease event")
		return
	}
	g.mu.Lock()
	l, err := g.getLease(msg.LeaseID)
	if err != nil {
		g.mu.Unlock()
		proto.Log("-", msg.LeaseID, device, "resource_lost lease lookup: "+err.Error())
		return
	}
	if l.Device != device || !heldResource(l, msg.Resource) || l.ReleasedAt != nil || l.ReclaimPendingAt != nil {
		g.mu.Unlock()
		proto.Log("-", msg.LeaseID, device, "resource_lost stale lease event ignored")
		return
	}
	out, err := g.relinquishResource(g.clock.Now().UTC(), l, msg.Resource, proto.ReclaimResourceLost)
	sess := g.conns[device]
	g.mu.Unlock()
	if err != nil {
		proto.Log("-", l.ID, device, "resource_lost mark reclaim: "+err.Error())
		return
	}
	proto.Log("-", l.ID, device, "resource lost; lease resource pending reclaim")
	if sess != nil {
		op := "grant"
		if out.ReleasedAt != nil {
			op = "release"
		}
		g.pushLeaseTo(sess, out, op)
	}
	if err := g.startReclaim(device, l.ID); err != nil {
		proto.Log("-", l.ID, device, "resource_lost dispatch: "+err.Error())
	}
}

func (g *Gateway) dropConn(device string, sess *wsSession) {
	g.mu.Lock()
	if g.conns[device] == sess {
		delete(g.conns, device)
		// 连接断开后回收/重验结果不会再来；登记残留会让资源永远不再重验。
		delete(g.reclaimInFlight, device)
		g.desktopOnly[device] = false
		_ = g.markOffline(device)
	}
	g.mu.Unlock()
	proto.Log("-", "-", device, "node offline")
}

func (g *Gateway) pushLeaseTo(sess *wsSession, l *lease.Lease, op string) {
	remaining := l.ExpiresAt.Sub(g.clock.Now().UTC())
	if remaining < 0 {
		remaining = 0
	}
	msg := proto.WSMessage{
		Type: proto.WSLeaseUpdate,
		Op:   op,
		Lease: &proto.LeaseWire{
			ID:               l.ID,
			Device:           l.Device,
			Resources:        lease.ActiveResources(l),
			Holder:           l.HolderTokenID,
			RemainingSeconds: int64(remaining / time.Second),
			Seq:              g.nextLeaseSeq(sess.device),
		},
	}
	if err := sess.write(msg); err != nil {
		proto.Log("-", l.ID, l.Device, "lease_update: "+err.Error())
	}
}
