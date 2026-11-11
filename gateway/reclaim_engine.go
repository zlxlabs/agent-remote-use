package gateway

import (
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

func reclaimLeaseResources(l *lease.Lease) []string {
	resources := make([]string, 0, len(l.Resources))
	for _, resource := range l.Resources {
		resources = append(resources, resource.Name)
	}
	return resources
}

const (
	quarantineReclaimFailed = "reclaim_failed"
	quarantineReasonMissing = "reason_missing"
	quarantineDetailMax     = 200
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
		m[r] = reclaimID
	}
}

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
		if m[r] != msg.ReclaimID {
			return false
		}
	}
	return true
}

// startReclaim 置资源 draining（清理完成前互斥继续有效）并向节点下发回收指令。
// 设备离线时只置状态：租约已标待回收，节点重连时由 hello 补发。
func (g *Gateway) startReclaim(l *lease.Lease, reason string, resources []string) {
	targets := resources
	if len(targets) == 0 {
		targets = lease.ActiveResources(l)
		if len(targets) == 0 {
			for _, r := range l.Resources {
				targets = append(targets, r.Name)
			}
		}
	}
	g.mu.Lock()
	sess := g.conns[l.Device]
	reclaimID, err := newReclaimID(sess)
	if err != nil {
		g.mu.Unlock()
		proto.Log("-", l.ID, l.Device, "reclaim id: "+err.Error())
		return
	}
	for _, r := range targets {
		if err := g.setResourceState(l.Device, r, lease.StateDraining); err != nil {
			proto.Log("-", l.ID, l.Device, "reclaim drain state: "+err.Error())
		}
	}
	if sess == nil {
		g.mu.Unlock()
		proto.Log("-", l.ID, l.Device, "reclaim deferred, node offline")
		return
	}
	g.registerReclaimInFlightLocked(l.Device, reclaimID, targets)
	g.mu.Unlock()
	// Resources 为空表示全部资源；置 draining 用的是 targets，下发指令保留
	// 原语义（nil=全部），节点回显时网关才能区分全量与资源级回收。
	msg := proto.WSMessage{
		Type:           proto.WSReclaim,
		LeaseID:        l.ID,
		Device:         l.Device,
		Resources:      resources,
		LeaseResources: reclaimLeaseResources(l),
		Reason:         reason,
		ReclaimID:      reclaimID,
	}
	if err := sess.write(msg); err != nil {
		g.unregisterReclaimInFlightByID(l.Device, reclaimID)
		proto.Log("-", l.ID, l.Device, "reclaim dispatch: "+err.Error())
	}
}

// pendingReclaimLeases 返回待回收且未完成的租约，供 hello 补发与设备状态恢复
// 推进共用（resumePendingReclaims）。
func (g *Gateway) pendingReclaimLeases() ([]*lease.Lease, error) {
	return g.queryLeases(`WHERE reclaim_pending_at IS NOT NULL ORDER BY created_at, id`)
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

// resumePendingReclaims 推进设备的待回收租约：置 draining、生成回收身份并下发。
// hello 与设备状态恢复两个消费者复用同一段补发：节点 hello（断连/重启期间标记
// 的过期、归还、强制回收）与设备恢复 online（locked、tool_unavailable 等
// 期间归还的租约——节点连接未断，状态恢复不产生 hello，只靠 hello 补发时
// 资源被静默占住直到碰巧重连）。设备无连接时不下发，与基线一致：离线期间
// 标记的待回收仍由下一次 hello 补发。资源回收在途（已有 ReclaimID 登记）的
// 租约跳过，同一租约不并发下发两次；reason 丢失的租约不出帧，资源直接隔离。
func (g *Gateway) resumePendingReclaims(device string) {
	pending, err := g.pendingReclaimLeases()
	if err != nil {
		proto.Log("-", "-", device, "resume pending load: "+err.Error())
		return
	}
	g.mu.Lock()
	sess := g.conns[device]
	if sess == nil {
		g.mu.Unlock()
		return
	}
	var orders []proto.WSMessage
	for _, l := range pending {
		if l.Device != device {
			continue
		}
		reason := l.ReclaimReason
		if reason == "" {
			proto.Log("-", l.ID, device, "reclaim pending reason missing; quarantining resources")
			for _, r := range lease.ActiveResources(l) {
				_ = g.writeQuarantined(device, r, quarantineReasonMissing, l.ID, "", false)
			}
			continue
		}
		resources := lease.ActiveResources(l)
		inFlight := false
		for _, r := range resources {
			if _, busy := g.reclaimInFlight[device][r]; busy {
				inFlight = true
				break
			}
		}
		if inFlight {
			continue
		}
		for _, r := range resources {
			if err := g.setResourceState(device, r, lease.StateDraining); err != nil {
				proto.Log("-", l.ID, device, "reclaim drain state: "+err.Error())
			}
		}
		reclaimID, err := newReclaimID(sess)
		if err != nil {
			proto.Log("-", l.ID, device, "reclaim id: "+err.Error())
			continue
		}
		g.registerReclaimInFlightLocked(device, reclaimID, resources)
		orders = append(orders, proto.WSMessage{
			Type:           proto.WSReclaim,
			LeaseID:        l.ID,
			Device:         device,
			Resources:      nil,
			LeaseResources: reclaimLeaseResources(l),
			Reason:         reason,
			ReclaimID:      reclaimID,
		})
	}
	g.mu.Unlock()
	for _, order := range orders {
		if err := sess.write(order); err != nil {
			g.unregisterReclaimInFlightByID(device, order.ReclaimID)
			proto.Log("-", order.LeaseID, device, "reclaim dispatch: "+err.Error())
		}
	}
}

// applyReclaimResult 应用节点的回收结果：
//   - ok：过期/归还恢复可用；节点重启与强制回收时桌面资源即使成功也进隔离（设计）；
//     浏览器与其他资源恢复。恢复可用后驱动队列。
//   - draining：健康检查因设备级原因失败，保持 draining，设备恢复后重验。
//   - quarantined：任一步失败，资源进隔离，不放回可用。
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
	defer func() {
		g.unregisterReclaimInFlightByID(msg.Device, msg.ReclaimID)
		if msg.Op != proto.ReclaimRevalidate && msg.Op != "clear" && msg.Status == proto.ReclaimDraining {
			// 设备级失败（draining）：登记解除后补一次重验。revalidate/clear
			// 的结果不进此分支，避免节点持续回 draining 时形成重验循环。
			g.revalidateDraining(msg.Device)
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
	if msg.Op == proto.ReclaimRevalidate {
		for _, r := range msg.Resources {
			switch msg.Status {
			case proto.ReclaimOK:
				if _, failed := failedResources[r]; failed {
					_ = g.writeQuarantined(msg.Device, r, quarantineReclaimFailed, msg.LeaseID, msg.Error, false)
					continue
				}
				if _, err := g.db.Exec(`DELETE FROM resource_states WHERE device = ? AND resource = ? AND state = ?`,
					msg.Device, r, lease.StateDraining); err != nil {
					proto.Log("-", msg.LeaseID, msg.Device, "revalidate restore: "+err.Error())
				}
			case proto.ReclaimQuarantine:
				_ = g.writeQuarantined(msg.Device, r, quarantineReclaimFailed, msg.LeaseID, msg.Error, true)
			case proto.ReclaimDraining:
				// 保持 draining，等设备恢复再次重验。
			}
		}
		proto.Log("-", msg.LeaseID, msg.Device, "revalidate done status="+msg.Status+" "+msg.Error)
		return
	}
	if msg.Op == "clear" {
		// clear（管理员确认解除隔离）只作用于资源状态，无租约语义。
		for _, r := range msg.Resources {
			switch msg.Status {
			case proto.ReclaimOK:
				if _, failed := failedResources[r]; failed {
					_ = g.writeQuarantined(msg.Device, r, quarantineReclaimFailed, msg.LeaseID, msg.Error, false)
					continue
				}
				if err := g.clearResourceState(msg.Device, r); err != nil {
					proto.Log("-", "", msg.Device, "clear restore: "+err.Error())
				}
			case proto.ReclaimQuarantine:
				_ = g.writeQuarantined(msg.Device, r, quarantineReclaimFailed, msg.LeaseID, msg.Error, false)
			case proto.ReclaimDraining:
				// 保持 draining，等设备恢复再次重验。
			}
		}
		proto.Log("-", msg.LeaseID, msg.Device, "clear done status="+msg.Status+" "+msg.Error)
		return
	}
	if msg.LeaseID == "" {
		proto.Log("-", "", msg.Device, "reclaim_result missing lease_id")
		return
	}
	l, err := g.getLease(msg.LeaseID)
	if err != nil {
		proto.Log("-", msg.LeaseID, msg.Device, "reclaim_result lease: "+err.Error())
		return
	}
	reason := msg.Op
	if reason == "" {
		reason = l.ReclaimReason
	}
	if reason == "" || l.ReclaimPendingAt != nil && l.ReclaimReason == "" {
		proto.Log("-", l.ID, l.Device, "reclaim result reason missing; quarantining resources")
		resources := msg.Resources
		if len(resources) == 0 {
			resources = lease.ActiveResources(l)
			if len(resources) == 0 {
				for _, r := range l.Resources {
					resources = append(resources, r.Name)
				}
			}
		}
		for _, r := range resources {
			_ = g.writeQuarantined(l.Device, r, quarantineReasonMissing, l.ID, "", false)
		}
		return
	}
	// 回收已有终态，清掉待回收标记，避免下次重连重复下发。
	if err := g.clearReclaimPending(msg.LeaseID); err != nil {
		proto.Log("-", msg.LeaseID, msg.Device, "reclaim clear pending: "+err.Error())
	}
	// 全量回收到终态后把租约行与资源行标为已结束（过期标记与强制回收只置
	// pending 不置 released，不清则互斥占用永不解除）；资源级回收由归还时
	// 的 saveResourceReleased 负责，这里不动。
	if len(msg.Resources) == 0 && l.ReleasedAt == nil {
		out := lease.Release(g.clock.Now().UTC(), l)
		if err := g.saveReleased(out); err != nil {
			proto.Log("-", msg.LeaseID, msg.Device, "reclaim stamp released: "+err.Error())
		}
	}
	resources := msg.Resources
	if len(resources) == 0 {
		resources = lease.ActiveResources(l)
		if len(resources) == 0 {
			// 全部资源已逐个归还：查该租约的全部资源行。
			for _, r := range l.Resources {
				resources = append(resources, r.Name)
			}
		}
	}
	switch msg.Status {
	case proto.ReclaimOK:
		for _, r := range resources {
			if _, failed := failedResources[r]; failed {
				proto.Log("-", l.ID, l.Device, "reclaim failed resource="+r+" error="+msg.Error)
				_ = g.writeQuarantined(l.Device, r, quarantineReclaimFailed, l.ID, msg.Error, false)
				continue
			}
			if reason == proto.ReclaimRestart || reason == proto.ReclaimRevoke {
				if lease.IsDesktop(r) {
					_ = g.writeQuarantined(l.Device, r, reason, l.ID, "", false)
					continue
				}
			}
			if err := g.clearResourceState(l.Device, r); err != nil {
				proto.Log("-", l.ID, l.Device, "reclaim restore: "+err.Error())
			}
		}
		if len(msg.FailedResources) == 0 {
			proto.Log("-", l.ID, l.Device, "reclaim ok reason="+reason)
		} else {
			proto.Log("-", l.ID, l.Device, "reclaim ok reason="+reason+" failed_resources="+strings.Join(msg.FailedResources, ",")+" error="+msg.Error)
		}
		g.mu.Lock()
		granted, err := g.pumpLocked(g.clock.Now().UTC(), l.Device)
		g.mu.Unlock()
		if err != nil {
			proto.Log("-", l.ID, l.Device, "reclaim pump: "+err.Error())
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
		// 设备级健康检查失败的资源保持 draining；清理失败的资源独立隔离。
		for _, r := range msg.FailedResources {
			_ = g.writeQuarantined(l.Device, r, quarantineReclaimFailed, l.ID, msg.Error, false)
		}
		proto.Log("-", l.ID, l.Device, "reclaim draining: "+msg.Error)
	case proto.ReclaimQuarantine:
		for _, r := range resources {
			_ = g.writeQuarantined(l.Device, r, quarantineReclaimFailed, l.ID, msg.Error, false)
		}
		proto.Log("-", l.ID, l.Device, "reclaim quarantined: "+msg.Error)
	default:
		proto.Log("-", l.ID, l.Device, "reclaim_result unknown status "+msg.Status)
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
	g.mu.Lock()
	sess := g.conns[device]
	g.mu.Unlock()
	if sess == nil {
		return false
	}
	dispatched := true
	for _, group := range groupClearTargets(targets) {
		leaseEnded := false
		if group.leaseID != "" {
			l, err := g.getLease(group.leaseID)
			if err != nil {
				// 租约行查不到：结束与否未经证实，按 false 处理（节点不删目录
				// 的安全侧），留日志。删目录是危险动作，未知事实不能猜。
				proto.Log("-", group.leaseID, device, "clear lease lookup: "+err.Error())
			} else {
				leaseEnded = l.ReleasedAt != nil
			}
		}
		g.mu.Lock()
		reclaimID, err := newReclaimID(sess)
		if err != nil {
			g.mu.Unlock()
			proto.Log("-", group.leaseID, device, "clear id: "+err.Error())
			dispatched = false
			continue
		}
		g.registerReclaimInFlightLocked(device, reclaimID, group.resources)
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
			dispatched = false
		}
	}
	return dispatched
}

// clearTargetsForDevice 汇总设备上隔离与 draining 中的资源及各自最近持有的租约
// （清理需要租约 ID 构造会话）；回收/重验在飞的资源单独返回，不得重复下发；
// 设备离线时返回 false。
func (g *Gateway) clearTargetsForDevice(device string) ([]clearTarget, []string, []string, bool, error) {
	dev, err := g.getDevice(device)
	if err != nil {
		return nil, nil, nil, false, err
	}
	states, err := g.loadResourceStates()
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
		if s.State != lease.StateQuarantined && s.State != lease.StateDraining {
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
		t := clearTarget{resource: s.Resource}
		lid, err := g.lastLeaseForResource(device, s.Resource)
		if err != nil {
			proto.Log("-", "-", device, "clear last lease: "+err.Error())
		} else {
			t.leaseID = lid
		}
		targets = append(targets, t)
	}
	available := dev.Status == proto.DeviceOnline || len(targets) > 0
	g.mu.Unlock()
	return targets, deferred, inflight, available, nil
}

// lastLeaseForResource 查设备上某资源最近一次被哪个租约持有（清理会话引用）。
// 归属前提：调用方只对隔离（quarantined）与 draining 中的资源调用本函数，
// 这两种状态的资源不能被新租约借走（互斥不放行），所以「最近持有者」就是
// 待清理现场的所有者；不为此持久化第二份归属表。
func (g *Gateway) lastLeaseForResource(device, resource string) (string, error) {
	leases, err := g.queryLeases(`WHERE device = ? ORDER BY created_at DESC, id DESC`, device)
	if err != nil {
		return "", err
	}
	for _, l := range leases {
		for _, r := range l.Resources {
			if r.Name == resource {
				return l.ID, nil
			}
		}
	}
	return "", proto.NewError(proto.NOT_FOUND, "no lease held this resource")
}

// revalidateDraining 在设备恢复 online，或 DesktopOnly 下浏览器仍可用时触发；
// 只重验 deviceAllowsResource 允许的 draining 资源，待回收租约仍留给原回收序列处理。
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
		for _, resource := range lease.ActiveResources(l) {
			pendingResources[resource] = struct{}{}
		}
	}
	states, err := g.loadResourceStates()
	if err != nil {
		proto.Log("-", "-", device, "revalidate load resource states: "+err.Error())
		return
	}
	stateByResource := make(map[string]string)
	for _, s := range states {
		if s.Device == device {
			stateByResource[s.Resource] = s.State
		}
	}
	var draining []clearTarget
	for _, t := range targets {
		if stateByResource[t.resource] != lease.StateDraining {
			continue
		}
		if _, reclaiming := pendingResources[t.resource]; reclaiming {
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
