package gateway

import (
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/zlxlabs/agent-remote-use/lease"
	"github.com/zlxlabs/agent-remote-use/proto"
)

func init() { registerRoutes(leaseRoutes()...) }

func leaseRoutes() []route {
	return []route{
		{method: "POST", path: "/v1/leases", kinds: agentOnly, fn: handleLeaseAcquire},
		{method: "POST", path: "/v1/leases/renew", kinds: agentOnly, fn: handleLeaseRenew},
		{method: "POST", path: "/v1/leases/extend", kinds: agentOnly, fn: handleLeaseExtend},
		{method: "POST", path: "/v1/leases/release", kinds: agentOnly, fn: handleLeaseRelease},
		{method: "GET", path: "/v1/leases/{id}", kinds: agentOrAdmin, fn: handleLeaseGet},
	}
}

func leaseJSON(l *lease.Lease) map[string]any {
	m := map[string]any{
		"lease_id":    l.ID,
		"device":      l.Device,
		"resources":   lease.ActiveResources(l),
		"ttl_seconds": int64(l.TTL / time.Second),
		"created_at":  l.CreatedAt.Unix(),
		"expires_at":  l.ExpiresAt.Unix(),
	}
	if l.ReleasedAt != nil {
		m["released_at"] = l.ReleasedAt.Unix()
	}
	if l.ReclaimPendingAt != nil {
		m["reclaim_pending"] = true
		m["reclaim_reason"] = l.ReclaimReason
	}
	return m
}

type acquireRequest struct {
	Device      string   `json:"device"`
	Platform    string   `json:"platform"`
	Tags        []string `json:"tags"`
	Resource    string   `json:"resource"`
	Resources   []string `json:"resources"`
	TTLSeconds  int64    `json:"ttl_seconds"`
	WaitSeconds int64    `json:"wait_seconds"`
	Holder      string   `json:"holder"`
}

// acquireWants 归一请求资源：resources 列表优先，兼容单资源时期的 resource 字段。
func acquireWants(req *acquireRequest) []string {
	if len(req.Resources) > 0 {
		return req.Resources
	}
	if req.Resource != "" {
		return []string{req.Resource}
	}
	return nil
}

// respondLeaseGranted 写 acquire 成功响应：leaseJSON 加 lease 句柄字段
// （<lease_id>.<secret>）；secret 只出现在这个响应里。
func respondLeaseGranted(w http.ResponseWriter, l *lease.Lease, secret string) {
	m := leaseJSON(l)
	m["lease"] = l.ID + "." + secret
	writeJSON(w, http.StatusOK, m)
}

// markExpiredLocked 在到期路径上把租约标记为待回收（幂等）。
func (g *Gateway) markExpiredLocked(now time.Time, l *lease.Lease) {
	if m, changed := lease.MarkExpired(now, l); changed {
		if err := g.updateReclaim(m); err != nil {
			proto.Log("-", l.ID, l.Device, "mark expired: "+err.Error())
		}
	}
}

// wantsExecWithoutDesktop 报告 wants 是否含 exec 资源（exec 或 exec: 前缀）
// 而不含任何桌面资源。exec 调用在节点侧要求同一租约持有桌面资源
// （node/stage_authorize.go），不带桌面的 exec 租约批出来后调用必然失败，
// 申请时直接拒绝（#236）；等待排队的申请在入队前同样经过本判定。
func wantsExecWithoutDesktop(wants []string) bool {
	hasExec := false
	for _, w := range wants {
		if w == "exec" || strings.HasPrefix(w, "exec:") {
			hasExec = true
			break
		}
	}
	return hasExec && !lease.WantsDesktop(wants)
}

func handleLeaseAcquire(g *Gateway, id *identity, w http.ResponseWriter, r *http.Request) {
	var req acquireRequest
	if err := readJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	// 设备选择器：设备名、平台或标签三选一（设计「### 租约」）。
	if req.Device == "" && req.Platform == "" && len(req.Tags) == 0 {
		writeErr(w, proto.NewError(proto.BAD_REQUEST, "device, platform or tags required"))
		return
	}
	if req.Device != "" && (req.Platform != "" || len(req.Tags) > 0) {
		writeErr(w, proto.NewError(proto.BAD_REQUEST, "device cannot be combined with platform or tags"))
		return
	}
	if !validHolderLabel(req.Holder) {
		writeErr(w, proto.NewError(proto.BAD_REQUEST, "holder required"))
		return
	}
	secret, secretHash, err := newLeaseSecret()
	if err != nil {
		writeErr(w, err)
		return
	}
	wants := acquireWants(&req)
	if len(wants) == 0 {
		writeErr(w, proto.NewError(proto.BAD_REQUEST, "at least one resource required"))
		return
	}
	if wantsExecWithoutDesktop(wants) {
		writeErr(w, proto.NewError(proto.BAD_REQUEST, "exec requires a desktop resource on the same lease; also request desktop"))
		return
	}
	waitSeconds := req.WaitSeconds
	if waitSeconds > maxWaitSeconds {
		waitSeconds = maxWaitSeconds
	}
	if waitSeconds < 0 {
		waitSeconds = 0
	}
	wait := time.Duration(waitSeconds) * time.Second

	g.mu.Lock()
	now := g.clock.Now().UTC()
	candidates, err := g.selectorCandidates(req.Device, req.Platform, req.Tags)
	if err != nil {
		g.mu.Unlock()
		writeErr(w, err)
		return
	}
	if len(candidates) == 0 {
		g.mu.Unlock()
		writeErr(w, proto.NewError(proto.NO_MATCH, "no device matches selector"))
		return
	}
	// 授权过滤：不在令牌白名单内的候选不参与匹配，避免选择器绕过授权；
	// 全部被过滤时点名授权不足，不报 NO_MATCH。
	var authorized []deviceRow
	for _, dev := range candidates {
		allowed := true
		for _, want := range wants {
			ok, err := g.hasResourceGrant(id.tokenID, dev.Name, want)
			if err != nil {
				g.mu.Unlock()
				writeErr(w, err)
				return
			}
			if !ok {
				allowed = false
				break
			}
		}
		if allowed {
			authorized = append(authorized, dev)
		}
	}
	if len(authorized) == 0 {
		g.mu.Unlock()
		writeErr(w, proto.NewError(proto.UNAUTHORIZED, "no matching device in token whitelist"))
		return
	}
	holdings, err := g.loadHoldings()
	if err != nil {
		g.mu.Unlock()
		writeErr(w, err)
		return
	}
	states, err := g.loadResourceStates()
	if err != nil {
		g.mu.Unlock()
		writeErr(w, err)
		return
	}
	// 按名字序找第一台可立即授予的设备；一次申请只限一台，跨设备申请多个租约。
	var busyDevs []deviceRow
	var frozen []string
	var busyReason, unavailable error
	for _, dev := range authorized {
		allDecl := true
		for _, resource := range wants {
			if !g.resourceDeclaredLocked(dev.Name, resource) {
				allDecl = false
				break
			}
		}
		if allDecl && dev.Status != proto.DeviceDisabled {
			frozen = append(frozen, dev.Name)
		}
		var grantErr error
		for _, resource := range wants {
			if err := g.grantAllowsResource(&dev, resource); err != nil {
				grantErr = err
				break
			}
		}
		if grantErr != nil {
			// 授予谓词拒绝（资源未由节点提供或设备状态不可用）：立即返回
			// DEVICE_UNAVAILABLE，不进入队列。
			if unavailable == nil {
				unavailable = grantErr
			}
			continue
		}
		checkErr := lease.CheckAcquire(dev.Name, wants, holdings, states)
		fairBlocked := lease.FairnessBlocked(wants, g.queuedWantsLocked(dev.Name))
		if checkErr == nil && !fairBlocked {
			lid, err := proto.NewID("l_")
			if err != nil {
				g.mu.Unlock()
				writeErr(w, err)
				return
			}
			l := lease.Acquire(now, lid, dev.Name, id.tokenID, wants, time.Duration(req.TTLSeconds)*time.Second)
			l.HolderKeyHash = secretHash
			l.HolderLabel = req.Holder
			if err := g.insertLease(l); err != nil {
				g.mu.Unlock()
				writeErr(w, err)
				return
			}
			sess := g.conns[l.Device]
			g.mu.Unlock()
			if sess != nil {
				g.pushLeaseTo(sess, l, "grant")
			}
			respondLeaseGranted(w, l, secret)
			return
		}
		// 记住每类失败的第一台，全部失败时按类报错（BUSY 保留具体原因）。
		if busyReason == nil {
			if fairBlocked {
				busyReason = proto.NewError(proto.BUSY, "desktop request queued ahead")
			} else if proto.Is(checkErr, proto.BUSY) {
				busyReason = checkErr
			}
		}
		if checkErr == nil || proto.Is(checkErr, proto.BUSY) {
			busyDevs = append(busyDevs, dev)
			continue
		}
		if unavailable == nil {
			unavailable = checkErr
		}
	}
	if len(busyDevs) == 0 {
		// 全部匹配设备不可用（offline 或资源 quarantined 等）。
		g.mu.Unlock()
		writeErr(w, unavailable)
		return
	}
	// 不能立即授予。防死锁：已持有租约的令牌不排队，只能立即成功或失败。
	hasActive, err := g.hasActiveLease(id.tokenID)
	if err != nil {
		g.mu.Unlock()
		writeErr(w, err)
		return
	}
	queueable := wait > 0 && !hasActive
	if !queueable {
		g.mu.Unlock()
		writeErr(w, busyReason)
		return
	}
	// 一个请求一个条目：候选在入队时按选择器+授权+已上报资源冻结。
	entry := &queueEntry{
		devices:       frozen,
		device:        busyDevs[0].Name,
		tokenID:       id.tokenID,
		wants:         wants,
		ttl:           lease.ClampTTL(time.Duration(req.TTLSeconds) * time.Second),
		deadline:      now.Add(wait),
		ch:            make(chan queueResult, 1),
		holderLabel:   req.Holder,
		holderKeyHash: secretHash,
		holderSecret:  secret,
	}
	g.enqueueLocked(entry)
	proto.Log("-", "-", req.Device, fmt.Sprintf("lease queued wait_seconds=%d queue_len=%d", waitSeconds, len(g.queue)))
	granted, err := g.pumpLocked(now, req.Device)
	if err != nil {
		g.mu.Unlock()
		writeErr(w, err)
		return
	}
	type leasePush struct {
		sess *wsSession
		l    *lease.Lease
	}
	var pushes []leasePush
	for _, gl := range granted {
		pushes = append(pushes, leasePush{sess: g.conns[gl.Device], l: gl})
	}
	g.mu.Unlock()
	for _, p := range pushes {
		if p.sess != nil {
			g.pushLeaseTo(p.sess, p.l, "grant")
		}
	}
	waitForQueue(g, w, r, entry, wait)
}

func waitForQueue(g *Gateway, w http.ResponseWriter, r *http.Request, entry *queueEntry, wait time.Duration) {
	timer := time.NewTimer(wait)
	defer timer.Stop()
	respond := func(res queueResult) {
		if res.err != nil {
			writeErr(w, res.err)
			return
		}
		respondLeaseGranted(w, res.l, entry.holderSecret)
	}
	select {
	case res := <-entry.ch:
		respond(res)
	case <-r.Context().Done():
		// 连接断开立即出队，不再应答。
		g.mu.Lock()
		g.dequeueLocked(entry)
		g.mu.Unlock()
	case <-timer.C:
		g.mu.Lock()
		removed := g.dequeueLocked(entry)
		g.mu.Unlock()
		if removed {
			writeErr(w, proto.NewError(proto.BUSY, "queue timeout"))
			return
		}
		// 已在超时与出队之间被授予。
		respond(<-entry.ch)
	}
}

type renewRequest struct {
	LeaseID    string `json:"lease_id"`
	TTLSeconds int64  `json:"ttl_seconds"`
}

func handleLeaseRenew(g *Gateway, id *identity, w http.ResponseWriter, r *http.Request) {
	var req renewRequest
	if err := readJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	g.mu.Lock()
	l, err := g.holderLease(req.LeaseID, id)
	if err != nil {
		g.mu.Unlock()
		writeErr(w, err)
		return
	}
	now := g.clock.Now().UTC()
	out, err := lease.Renew(now, l, time.Duration(req.TTLSeconds)*time.Second)
	if err != nil {
		if proto.Is(err, proto.LEASE_EXPIRED) {
			g.markExpiredLocked(now, l)
		}
		g.mu.Unlock()
		writeErr(w, err)
		return
	}
	dev, err := g.getDevice(l.Device)
	if err != nil {
		g.mu.Unlock()
		writeErr(w, err)
		return
	}
	allowsResources := true
	for _, resource := range lease.ActiveResources(l) {
		if !g.deviceAllowsResource(dev, resource) {
			allowsResources = false
			break
		}
	}
	if !allowsResources {
		g.mu.Unlock()
		writeErr(w, proto.NewError(proto.DEVICE_UNAVAILABLE, "device "+l.Device+" is "+dev.Status))
		return
	}
	if err := g.updateLeaseTimes(out); err != nil {
		g.mu.Unlock()
		writeErr(w, err)
		return
	}
	sess := g.conns[l.Device]
	g.mu.Unlock()
	if sess != nil {
		g.pushLeaseTo(sess, out, "grant")
	}
	writeJSON(w, http.StatusOK, leaseJSON(out))
}

type extendRequest struct {
	LeaseID      string   `json:"lease_id"`
	AddResources []string `json:"add_resources"`
	TTLSeconds   int64    `json:"ttl_seconds"`
}

func handleLeaseExtend(g *Gateway, id *identity, w http.ResponseWriter, r *http.Request) {
	var req extendRequest
	if err := readJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	g.mu.Lock()
	l, err := g.holderLease(req.LeaseID, id)
	if err != nil {
		g.mu.Unlock()
		writeErr(w, err)
		return
	}
	now := g.clock.Now().UTC()
	active := make(map[string]bool)
	for _, name := range lease.ActiveResources(l) {
		active[name] = true
	}
	seen := make(map[string]bool)
	var adds []string
	for _, a := range req.AddResources {
		if err := lease.ValidateResource(a); err != nil {
			g.mu.Unlock()
			writeErr(w, err)
			return
		}
		if active[a] {
			g.mu.Unlock()
			writeErr(w, proto.NewError(proto.BAD_REQUEST, "resource "+a+" already in lease"))
			return
		}
		if seen[a] {
			g.mu.Unlock()
			writeErr(w, proto.NewError(proto.BAD_REQUEST, "duplicate resource "+a))
			return
		}
		seen[a] = true
		adds = append(adds, a)
	}
	if len(adds) == 0 && req.TTLSeconds <= 0 {
		g.mu.Unlock()
		writeErr(w, proto.NewError(proto.BAD_REQUEST, "add_resources or ttl_seconds required"))
		return
	}
	out, err := lease.Renew(now, l, time.Duration(req.TTLSeconds)*time.Second)
	if err != nil {
		if proto.Is(err, proto.LEASE_EXPIRED) {
			g.markExpiredLocked(now, l)
		}
		g.mu.Unlock()
		writeErr(w, err)
		return
	}
	dev, err := g.getDevice(l.Device)
	if err != nil {
		g.mu.Unlock()
		writeErr(w, err)
		return
	}
	var grantErr error
	for _, resource := range append(lease.ActiveResources(l), adds...) {
		if err := g.grantAllowsResource(dev, resource); err != nil {
			grantErr = err
			break
		}
	}
	if grantErr != nil {
		g.mu.Unlock()
		writeErr(w, grantErr)
		return
	}
	if len(adds) > 0 {
		// 追加资源不排队，只能立即成功或失败；本租约自身不算占用。
		holdings, err := g.loadHoldings()
		if err != nil {
			g.mu.Unlock()
			writeErr(w, err)
			return
		}
		var others []lease.Holding
		for _, h := range holdings {
			if h.LeaseID != l.ID {
				others = append(others, h)
			}
		}
		states, err := g.loadResourceStates()
		if err != nil {
			g.mu.Unlock()
			writeErr(w, err)
			return
		}
		if err := lease.CheckAcquire(l.Device, adds, others, states); err != nil {
			g.mu.Unlock()
			writeErr(w, err)
			return
		}
		if err := g.extendLease(out, adds); err != nil {
			g.mu.Unlock()
			writeErr(w, err)
			return
		}
		for _, a := range adds {
			out.Resources = append(out.Resources, lease.ResourceHeld{Name: a})
		}
	} else if err := g.updateLeaseTimes(out); err != nil {
		g.mu.Unlock()
		writeErr(w, err)
		return
	}
	sess := g.conns[l.Device]
	g.mu.Unlock()
	if sess != nil {
		g.pushLeaseTo(sess, out, "grant")
	}
	writeJSON(w, http.StatusOK, leaseJSON(out))
}

type releaseRequest struct {
	LeaseID  string `json:"lease_id"`
	Resource string `json:"resource"`
}

func handleLeaseRelease(g *Gateway, id *identity, w http.ResponseWriter, r *http.Request) {
	var req releaseRequest
	if err := readJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	g.mu.Lock()
	l, err := g.holderLease(req.LeaseID, id)
	if err != nil {
		g.mu.Unlock()
		writeErr(w, err)
		return
	}
	now := g.clock.Now().UTC()
	if l.ReleasedAt != nil || l.ReclaimPendingAt != nil {
		// 幂等：已结束的租约原样返回。
		g.mu.Unlock()
		writeJSON(w, http.StatusOK, leaseJSON(l))
		return
	}
	dev, err := g.getDevice(l.Device)
	if err != nil {
		g.mu.Unlock()
		writeErr(w, err)
		return
	}
	if req.Resource != "" && !g.deviceAllowsResource(dev, req.Resource) {
		// 目标资源不可用时无法确认资源侧清理点；持有者可等设备恢复，
		// 或整租归还并标记待回收。
		g.mu.Unlock()
		writeErr(w, proto.NewError(proto.DEVICE_UNAVAILABLE, "partial release requires available resource"))
		return
	}
	releaseAllowed := true
	for _, resource := range lease.ActiveResources(l) {
		if !g.deviceAllowsResource(dev, resource) {
			releaseAllowed = false
			break
		}
	}
	pushOp := ""
	var reclaimResources []string
	var out *lease.Lease
	if req.Resource != "" {
		out, _, err = lease.ReleaseResource(now, l, req.Resource)
		if err != nil {
			g.mu.Unlock()
			writeErr(w, err)
			return
		}
		if err := g.saveResourceReleased(l.ID, req.Resource, now); err != nil {
			g.mu.Unlock()
			writeErr(w, err)
			return
		}
		pushOp = "grant"
		// 部分归还：被归还资源走资源级回收（部分归还不删租约目录）。
		reclaimResources = []string{req.Resource}
	} else if releaseAllowed {
		out = lease.Release(now, l)
		if err := g.saveReleased(out); err != nil {
			g.mu.Unlock()
			writeErr(w, err)
			return
		}
		// 归也走同一回收序列：标记待回收，节点完成序列后恢复资源。
		out = lease.MarkReclaimPending(now, out, proto.ReclaimRelease)
		if err := g.updateReclaim(out); err != nil {
			g.mu.Unlock()
			writeErr(w, err)
			return
		}
		pushOp = "release"
	} else {
		// 离线归还：立即成功并标记待回收，互斥延续到清理完成；
		// 节点重连时由 hello 补发回收。
		out = lease.MarkReclaimPending(now, l, lease.ReclaimOffline)
		if err := g.updateReclaim(out); err != nil {
			g.mu.Unlock()
			writeErr(w, err)
			return
		}
		pushOp = "release"
	}
	// 归还不再立即驱动队列：资源置 draining，清理完成前互斥继续有效；
	// 回收结果应用（applyReclaimResult）后资源恢复可用时才 pump。
	type leasePush struct {
		sess *wsSession
		l    *lease.Lease
		op   string
	}
	pushes := []leasePush{{sess: g.conns[l.Device], l: out, op: pushOp}}
	g.mu.Unlock()
	for _, p := range pushes {
		if p.sess != nil {
			g.pushLeaseTo(p.sess, p.l, p.op)
		}
	}
	if len(reclaimResources) > 0 {
		g.startReclaim(out, proto.ReclaimRelease, reclaimResources)
	} else if pushOp == "release" && releaseAllowed {
		g.startReclaim(out, proto.ReclaimRelease, nil)
	}
	writeJSON(w, http.StatusOK, leaseJSON(out))
}

// handleLeaseGet 查询单个租约：agent 必须出示句柄；管理员仍用裸租约号。
func handleLeaseGet(g *Gateway, id *identity, w http.ResponseWriter, r *http.Request) {
	var l *lease.Lease
	var err error
	if id.kind == proto.KindAdmin {
		l, err = g.getLease(r.PathValue("id"))
	} else {
		l, err = g.holderLease(r.PathValue("id"), id)
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, leaseJSON(l))
}
