package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"sync"
	"sync/atomic"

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

// 测试暂停点：device_status 帧已从连接读出、尚未开始处理。生产路径保持
// nil。不借共享网关时钟做一次性暂停：任何路径的 Now() 调用（如 hello 后
// 的队列 pump）都可能抢占时钟暂停点，让暂停落在错误 goroutine 上。
var (
	testWSDeviceStatusEntered chan struct{}
	testWSDeviceStatusHold    chan struct{}
	testWSDeviceStatusClaim   uint32
)

type wsSession struct {
	mu           sync.Mutex
	leasePushMu  sync.Mutex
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
	id, err := g.authenticateBearer(r)
	if err != nil {
		writeErr(w, err)
		return
	}
	if id.kind != proto.KindNode {
		writeErr(w, proto.NewError(proto.UNAUTHORIZED, "token kind not allowed"))
		return
	}
	allowed, _, err := g.nodeTokenAdmission(id.tokenID, id.device)
	if err != nil {
		writeErr(w, err)
		return
	}
	if !allowed {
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
	allowed, replacementPairingID, err := g.nodeTokenAdmission(id.tokenID, id.device)
	if err != nil {
		g.mu.Unlock()
		proto.Log("-", "-", id.device, "ws register token check: "+err.Error())
		return
	}
	if !allowed {
		g.mu.Unlock()
		_ = conn.Close(websocket.StatusPolicyViolation, "token revoked")
		return
	}
	if hello.ProtocolVersion != proto.ProtocolVersion {
		// 被拒绝的 hello 不是会话接管：不替换启动代，也不污染当前会话的设备状态。
		if replacementPairingID == "" && g.conns[id.device] == nil {
			if err := g.markDeviceVersionMismatch(id.device); err != nil {
				proto.Log("-", "-", id.device, "version_mismatch status: "+err.Error())
			}
		}
		g.mu.Unlock()
		reject := proto.WSMessage{
			Type:           "hello_reject",
			ErrorCode:      proto.VERSION_MISMATCH,
			Reason:         proto.DeviceVersionMismatch,
			GatewayVersion: proto.ProtocolVersion,
			NodeVersion:    hello.ProtocolVersion,
		}
		_ = sess.write(reject)
		proto.Log("-", "-", id.device, "version_mismatch node="+hello.ProtocolVersion+" gateway="+proto.ProtocolVersion)
		_ = conn.Close(websocket.StatusPolicyViolation, proto.DeviceVersionMismatch)
		return
	}
	if hello.AdapterDigests == nil || len(hello.AdapterDigests) != len(hello.ResourceAdapters) {
		g.mu.Unlock()
		_ = conn.Close(websocket.StatusPolicyViolation, "adapter_digests required for advertised resources")
		return
	}
	for resource := range hello.ResourceAdapters {
		if hello.AdapterDigests[resource] == "" {
			g.mu.Unlock()
			_ = conn.Close(websocket.StatusPolicyViolation, "adapter digest required per resource")
			return
		}
	}
	if !validReadinessReport(hello.ResourceReadiness) {
		g.mu.Unlock()
		_ = conn.Close(websocket.StatusPolicyViolation, "invalid hello resource_readiness")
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
	pendingReadiness, leases, lost, err := g.reconcileWSHelloLocked(id.tokenID, replacementPairingID, hello, accepted, rejectedDecls)
	if err != nil {
		g.mu.Unlock()
		proto.Log("-", "-", id.device, "hello reconciliation: "+err.Error())
		if proto.Is(err, proto.CONFLICT) {
			_ = conn.Close(websocket.StatusPolicyViolation, "replacement device busy")
		} else {
			_ = conn.Close(websocket.StatusInternalError, "hello reconciliation failed")
		}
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
	g.leaseSeqs[id.device] = 0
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
			g.pushLeaseTo(sess, l.ID)
		}
	}
	g.resumePendingReclaims(id.device)
	g.revalidateDraining(id.device)
	// 设备恢复可授予后唤醒排队等待者（#449 A4）：离线期间资源已空闲的
	// 排队申请不再白等至 deadline。tryGrantLocked 自判可授予性；基础设施
	// 错误（非 BUSY）已把对应条目出队并通知，这里只留 fail-loud 日志。
	now := g.clock.Now().UTC()
	g.mu.Lock()
	granted, err := g.pumpLocked(now, id.device)
	g.mu.Unlock()
	if err != nil {
		proto.Log("-", "-", id.device, "queue pump after hello: "+err.Error())
	}
	g.pushLeaseGrants(granted)
	proto.Log("-", "-", id.device, "node online boot_id="+hello.BootID)
	g.readLoop(r.Context(), sess)
	g.dropConn(id.device, sess)
}

// reconcileWSHelloLocked 在 g.mu 内暂存所有握手副作用。事务提交之后才发布
// 声明与启动代；握手失败时旧连接继续使用原有数据库状态和序号。
func (g *Gateway) reconcileWSHelloLocked(tokenID, replacementPairingID string, hello proto.WSMessage, accepted map[string]string, rejected []proto.ResourceReadiness) ([]proto.ResourceReadiness, []*lease.Lease, []string, error) {
	device, bootID := hello.Device, hello.BootID
	b := &g.readiness
	b.mu.Lock()
	defer b.mu.Unlock()
	tx, err := g.db.Begin()
	if err != nil {
		return nil, nil, nil, err
	}
	defer tx.Rollback()
	var pairingID string
	if replacementPairingID == "" {
		var expired bool
		pairingID, expired, err = g.stagePairingConsume(tx, tokenID)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("pairing consume: %w", err)
		}
		if expired {
			// 过期拒绝不是握手接管，只提交既有的配对过期和令牌吊销语义。
			if err := tx.Commit(); err != nil {
				return nil, nil, nil, err
			}
			proto.Log("-", "-", device, "pairing expired before consume pairing_id="+pairingID)
			return nil, nil, nil, pairingRejectedErr
		}
	} else if err := checkReplacementDeviceBusyTx(tx, device); err != nil {
		// Collect 后旧会话仍可获租；与授予共用 g.mu，在任何对账写入之前复查。
		return nil, nil, nil, fmt.Errorf("pairing replacement busy check: %w", err)
	}
	leases, previousBoot, restarted, err := g.reconcileOnHello(tx, device, bootID)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("lease reconciliation: %w", err)
	}
	// 同启动代以数据库持久化的旧 boot_id 为唯一真源：内存 b.boot 在网关重启
	// 后为空，节点同代重连不得被误判为新启动代而清掉 boot_readiness（#449 A5）。
	sameBoot := bootID != "" && previousBoot == bootID
	var seq map[string]int64
	if sameBoot {
		seq = b.seq
	} else if err := clearBootReadiness(tx, device); err != nil {
		return nil, nil, nil, fmt.Errorf("readiness boot reset: %w", err)
	}
	_, updates, err := g.persistResourceReadiness(tx, device, bootID, hello.ResourceReadiness, seq)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("resource readiness: %w", err)
	}
	// Declaration rejections take precedence over the node's reported readiness.
	for _, it := range rejected {
		if err := g.persistBootUnavailable(tx, device, it.Resource, bootID, it.Reason); err != nil {
			return nil, nil, nil, fmt.Errorf("adapter rejection readiness: %w", err)
		}
	}
	pending, err := pendingReadinessHints(tx, device, accepted)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("pending readiness: %w", err)
	}
	if err := g.persistDeviceStatus(tx, device, proto.DeviceOnline, hello.ProtocolVersion, bootID); err != nil {
		return nil, nil, nil, fmt.Errorf("device status: %w", err)
	}
	// 与派发登记共用 g.mu：无论 boot ID 是否变化，只保留节点确认还在途的调用。
	lost, err := reconcileCallStatuses(tx, device, hello.InflightDispatchIDs)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("call reconciliation: %w", err)
	}
	var oldTokenID string
	if replacementPairingID != "" {
		oldTokenID, err = activateReplacementNodeTokenTx(tx, device, tokenID, replacementPairingID, g.clock.Now().Unix())
		if err != nil {
			return nil, nil, nil, fmt.Errorf("pairing replacement activation: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, nil, nil, err
	}
	b.publishHelloReadinessLocked(device, bootID, sameBoot, updates)
	g.resourceAdapters[device] = accepted
	if replacementPairingID != "" {
		proto.Log("-", "-", device, "pairing replacement activated pairing_id="+replacementPairingID+" old_token_id="+oldTokenID+" new_token_id="+tokenID)
	} else if pairingID != "" {
		proto.Log("-", "-", device, "pairing consumed pairing_id="+pairingID)
	}
	if restarted {
		for _, l := range leases {
			proto.Log("-", l.ID, device, "boot id changed, lease lost, pending reclaim")
		}
		leases = nil // 新节点不接收已失效租约的 grant，只等回收派发。
	}
	return pending, leases, lost, nil
}

func (g *Gateway) readLoop(ctx context.Context, sess *wsSession) {
	for {
		typ, data, err := sess.conn.Read(ctx)
		if err != nil {
			proto.Log("-", "-", sess.device, "ws read: "+err.Error())
			return
		}
		if sess.superseded.Load() {
			return
		}
		if typ != websocket.MessageText {
			continue
		}
		var msg proto.WSMessage
		if err := json.Unmarshal(data, &msg); err != nil {
			proto.Log("-", "-", sess.device, "ws json: "+err.Error())
			_ = sess.conn.Close(websocket.StatusPolicyViolation, "invalid websocket frame")
			return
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
		if msg.Type == proto.WSReclaimResult {
			if msg.Device != sess.device || !validReclaimVerdicts(msg) {
				_ = sess.conn.Close(websocket.StatusPolicyViolation, "invalid reclaim_result")
				return
			}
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
			if !validReadinessReport(msg.ResourceReadiness) || !deviceStatuses[msg.Status] {
				_ = sess.conn.Close(websocket.StatusPolicyViolation, "invalid device_status")
				return
			}
			if testWSDeviceStatusHold != nil && atomic.CompareAndSwapUint32(&testWSDeviceStatusClaim, 0, 1) {
				if testWSDeviceStatusEntered != nil {
					testWSDeviceStatusEntered <- struct{}{}
				}
				<-testWSDeviceStatusHold
				atomic.StoreUint32(&testWSDeviceStatusClaim, 0)
			}
			if err := g.applyWSDeviceStatus(sess, msg); err != nil {
				proto.Log("-", "-", sess.device, "device_status readiness: "+err.Error())
				// 不能把发包成功当成落库成功。重连 hello_ok 会从持久行恢复探活追踪。
				_ = sess.conn.Close(websocket.StatusInternalError, "resource readiness failed")
				return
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
	_, err = g.relinquishResource(g.clock.Now().UTC(), l, msg.Resource, proto.ReclaimResourceLost)
	sess := g.conns[device]
	g.mu.Unlock()
	if err != nil {
		proto.Log("-", l.ID, device, "resource_lost mark reclaim: "+err.Error())
		return
	}
	proto.Log("-", l.ID, device, "resource lost; lease resource pending reclaim")
	if sess != nil {
		g.pushLeaseTo(sess, l.ID)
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
		_ = g.markOffline(device)
	}
	g.mu.Unlock()
	proto.Log("-", "-", device, "node offline")
}

func (g *Gateway) pushLeaseTo(sess *wsSession, leaseID string) {
	sess.leasePushMu.Lock()
	defer sess.leasePushMu.Unlock()
	g.mu.Lock()
	if g.conns[sess.device] != sess {
		g.mu.Unlock()
		return
	}
	l, err := g.getLease(leaseID)
	if err != nil {
		g.mu.Unlock()
		proto.Log("-", leaseID, sess.device, "lease_update: "+err.Error())
		return
	}
	remaining := max(0, l.ExpiresAt.Sub(g.clock.Now().UTC()).Milliseconds())
	op := "grant"
	if l.ReleasedAt != nil || l.ReclaimPendingAt != nil || remaining == 0 {
		op = "release"
	}
	g.leaseSeqs[sess.device]++
	msg := proto.WSMessage{
		Type: proto.WSLeaseUpdate,
		Op:   op,
		Lease: &proto.LeaseWire{
			ID: l.ID, Device: l.Device, Resources: lease.ActiveResources(l),
			Holder:          l.HolderTokenID,
			RemainingMillis: remaining,
			Seq:             g.leaseSeqs[sess.device],
		},
	}
	g.mu.Unlock()
	if err := sess.write(msg); err != nil {
		proto.Log("-", leaseID, sess.device, "lease_update: "+err.Error())
	}
}
