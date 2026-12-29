package gateway

import (
	"database/sql"
	"maps"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/zlxlabs/agent-remote-use/lease"
	"github.com/zlxlabs/agent-remote-use/proto"
)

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
	return g.persistQuarantine(g.db, device, resource, reason, leaseID, detail, "", onlyIfDraining, nil)
}

func (g *Gateway) persistQuarantine(db sqlExecer, device, resource, reason, leaseID, detail, bootID string, onlyIfDraining bool, actorProof *bool) error {
	if lease.IsCompanion(resource) {
		// 伴随资源生命周期是租约级（#449 A1）：失败终态写 lease_resources 自身，
		// 不写设备级 resource_states（主键 (device, resource) 不能被共享的 fs
		// 独占，否则阻塞其他租约申请/使用）。
		return persistCompanionReclaimFailed(db, leaseID, device, resource, detail, bootID, g.clock.Now().Unix())
	}
	if reason == "" {
		err := proto.NewError(proto.INTERNAL, "quarantine reason required")
		proto.Log("-", leaseID, device, "quarantine-write-failed "+err.Error())
		return err
	}
	actorPossible := lease.IsDesktop(resource) || actorProof == nil || *actorProof
	detail = truncateQuarantineDetail(detail)
	now := g.clock.Now().Unix()
	var err error
	if onlyIfDraining {
		_, err = db.Exec(
			`UPDATE resource_states SET state = ?, reason = ?, lease_id = ?, detail = ?, reclaim_boot_id = ?, actor_possible = ?, updated_at = ?,
			 since = CASE WHEN state = ? AND since != 0 THEN since ELSE ? END
			 WHERE device = ? AND resource = ? AND state = ?`,
			lease.StateQuarantined, reason, leaseID, detail, bootID, actorPossible, now,
			lease.StateQuarantined, now,
			device, resource, lease.StateDraining,
		)
	} else {
		_, err = db.Exec(
			`INSERT INTO resource_states(device, resource, state, reason, since, lease_id, detail, reclaim_boot_id, actor_possible, updated_at)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			 ON CONFLICT(device, resource) DO UPDATE SET
			   state = excluded.state,
			   reason = excluded.reason,
			   lease_id = excluded.lease_id,
			   detail = excluded.detail,
			   reclaim_boot_id = excluded.reclaim_boot_id,
			   actor_possible = excluded.actor_possible,
			   updated_at = excluded.updated_at,
			   since = CASE WHEN resource_states.state = ? AND resource_states.since != 0
			     THEN resource_states.since ELSE excluded.since END`,
			device, resource, lease.StateQuarantined, reason, now, leaseID, detail, bootID, actorPossible, now,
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

type companionReclaim struct {
	resource  string
	reclaimID string
}

// Each index is guarded by g.mu. Companion resources can belong to several
// concurrent commands, while other resources and leases each have one owner.
type deviceReclaimFlight struct {
	resources  map[string]string // resource -> reclaim ID
	leases     map[string]string // lease ID -> reclaim ID
	companions map[companionReclaim]struct{}
	previous   map[string]string // previous reclaim ID -> current reclaim ID
}

func (f deviceReclaimFlight) matchesResource(resource, reclaimID string) bool {
	if lease.IsCompanion(resource) {
		_, ok := f.companions[companionReclaim{resource, reclaimID}]
		return ok
	}
	return f.resources[resource] == reclaimID
}

func (g *Gateway) registerReclaimInFlightLocked(device, leaseID, reclaimID string, resources []string) {
	flight, ok := g.reclaimInFlight[device]
	if !ok {
		flight = deviceReclaimFlight{
			resources:  make(map[string]string),
			leases:     make(map[string]string),
			companions: make(map[companionReclaim]struct{}),
			previous:   make(map[string]string),
		}
		g.reclaimInFlight[device] = flight
	}
	for _, r := range resources {
		if lease.IsCompanion(r) {
			flight.companions[companionReclaim{r, reclaimID}] = struct{}{}
		} else {
			flight.resources[r] = reclaimID
		}
	}
	if leaseID != "" {
		flight.leases[leaseID] = reclaimID
	}
}

func (g *Gateway) unregisterReclaimInFlightByID(device, reclaimID string) {
	if reclaimID == "" {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.unregisterReclaimInFlightByIDLocked(device, reclaimID)
}

func (g *Gateway) unregisterReclaimInFlightByIDLocked(device, reclaimID string) {
	flight := g.reclaimInFlight[device]
	matches := func(_, id string) bool { return id == reclaimID }
	maps.DeleteFunc(flight.resources, matches)
	maps.DeleteFunc(flight.leases, matches)
	maps.DeleteFunc(flight.previous, matches)
	maps.DeleteFunc(flight.companions, func(key companionReclaim, _ struct{}) bool { return key.reclaimID == reclaimID })
	if len(flight.resources)+len(flight.leases)+len(flight.companions)+len(flight.previous) == 0 {
		delete(g.reclaimInFlight, device)
	}
}

func (g *Gateway) reclaimResultCurrentLocked(msg proto.WSMessage) bool {
	if msg.ReclaimID == "" {
		return false
	}
	flight := g.reclaimInFlight[msg.Device]
	if len(msg.Resources) == 0 {
		for _, index := range []map[string]string{flight.resources, flight.leases, flight.previous} {
			for _, id := range index {
				if id == msg.ReclaimID {
					return true
				}
			}
		}
		for key := range flight.companions {
			if key.reclaimID == msg.ReclaimID {
				return true
			}
		}
		return false
	}
	for _, r := range msg.Resources {
		if !flight.matchesResource(r, msg.ReclaimID) {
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
	if flight.leases[leaseID] != "" {
		return order, nil
	}
	l, err := g.getLease(leaseID)
	if err != nil {
		return order, err
	}
	states, err := g.queryResourceStateRows(persistentResourceStates)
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
		// reclaim_failed_at 非空是伴随资源的回收失败终态（0409）：不再重发，
		// 等 admin clear 重清验证（#449 A1）。
		if !reclaimPendingResource(r) || deferred[r.Name] || r.ReclaimFailedAt != nil {
			continue
		}
		if flight.resources[r.Name] != "" {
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
	g.registerReclaimInFlightLocked(device, leaseID, reclaimID, targets)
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
		AND r.holder_released_at IS NOT NULL AND r.released_at IS NULL AND r.reclaim_failed_at IS NULL)
		ORDER BY created_at, id`)
}

// reconcileOnHello 读取旧启动代和本设备活跃租约；若已重启，则在 hello 的
// 事务中将这些租约标待回收。原占用保留，注册完成后由 resumePendingReclaims 补发。
// 返回改写前的持久化 boot_id（persistDeviceStatus 在同一事务更晚处才更新它），
// 它是「是否同启动代」的唯一真源：网关进程重启只丢内存 b.boot，设备没有换
// 启动代，不能据此清 boot_readiness（#449 A5）。
func (g *Gateway) reconcileOnHello(tx *sql.Tx, device, bootID string) (leases []*lease.Lease, previousBoot string, restarted bool, err error) {
	if err := tx.QueryRow(`SELECT boot_id FROM devices WHERE name = ?`, device).Scan(&previousBoot); err != nil {
		return nil, "", false, err
	}
	leases, err = queryLeases(tx, `WHERE device = ? AND released_at IS NULL AND reclaim_pending_at IS NULL ORDER BY created_at, id`, device)
	if err != nil {
		return nil, "", false, err
	}
	if previousBoot == "" || previousBoot == bootID {
		return leases, previousBoot, false, nil
	}
	now := g.clock.Now().UTC()
	for _, l := range leases {
		if err := persistReclaim(tx, lease.MarkReclaimPending(now, l, proto.ReclaimRestart)); err != nil {
			return nil, "", false, err
		}
	}
	return leases, previousBoot, true, nil
}

// resumePendingReclaims 供节点 hello 和设备恢复 online 共用。
// 遍历待回收租约时单条失败记日志并继续（#449 A8）：首错中断会让
// 后面的待回收租约全部失去本轮派发机会。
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
				continue
			}
		}
	}
}

// reconcilePendingReclaims 从数据库对账推进全部已提交的待回收意图：
// 查出资源仍占用的待回收租约，逐台设备补发回收（#449 A8）。startReclaim
// 幂等：在飞租约直接跳过；资源已到终态（隔离）不重复派发；设备离线
// （无会话）返回 nil 自然跳过，等 hello 或设备恢复推进。单条失败记日志
// 继续，不因首错中断整批。由周期清扫每拍调用，与事件驱动的
// resumePendingReclaims 共同保证「落库即必有派发路径」。
func (g *Gateway) reconcilePendingReclaims() {
	pending, err := g.pendingReclaimLeases()
	if err != nil {
		proto.Log("-", "-", "-", "reconcile pending load: "+err.Error())
		return
	}
	for _, l := range pending {
		if err := g.startReclaim(l.Device, l.ID); err != nil {
			proto.Log("-", l.ID, l.Device, "reconcile pending dispatch: "+err.Error())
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
	flight := g.reclaimInFlight[msg.Device]
	currentID := flight.leases[msg.LeaseID]
	if msg.ErrorCode == proto.BUSY {
		if msg.LeaseID != "" && currentID == msg.ReclaimID && g.reclaimResultCurrentLocked(msg) &&
			msg.PreviousReclaimID != "" && msg.PreviousReclaimID != msg.ReclaimID {
			flight.previous[msg.PreviousReclaimID] = msg.ReclaimID
			proto.Log("-", msg.LeaseID, msg.Device, "reclaim-result busy; awaiting original reclaim_id="+msg.PreviousReclaimID)
		}
		g.mu.Unlock()
		return
	}
	if resolved := flight.previous[msg.ReclaimID]; resolved != "" && resolved == currentID {
		// Resolve against the resent command's registered targets and occupancy.
		msg.ReclaimID = resolved
	}
	if !g.reclaimResultCurrentLocked(msg) {
		g.mu.Unlock()
		proto.Log("-", msg.LeaseID, msg.Device, "stale reclaim_result discarded reclaim_id="+msg.ReclaimID)
		return
	}
	// 状态落库、pump 与注销必须同锁。队列 HTTP 响应可早于节点通知；
	// 新持有者归还时，已结束的旧回收不能再挡住新回收下发。
	var granted []*lease.Lease
	advance := false
	revalidate := false
	defer func() {
		g.unregisterReclaimInFlightByIDLocked(msg.Device, msg.ReclaimID)
		g.mu.Unlock()
		g.pushLeaseGrants(granted)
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
			if _, err := g.updateCallByDispatchLocked(dispatchID, msg.AbortedResult.Status); err != nil {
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
		var err error
		granted, err = g.applyReclaimResourceStates(msg, msg.Resources, failedResources)
		if err == nil {
			err = g.clearCompletedReclaim(msg.LeaseID)
		}
		if err != nil {
			proto.Log("-", msg.LeaseID, msg.Device, "reclaim state persist: "+err.Error())
			return
		}
		advance = msg.LeaseID != "" && msg.Status == proto.ReclaimOK
		proto.Log("-", msg.LeaseID, msg.Device, msg.Op+" done status="+msg.Status+" "+msg.Error)
		return
	}
	if msg.LeaseID == "" {
		proto.Log("-", "", msg.Device, "reclaim_result missing lease_id")
		return
	}
	if len(msg.ReclaimStuckCalls) > 0 {
		if err := g.saveReclaimStuckCallsLocked(msg.LeaseID, msg.BootID, msg.ReclaimStuckCalls); err != nil {
			proto.Log("-", msg.LeaseID, msg.Device, "reclaim stuck calls persist: "+err.Error())
			return
		}
	}
	var reason string
	var err error
	var complete bool
	reason, advance, complete, granted, err = g.commitReclaimResultLocked(msg, failedResources)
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
		if !complete {
			// 按实际落库结果报告：有目标仍留在 draining（判定被丢弃或未提交），
			// 租约仍待回收，不打 reclaim ok（#449 A6）。
			proto.Log("-", msg.LeaseID, msg.Device, "reclaim incomplete reason="+reason+" resources left draining")
			break
		}
		if len(msg.FailedResources) == 0 {
			proto.Log("-", msg.LeaseID, msg.Device, "reclaim ok reason="+reason)
		} else {
			proto.Log("-", msg.LeaseID, msg.Device, "reclaim ok reason="+reason+" failed_resources="+strings.Join(msg.FailedResources, ",")+" error="+msg.Error)
		}
	case proto.ReclaimDraining:
		proto.Log("-", msg.LeaseID, msg.Device, "reclaim draining: "+msg.Error)
	case proto.ReclaimQuarantine:
		proto.Log("-", msg.LeaseID, msg.Device, "reclaim quarantined: "+msg.Error)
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
		flight := g.reclaimInFlight[device]
		if sess == nil || flight.leases[group.leaseID] != "" {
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
			if flight.resources[resource] != "" {
				g.mu.Unlock()
				return false
			}
			if op == "clear" && lease.IsCompanion(resource) {
				// 伴随资源的失败终态在 lease_resources（0409），设备级
				// resource_states 没有它的行；按租约行核对，不查
				// lastLeaseForResource（fs 可被多租约同时持有，最近租约
				// 不一定是失败行的归属）。
				var failed bool
				err := g.db.QueryRow(`SELECT reclaim_failed_at IS NOT NULL AND released_at IS NULL
					FROM lease_resources WHERE lease_id = ? AND device = ? AND resource = ?`,
					group.leaseID, device, resource).Scan(&failed)
				if err != nil || !failed {
					g.mu.Unlock()
					if err != nil && err != sql.ErrNoRows {
						proto.Log("-", group.leaseID, device, "clear companion lookup: "+err.Error())
					}
					return false
				}
				continue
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
		g.registerReclaimInFlightLocked(device, group.leaseID, reclaimID, group.resources)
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
	states, err := g.queryResourceStateRows(persistentResourceStates)
	if err != nil {
		return nil, nil, nil, false, err
	}
	var targets []clearTarget
	var deferred []string
	var inflight []string
	g.mu.Lock()
	flight := g.reclaimInFlight[device]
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
		if _, busy := flight.resources[s.Resource]; busy {
			inflight = append(inflight, s.Resource)
			continue
		}
		lid, err := g.lastLeaseForResource(device, s.Resource)
		if err != nil {
			g.mu.Unlock()
			return nil, nil, nil, false, err
		}
		if lid != "" && flight.leases[lid] != "" {
			inflight = append(inflight, s.Resource)
			continue
		}
		targets = append(targets, clearTarget{resource: s.Resource, leaseID: lid})
	}
	if keep == nil {
		// admin clear 额外收集租约级回收失败终态的伴随资源行：它们不在
		// 设备级 resource_states（0409），持有者自解除（keep != nil）不涉及。
		// 在飞检查只看租约键：伴随资源的在飞身份按回收身份隔离，普通资源键
		// 查不到它们，也不该挡住其他租约的共享 fs。
		failed, err := g.failedCompanionReclaims(device)
		if err != nil {
			g.mu.Unlock()
			return nil, nil, nil, false, err
		}
		for _, f := range failed {
			if !g.deviceAllowsResource(dev, f.resource) {
				deferred = append(deferred, f.resource)
				continue
			}
			if flight.leases[f.leaseID] != "" {
				inflight = append(inflight, f.resource)
				continue
			}
			targets = append(targets, f)
		}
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

// revalidateDraining checks eligible draining resources when the device is online.
// Pending leases remain the responsibility of the original reclaim sequence.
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
	states, err := g.queryResourceStateRows(persistentResourceStates)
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
