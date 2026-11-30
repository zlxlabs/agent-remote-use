package gateway

import (
	"database/sql"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/zlxlabs/agent-remote-use/lease"
	"github.com/zlxlabs/agent-remote-use/proto"
)

// nextLeaseSeq 分配每设备会话内单调递增的租约更新序号；
// hello 时清零（节点新会话 resetLeases 同步清零 lastSeq）。
func (g *Gateway) nextLeaseSeq(device string) int64 {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.leaseSeqs[device]++
	return g.leaseSeqs[device]
}

const (
	quarantineReclaimFailed = "reclaim_failed"
	quarantineReasonMissing = "reason_missing"
	quarantineDetailMax     = 200
	drainWaitingHealth      = "reclaim_waiting_health"
)

func truncateQuarantineDetail(s string) string {
	if len(s) <= quarantineDetailMax {
		return s
	}
	s = s[:quarantineDetailMax]
	for len(s) > 0 && !utf8.ValidString(s) {
		s = s[:len(s)-1]
	}
	return s
}

// writeQuarantined 把资源写入 quarantined。reason 必填，禁止漏写或填通用值。
// onlyIfDraining 为真时只在当前状态为 draining 时更新（保留 revalidate 的
// draining→quarantined 条件语义）。重复写 quarantined 不刷新 since。
// 写库失败时日志含字面量 quarantine-write-failed。
func (g *Gateway) writeQuarantined(device, resource, reason, leaseID, detail string, onlyIfDraining bool) error {
	if lease.IsCompanion(resource) {
		return nil
	}
	if reason == "" {
		err := proto.NewError(proto.INTERNAL, "quarantine reason required")
		proto.Log("-", leaseID, device, "quarantine-write-failed "+err.Error())
		return err
	}
	detail = truncateQuarantineDetail(detail)
	now := g.clock.Now().Unix()
	var err error
	if onlyIfDraining {
		_, err = g.db.Exec(
			`UPDATE resource_states SET state = ?, reason = ?, lease_id = ?, detail = ?, updated_at = ?,
			 since = CASE WHEN state = ? AND since != 0 THEN since ELSE ? END
			 WHERE device = ? AND resource = ? AND state = ?`,
			lease.StateQuarantined, reason, leaseID, detail, now,
			lease.StateQuarantined, now,
			device, resource, lease.StateDraining,
		)
	} else {
		_, err = g.db.Exec(
			`INSERT INTO resource_states(device, resource, state, reason, since, lease_id, detail, updated_at)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?)
			 ON CONFLICT(device, resource) DO UPDATE SET
			   state = excluded.state,
			   reason = excluded.reason,
			   lease_id = excluded.lease_id,
			   detail = excluded.detail,
			   updated_at = excluded.updated_at,
			   since = CASE WHEN resource_states.state = ? AND resource_states.since != 0
			     THEN resource_states.since ELSE excluded.since END`,
			device, resource, lease.StateQuarantined, reason, now, leaseID, detail, now,
			lease.StateQuarantined,
		)
	}
	if err != nil {
		proto.Log("-", leaseID, device, "quarantine-write-failed "+err.Error())
	}
	return err
}

// newReclaimID 把连接代与随机操作号编进同一个身份；比较它即同时比较两样。
func newReclaimID(sess *wsSession) (string, error) {
	id, err := proto.NewID("rcl_")
	if err != nil {
		return "", err
	}
	gen := int64(0)
	if sess != nil {
		gen = sess.gen
	}
	return strconv.FormatInt(gen, 10) + "." + id, nil
}

// registerReclaimInFlight 在下发前登记在飞回收/重验资源；值是 ReclaimID。
func (g *Gateway) registerReclaimInFlight(device, reclaimID string, resources []string) {
	if len(resources) == 0 || reclaimID == "" {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.registerReclaimInFlightLocked(device, reclaimID, resources)
}

func (g *Gateway) registerReclaimInFlightLocked(device, reclaimID string, resources []string) {
	m := g.reclaimInFlight[device]
	if m == nil {
		m = make(map[string]string)
		g.reclaimInFlight[device] = m
	}
	for _, r := range resources {
		key := r
		if lease.IsCompanion(r) {
			key = companionReclaimKey(r, reclaimID)
		}
		m[key] = reclaimID
	}
}

func companionReclaimKey(resource, reclaimID string) string {
	return "\x00companion:" + resource + ":" + reclaimID
}

func leaseReclaimKey(leaseID string) string { return "\x00lease:" + leaseID }

func (g *Gateway) unregisterReclaimInFlightByID(device, reclaimID string) {
	if reclaimID == "" {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	for r, id := range g.reclaimInFlight[device] {
		if id == reclaimID {
			delete(g.reclaimInFlight[device], r)
		}
	}
}

func (g *Gateway) reclaimResultCurrentLocked(msg proto.WSMessage) bool {
	if msg.ReclaimID == "" {
		return false
	}
	m := g.reclaimInFlight[msg.Device]
	if len(msg.Resources) == 0 {
		for _, id := range m {
			if id == msg.ReclaimID {
				return true
			}
		}
		return false
	}
	for _, r := range msg.Resources {
		key := r
		if lease.IsCompanion(r) {
			key = companionReclaimKey(r, msg.ReclaimID)
		}
		if m[key] != msg.ReclaimID {
			return false
		}
	}
	return true
}

// startReclaim 只从已提交的待回收事实构造指令。线上归还和 hello 补发共用；
// 同租约串行，避免部分回收与整租回收重叠（节点按租约管理进程和目录）。
func (g *Gateway) startReclaim(device, leaseID string) error {
	g.mu.Lock()
	sess := g.conns[device]
	if sess == nil {
		g.mu.Unlock()
		return nil
	}
	order, err := g.prepareReclaimLocked(device, leaseID, sess)
	g.mu.Unlock()
	if err != nil || order.Type == "" {
		return err
	}
	if err := sess.write(order); err != nil {
		g.unregisterReclaimInFlightByID(device, order.ReclaimID)
		return err
	}
	return nil
}

func (g *Gateway) prepareReclaimLocked(device, leaseID string, sess *wsSession) (proto.WSMessage, error) {
	var order proto.WSMessage
	flight := g.reclaimInFlight[device]
	key := leaseReclaimKey(leaseID)
	if flight[key] != "" {
		return order, nil
	}
	l, err := g.getLease(leaseID)
	if err != nil {
		return order, err
	}
	states, err := g.loadResourceStateRows()
	if err != nil {
		return order, err
	}
	deferred := make(map[string]bool)
	for _, s := range states {
		if s.Device == device && s.LeaseID == l.ID && (s.State == lease.StateQuarantined && s.Reason != quarantineReasonMissing ||
			s.State == lease.StateDraining && s.Reason == drainWaitingHealth) {
			deferred[s.Resource] = true
		}
	}
	full := l.ReclaimPendingAt != nil
	reason := l.ReclaimReason
	var targets []string
	for _, r := range l.Resources {
		if !reclaimPendingResource(r) || deferred[r.Name] {
			continue
		}
		if flight[r.Name] != "" {
			return order, nil
		}
		if !full {
			reason = r.ReclaimReason
		}
		targets = append(targets, r.Name)
		if !full {
			break
		}
	}
	if len(targets) == 0 {
		return order, g.clearCompletedReclaim(leaseID)
	}
	if reason == "" {
		proto.Log("-", l.ID, device, "reclaim pending reason missing; quarantining resources")
		for _, r := range targets {
			if err := g.writeQuarantined(device, r, quarantineReasonMissing, l.ID, "", false); err != nil {
				return order, err
			}
		}
		return order, nil
	}
	reclaimID, err := newReclaimID(sess)
	if err != nil {
		return order, err
	}
	for _, r := range targets {
		if lease.IsCompanion(r) {
			continue
		}
		if err := g.setResourceState(device, r, lease.StateDraining); err != nil {
			proto.Log("-", l.ID, device, "reclaim-drain-write-failed "+err.Error())
			return order, err
		}
	}
	g.registerReclaimInFlightLocked(device, reclaimID, targets)
	g.reclaimInFlight[device][key] = reclaimID
	order = proto.WSMessage{Type: proto.WSReclaim, LeaseID: leaseID, Device: device, Reason: reason, ReclaimID: reclaimID}
	if full {
		order.LeaseResources = targets
	} else {
		order.Resources = targets
	}
	return order, nil
}

func (g *Gateway) pendingReclaimLeases() ([]*lease.Lease, error) {
	return g.queryLeases(`WHERE EXISTS (SELECT 1 FROM lease_resources r WHERE r.lease_id = leases.id
		AND r.holder_released_at IS NOT NULL AND r.released_at IS NULL) ORDER BY created_at, id`)
}

// reconcileOnHello 在节点连上后做断连/重启对账：以网关记录为准。
//   - 启动 ID 与记录不符：设备重启过，活跃租约判丢失，标待回收（restart）；
//     该设备全部 RESULT_UNKNOWN 的调用缓存已随进程丢失，定为终态 LOST。
//   - 相同启动 ID：只是断线重连，离线期间标记的待回收由连接注册后的
//     resumePendingReclaims 补发。
func (g *Gateway) reconcileOnHello(device, bootID string) {
	prev, err := g.getDevice(device)
	if err != nil {
		proto.Log("-", "-", device, "reconcile get device: "+err.Error())
		return
	}
	if prev.BootID == "" || prev.BootID == bootID {
		return
	}
	// 设备重启过：活跃租约判丢失，走非正常回收（restart）。
	now := g.clock.Now().UTC()
	leases, err := g.queryLeases(`WHERE released_at IS NULL AND reclaim_pending_at IS NULL`)
	if err != nil {
		proto.Log("-", "-", device, "reconcile load leases: "+err.Error())
		return
	}
	for _, l := range leases {
		if l.Device != device {
			continue
		}
		m := lease.MarkReclaimPending(now, l, proto.ReclaimRestart)
		if err := g.updateReclaim(m); err != nil {
			proto.Log("-", l.ID, device, "reconcile mark restart: "+err.Error())
			continue
		}
		proto.Log("-", l.ID, device, "boot id changed, lease lost, pending reclaim")
	}
	if err := g.markUnknownLost(device); err != nil {
		proto.Log("-", "-", device, "reconcile mark lost: "+err.Error())
	}
}

// resumePendingReclaims 供节点 hello 和设备恢复 online 共用。
func (g *Gateway) resumePendingReclaims(device string) {
	pending, err := g.pendingReclaimLeases()
	if err != nil {
		proto.Log("-", "-", device, "resume pending load: "+err.Error())
		return
	}
	for _, l := range pending {
		if l.Device == device {
			if err := g.startReclaim(device, l.ID); err != nil {
				proto.Log("-", l.ID, device, "resume pending dispatch: "+err.Error())
				return
			}
		}
	}
}

// applyReclaimResult 应用节点的回收结果：
//   - 有逐资源判定时：清洁未证明 → quarantined；清洁已证明但未就绪 →
//     tool_unavailable；清洁已证明且就绪 → 恢复可用。
//   - 旧节点无判定：FailedResources 一律隔离。
//   - ok：过期/归还恢复可用；节点重启与强制回收时桌面资源即使成功也进隔离（设计）。
//   - draining：健康检查因设备级原因失败，保持 draining，设备恢复后重验。
func (g *Gateway) applyReclaimResult(msg proto.WSMessage) {
	g.mu.Lock()
	current := g.reclaimResultCurrentLocked(msg)
	g.mu.Unlock()
	if !current {
		proto.Log("-", msg.LeaseID, msg.Device, "stale reclaim_result discarded reclaim_id="+msg.ReclaimID)
		return
	}
	// 解除在飞登记延迟到本函数返回（defer）：readLoop 同步处理状态帧，与本
	// goroutine 并发；入口立即解除会在资源状态落库、队列驱动完成之前开窗，
	// 窗口内的重验/clear 会抢在仍在跑的旧回收前面下发。提前返回（status
	// 缺失、getLease 失败等）同样由 defer 覆盖；节点至多一次回执，不会有
	// 第二条结果。注销按操作身份比较：新一轮覆盖后旧回执不能摘掉新身份。
	advance := false
	revalidate := false
	defer func() {
		g.unregisterReclaimInFlightByID(msg.Device, msg.ReclaimID)
		if revalidate {
			// online 帧可能比 draining 回执先到，此时不能丢掉设备恢复触发。
			g.revalidateDraining(msg.Device)
		}
		if advance {
			if err := g.startReclaim(msg.Device, msg.LeaseID); err != nil {
				proto.Log("-", msg.LeaseID, msg.Device, "reclaim next resource: "+err.Error())
			}
		}
	}()
	// 中止调用的真实终态先落库：aru call result 与回收证据据此看到 FAILED，
	// 不依赖可能已丢失的单独 call_result（结果丢失后会被误定 LOST）。
	if msg.AbortedResult != nil {
		for _, dispatchID := range msg.AbortedResult.DispatchIDs {
			if _, err := g.updateCallByDispatch(dispatchID, msg.AbortedResult.Status, "", "", false); err != nil {
				proto.Log("-", msg.LeaseID, msg.Device, "reclaim aborted result: "+err.Error())
			}
		}
	}
	if msg.Status == "" {
		proto.Log("-", msg.LeaseID, msg.Device, "reclaim_result missing status")
		return
	}
	failedResources := make(map[string]struct{}, len(msg.FailedResources))
	for _, r := range msg.FailedResources {
		failedResources[r] = struct{}{}
	}
	if msg.Op == proto.ReclaimRevalidate || msg.Op == "clear" {
		g.mu.Lock()
		if g.reclaimResultCurrentLocked(msg) {
			if err := g.applyReclaimResourceStates(msg, msg.Resources, failedResources); err != nil {
				proto.Log("-", msg.LeaseID, msg.Device, "reclaim state persist: "+err.Error())
				g.mu.Unlock()
				return
			}
			if err := g.clearCompletedReclaim(msg.LeaseID); err != nil {
				proto.Log("-", msg.LeaseID, msg.Device, "reclaim clear pending: "+err.Error())
				g.mu.Unlock()
				return
			}
			advance = msg.LeaseID != "" && msg.Status == proto.ReclaimOK
			proto.Log("-", msg.LeaseID, msg.Device, msg.Op+" done status="+msg.Status+" "+msg.Error)
		}
		g.mu.Unlock()
		return
	}
	if msg.LeaseID == "" {
		proto.Log("-", "", msg.Device, "reclaim_result missing lease_id")
		return
	}
	if len(msg.ReclaimStuckCalls) > 0 {
		if err := g.saveReclaimStuckCalls(msg.LeaseID, msg.ReclaimStuckCalls); err != nil {
			proto.Log("-", msg.LeaseID, msg.Device, "reclaim stuck calls persist: "+err.Error())
			return
		}
	}
	g.mu.Lock()
	reason, advance, err := g.commitReclaimResultLocked(msg, failedResources)
	g.mu.Unlock()
	if err != nil {
		proto.Log("-", msg.LeaseID, msg.Device, "reclaim state persist: "+err.Error())
		return
	}
	if reason == "" {
		return
	}
	revalidate = msg.Status == proto.ReclaimDraining
	switch msg.Status {
	case proto.ReclaimOK:
		if len(msg.FailedResources) == 0 {
			proto.Log("-", msg.LeaseID, msg.Device, "reclaim ok reason="+reason)
		} else {
			proto.Log("-", msg.LeaseID, msg.Device, "reclaim ok reason="+reason+" failed_resources="+strings.Join(msg.FailedResources, ",")+" error="+msg.Error)
		}
		g.mu.Lock()
		granted, err := g.pumpLocked(g.clock.Now().UTC(), msg.Device)
		g.mu.Unlock()
		if err != nil {
			proto.Log("-", msg.LeaseID, msg.Device, "reclaim pump: "+err.Error())
			return
		}
		g.mu.Lock()
		type push struct {
			sess *wsSession
			gl   *lease.Lease
		}
		var pushes []push
		for _, gl := range granted {
			pushes = append(pushes, push{sess: g.conns[gl.Device], gl: gl})
		}
		g.mu.Unlock()
		for _, p := range pushes {
			if p.sess != nil {
				g.pushLeaseTo(p.sess, p.gl, "grant")
			}
		}
	case proto.ReclaimDraining:
		proto.Log("-", msg.LeaseID, msg.Device, "reclaim draining: "+msg.Error)
	case proto.ReclaimQuarantine:
		proto.Log("-", msg.LeaseID, msg.Device, "reclaim quarantined: "+msg.Error)
	}
}

// applyCallResult 把节点重连后上报的结果落库：RESULT_UNKNOWN 不是终态，
// 上报后变成真实结果；缓存已过期的（ResultExpired）定为终态 LOST。
// 有等待者的正常路径由 dispatchCall 消费，这里只兜底不被 deliver 丢弃。
func (g *Gateway) applyCallResult(msg proto.WSMessage) {
	if msg.DispatchID == "" {
		return
	}
	status := msg.Status
	if status == "" {
		status = proto.CallSucceeded
	}
	if msg.ResultExpired {
		status = proto.LOST
	}
	var result string
	if len(msg.Result) > 0 {
		result = string(msg.Result)
	}
	updated, err := g.updateCallByDispatch(msg.DispatchID, status, result, msg.Error, msg.ResultExpired)
	if err != nil {
		proto.Log(msg.CallID, "-", "-", "call result report: "+err.Error())
		return
	}
	if updated {
		proto.Log(msg.CallID, "-", "-", "call result recovered from node report status="+status)
	}
}

type clearTarget struct {
	resource string
	leaseID  string
}

// clearGroup 是按租约分组的 clear 下发单元：一条帧一个租约（或无租约组）。
type clearGroup struct {
	leaseID   string
	resources []string
}

// groupClearTargets 把 clear 目标按 leaseID 分组，保持首次出现顺序；无 leaseID
// 的目标单独成组（只做适配器清理与健康检查，节点不碰目录）。不同租约的资源
// 混在一帧里会把归属压丢：帧上只有一个 LeaseID，节点无法安全删除其他活跃
// 租约的目录。
func groupClearTargets(targets []clearTarget) []clearGroup {
	var groups []clearGroup
	index := make(map[string]int, len(targets))
	for _, t := range targets {
		i, ok := index[t.leaseID]
		if !ok {
			i = len(groups)
			index[t.leaseID] = i
			groups = append(groups, clearGroup{leaseID: t.leaseID})
		}
		groups[i].resources = append(groups[i].resources, t.resource)
	}
	return groups
}

// dispatchClear 请求节点重跑清理与健康检查；设备离线时返回 false 由调用方报告跳过。
func (g *Gateway) dispatchClear(device string, targets []clearTarget) bool {
	return g.dispatchClearWithOp(device, targets, "clear")
}

// dispatchClearWithOp 共享人工清理与自动重验的清理请求构造；二者通过 Op 区分结果权限。
// 目标按租约分组：每组一条 clear 帧、各自的 ReclaimID；已结束租约（released_at
// 非空）的组带 LeaseEnded=true，节点据此补完原回收（终止归属进程、删除租约
// 目录）。任一组写帧失败返回 false（调用方按不可达跳过并列出，资源保持隔离）。
func (g *Gateway) dispatchClearWithOp(device string, targets []clearTarget, op string) bool {
	if len(targets) == 0 {
		return true
	}
	for _, group := range groupClearTargets(targets) {
		g.mu.Lock()
		sess := g.conns[device]
		if sess == nil || g.reclaimInFlight[device][leaseReclaimKey(group.leaseID)] != "" {
			g.mu.Unlock()
			return false
		}
		leaseEnded := false
		if group.leaseID != "" {
			l, err := g.getLease(group.leaseID)
			if err != nil {
				g.mu.Unlock()
				proto.Log("-", group.leaseID, device, "clear lease lookup: "+err.Error())
				return false
			}
			leaseEnded = l.ReleasedAt != nil || l.ReclaimPendingAt != nil
		}
		// 目标筛选与实际派发不在同一临界区。重新核对状态、归属和在飞
		// 身份，不能覆盖期间登记的普通回收，也不能清理已再次授予的资源。
		for _, resource := range group.resources {
			if g.reclaimInFlight[device][resource] != "" {
				g.mu.Unlock()
				return false
			}
			var state string
			err := g.db.QueryRow(`SELECT state FROM resource_states WHERE device = ? AND resource = ?`, device, resource).Scan(&state)
			if err != nil || state != lease.StateDraining && (op != "clear" || state != lease.StateQuarantined) {
				g.mu.Unlock()
				if err != nil && err != sql.ErrNoRows {
					proto.Log("-", group.leaseID, device, "clear state lookup: "+err.Error())
				}
				return false
			}
			owner, err := g.lastLeaseForResource(device, resource)
			if err != nil || owner != group.leaseID {
				g.mu.Unlock()
				if err != nil {
					proto.Log("-", group.leaseID, device, "clear last lease: "+err.Error())
				}
				return false
			}
		}
		reclaimID, err := newReclaimID(sess)
		if err != nil {
			g.mu.Unlock()
			proto.Log("-", group.leaseID, device, "clear id: "+err.Error())
			return false
		}
		g.registerReclaimInFlightLocked(device, reclaimID, group.resources)
		if group.leaseID != "" {
			g.reclaimInFlight[device][leaseReclaimKey(group.leaseID)] = reclaimID
		}
		g.mu.Unlock()
		msg := proto.WSMessage{
			Type:       proto.WSReclaimClear,
			Op:         op,
			LeaseID:    group.leaseID,
			Device:     device,
			Resources:  group.resources,
			ReclaimID:  reclaimID,
			LeaseEnded: leaseEnded,
		}
		if err := sess.write(msg); err != nil {
			g.unregisterReclaimInFlightByID(device, reclaimID)
			proto.Log("-", group.leaseID, device, "clear dispatch: "+err.Error())
			// 写失败即未送达：与 sess==nil 同语义报不可达，由调用方跳过并列出。
			// 报 pending 等于宣称节点会回执，消息实际已静默丢弃，隔离资源
			// 不再有恢复触发点。
			return false
		}
	}
	return true
}

// clearTargetsForDevice 汇总设备上隔离与 draining 中的资源及各自最近持有的租约
// （清理需要租约 ID 构造会话）；回收/重验在飞的资源单独返回，不得重复下发；
// 设备离线时返回 false。
func (g *Gateway) clearTargetsForDevice(device string) ([]clearTarget, []string, []string, bool, error) {
	return g.clearTargetsForDeviceFiltered(device, nil)
}

// clearTargetsForDeviceFiltered 是 clear 目标筛选的公共形态（admin clear 与
// 持有者自解除共用，#236）：keep 为 nil 时放行全部隔离/draining 资源
// （admin clear 语义）；否则只放行 keep 返回真的资源行（持有者自解除只取
// 本租约触发的隔离）。返回值语义与 clearTargetsForDevice 一致。
func (g *Gateway) clearTargetsForDeviceFiltered(device string, keep func(resourceStateRow) bool) ([]clearTarget, []string, []string, bool, error) {
	dev, err := g.getDevice(device)
	if err != nil {
		return nil, nil, nil, false, err
	}
	states, err := g.loadResourceStateRows()
	if err != nil {
		return nil, nil, nil, false, err
	}
	var targets []clearTarget
	var deferred []string
	var inflight []string
	g.mu.Lock()
	for _, s := range states {
		if s.Device != device {
			continue
		}
		if lease.IsCompanion(s.Resource) || s.State != lease.StateQuarantined && s.State != lease.StateDraining {
			continue
		}
		if keep != nil && !keep(s) {
			continue
		}
		if !g.deviceAllowsResource(dev, s.Resource) {
			deferred = append(deferred, s.Resource)
			continue
		}
		if _, busy := g.reclaimInFlight[device][s.Resource]; busy {
			inflight = append(inflight, s.Resource)
			continue
		}
		lid, err := g.lastLeaseForResource(device, s.Resource)
		if err != nil {
			g.mu.Unlock()
			return nil, nil, nil, false, err
		}
		if lid != "" && g.reclaimInFlight[device][leaseReclaimKey(lid)] != "" {
			inflight = append(inflight, s.Resource)
			continue
		}
		targets = append(targets, clearTarget{resource: s.Resource, leaseID: lid})
	}
	available := dev.Status == proto.DeviceOnline || len(targets) > 0
	g.mu.Unlock()
	return targets, deferred, inflight, available, nil
}

// lastLeaseForResource 优先认仍占用的唯一资源行，再查无主状态的历史归属。
// 不用秒级 created_at 在当前占用与刚结束的历史租约之间猜归属。
func (g *Gateway) lastLeaseForResource(device, resource string) (string, error) {
	var id string
	err := g.db.QueryRow(`SELECT r.lease_id FROM lease_resources r JOIN leases l ON l.id = r.lease_id
		WHERE r.device = ? AND r.resource = ?
		ORDER BY r.released_at IS NULL DESC, l.created_at DESC, l.id DESC LIMIT 1`, device, resource).Scan(&id)
	if err == sql.ErrNoRows {
		return "", nil // 从未被持有的无主状态只清理适配器，不碰租约目录。
	}
	return id, err
}

// revalidateDraining 在设备恢复 online，或 DesktopOnly 下浏览器与手机等独立
// 资源仍可用时触发；只重验 deviceAllowsResource 允许的 draining 资源，待回收
// 租约仍留给原回收序列处理。
func (g *Gateway) revalidateDraining(device string) {
	targets, _, _, online, err := g.clearTargetsForDevice(device)
	if err != nil {
		proto.Log("-", "-", device, "revalidate: "+err.Error())
		return
	}
	if !online {
		return
	}
	pending, err := g.pendingReclaimLeases()
	if err != nil {
		proto.Log("-", "-", device, "revalidate pending reclaim leases: "+err.Error())
		return
	}
	pendingResources := make(map[string]struct{})
	for _, l := range pending {
		if l.Device != device {
			continue
		}
		for _, resource := range l.Resources {
			if reclaimPendingResource(resource) {
				pendingResources[resource.Name] = struct{}{}
			}
		}
	}
	states, err := g.loadResourceStateRows()
	if err != nil {
		proto.Log("-", "-", device, "revalidate load resource states: "+err.Error())
		return
	}
	stateByResource := make(map[string]resourceStateRow)
	for _, s := range states {
		if s.Device == device {
			stateByResource[s.Resource] = s
		}
	}
	var draining []clearTarget
	for _, t := range targets {
		s := stateByResource[t.resource]
		if s.State != lease.StateDraining {
			continue
		}
		if _, reclaiming := pendingResources[t.resource]; reclaiming && !(s.Reason == drainWaitingHealth && s.LeaseID == t.leaseID) {
			continue
		}
		draining = append(draining, t)
	}
	if len(draining) == 0 {
		return
	}
	proto.Log("-", "-", device, "device status permits resource, revalidating draining resources")
	g.dispatchClearWithOp(device, draining, proto.ReclaimRevalidate)
}
