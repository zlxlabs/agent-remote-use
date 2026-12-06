package gateway

import (
	"fmt"
	"net/http"
	"slices"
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
	LeaseID       string   `json:"lease_id"`
	HolderKeyHash string   `json:"holder_key_hash"`
	Device        string   `json:"device"`
	Platform      string   `json:"platform"`
	Tags          []string `json:"tags"`
	Resource      string   `json:"resource"`
	Resources     []string `json:"resources"`
	TTLSeconds    int64    `json:"ttl_seconds"`
	WaitSeconds   int64    `json:"wait_seconds"`
	Holder        string   `json:"holder"`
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

// respondLeaseGranted 已删（#494）：网关不再在 acquire 响应里返回句柄，
// 客户端在发请求前已持有前置生成的 <lease_id>.<secret>。

// markExpiredLocked 把到期租约标记为待回收（幂等）。仅供调用路径
// （call.go，卡 #449 S1 边界外）在命中过期时持久化回收意图；renew/extend
// 已改为只拒绝（A3），持久化后的派发由清扫对账 reconcilePendingReclaims
// 每拍推进（A8），不再是断链的半套状态。
func (g *Gateway) markExpiredLocked(now time.Time, l *lease.Lease) {
	if m, changed := lease.MarkExpired(now, l); changed {
		if err := g.updateReclaim(m); err != nil {
			proto.Log("-", l.ID, l.Device, "mark expired: "+err.Error())
		}
	}
}

func handleLeaseAcquire(g *Gateway, id *identity, w http.ResponseWriter, r *http.Request) {
	var req acquireRequest
	if err := readJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	// #494 客户端前置生成句柄：lease_id 与 holder_key_hash（secret 的哈希）
	// 必填且形状合法，缺失或非法一律 BAD_REQUEST；网关不生成 secret。
	if !proto.ValidLeaseID(req.LeaseID) {
		writeErr(w, proto.NewError(proto.BAD_REQUEST, "lease_id required, l_ followed by 32 lowercase hex"))
		return
	}
	if !proto.ValidSecretHash(req.HolderKeyHash) {
		writeErr(w, proto.NewError(proto.BAD_REQUEST, "holder_key_hash required, 64 lowercase hex"))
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
	wants := acquireWants(&req)
	if len(wants) == 0 {
		writeErr(w, proto.NewError(proto.BAD_REQUEST, "at least one resource required"))
		return
	}
	// #313 解除 exec 强绑桌面：单独 exec（或与 fs/浏览器同租）可批、可调用，
	// 不再要求同租持有桌面资源；#236 的申请入口拒绝随之移除。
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
	// lease_id 唯一（#494）：库中已存在或已在排队中一律 CONFLICT，fail fast。
	if _, err := g.getLease(req.LeaseID); err == nil {
		g.mu.Unlock()
		writeErr(w, proto.NewError(proto.CONFLICT, "lease_id "+req.LeaseID+" already exists"))
		return
	} else if !proto.Is(err, proto.NOT_FOUND) {
		g.mu.Unlock()
		writeErr(w, err)
		return
	}
	for _, q := range g.queue {
		if q.leaseID == req.LeaseID {
			g.mu.Unlock()
			writeErr(w, proto.NewError(proto.CONFLICT, "lease_id already queued"))
			return
		}
	}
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
	var denied error
candidate:
	for _, dev := range candidates {
		for _, want := range wants {
			if err := requireLeaseResourceGrant(g.db, id.tokenID, dev.Name, want); err != nil {
				if proto.Is(err, proto.UNAUTHORIZED) {
					denied = err
					continue candidate
				}
				g.mu.Unlock()
				writeErr(w, err)
				return
			}
		}
		authorized = append(authorized, dev)
	}
	if len(authorized) == 0 {
		g.mu.Unlock()
		writeErr(w, denied)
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
	request := &queueEntry{wants: wants}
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
		fairBlocked := g.queueBlocksDeviceLocked(request, dev.Name) || lease.FairnessBlocked(wants, g.queuedWantsLocked(dev.Name))
		if checkErr == nil && !fairBlocked {
			// 租约号用客户端前置生成的 lease_id（#494），不再服务端生成。
			l := lease.Acquire(now, req.LeaseID, dev.Name, id.tokenID, wants, time.Duration(req.TTLSeconds)*time.Second)
			l.HolderKeyHash = req.HolderKeyHash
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
			// 响应不含句柄：客户端发请求前已持有前置句柄（#494）。
			writeJSON(w, http.StatusOK, leaseJSON(l))
			return
		}
		// 记住每类失败的第一台，全部失败时按类报错（BUSY 保留具体原因）。
		if busyReason == nil {
			if fairBlocked {
				busyReason = proto.NewError(proto.BUSY, "queued request ahead")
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
		// #494：同令牌自锁提示只看冲突租约的 HolderTokenID（= 请求方
		// tokenID），不看 holder 展示标签——标签可同名，令牌才是身份。
		if proto.Is(busyReason, proto.BUSY) && busySameToken(holdings, wants, id.tokenID) {
			busyReason = proto.NewError(proto.BUSY, busyReason.Error()+
				"; a blocking lease appears to be held by your own agent token - use your saved handle to GET or release it (aru lease get --lease <lease_id>.<secret>)")
		}
		g.mu.Unlock()
		writeErr(w, busyReason)
		return
	}
	// 一个请求一个条目：候选在入队时按选择器+授权+已上报资源冻结。
	entry := &queueEntry{
		leaseID:       req.LeaseID,
		devices:       frozen,
		device:        busyDevs[0].Name,
		tokenID:       id.tokenID,
		wants:         wants,
		ttl:           lease.ClampTTL(time.Duration(req.TTLSeconds) * time.Second),
		deadline:      now.Add(wait),
		ch:            make(chan queueResult, 1),
		holderLabel:   req.Holder,
		holderKeyHash: req.HolderKeyHash,
	}
	g.enqueueLocked(entry)
	proto.Log("-", "-", req.Device, fmt.Sprintf("lease queued wait_seconds=%d queue_len=%d", waitSeconds, len(g.queue)))
	granted, err := g.pumpLocked(now, req.Device)
	if err != nil {
		g.mu.Unlock()
		writeErr(w, err)
		return
	}
	g.mu.Unlock()
	g.pushLeaseGrants(granted)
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
		// 响应不含句柄：句柄由客户端前置生成（#494）。
		writeJSON(w, http.StatusOK, leaseJSON(res.l))
	}
	select {
	case res := <-entry.ch:
		respond(res)
	case <-r.Context().Done():
		// 连接断开立即出队。#494：dequeueLocked 返回 false 说明租约已在
		// 断开与出队之间被授予（pumpLocked 先出队再投递），必须排空
		// entry.ch 并留一条可 grep 日志——调用方手里有前置句柄，租约
		// 不能静默变孤儿。
		g.mu.Lock()
		removed := g.dequeueLocked(entry)
		g.mu.Unlock()
		if !removed {
			if res := <-entry.ch; res.l != nil {
				proto.Log("-", res.l.ID, res.l.Device, "lease granted before client disconnect")
			}
		}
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
	// 到期窗命中只拒绝（#449 A3）：不在这里写 reclaim_pending_at——半套迁移
	// 无人派发会留孤儿；转态与派发统一由清扫入口按到期条件推进。
	out, err := lease.Renew(now, l, time.Duration(req.TTLSeconds)*time.Second)
	if err != nil {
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
		// 同 renew：过期只拒绝，转态交给清扫（#449 A3）。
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
		// 自身仍可用的资源可共租；自己已放手但仍占用的资源不能绕过互斥。
		var pending lease.Holding
		pending.LeaseID, pending.Device = l.ID, l.Device
		for _, r := range l.Resources {
			if reclaimPendingResource(r) {
				pending.Resources = append(pending.Resources, r.Name)
			}
		}
		others = append(others, pending)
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
			if i := slices.IndexFunc(out.Resources, func(r lease.ResourceHeld) bool { return r.Name == a }); i >= 0 {
				// 原位替换已释放的同名行（#449 A2）：内存模型一行一资源，
				// 重复 append 会让按名匹配的消费方看到两行。
				out.Resources[i] = lease.ResourceHeld{Name: a}
				continue
			}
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
	if req.Resource != "" && !g.deviceAllowsResource(dev, req.Resource) &&
		!slices.ContainsFunc(l.Resources, func(held lease.ResourceHeld) bool {
			return held.Name == req.Resource && held.HolderReleasedAt != nil
		}) {
		// 第一次归还需要设备可用；已放手的资源不再走此门槛，可显式推进待回收。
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
	var out *lease.Lease
	pushOp := "release"
	if req.Resource != "" {
		out, err = g.relinquishResource(now, l, req.Resource, proto.ReclaimRelease)
		if out != nil && out.ReleasedAt == nil {
			pushOp = "grant"
		}
	} else {
		reason := proto.ReclaimRelease
		if !releaseAllowed {
			reason = lease.ReclaimOffline
		}
		out = lease.MarkReclaimPending(now, l, reason)
		err = g.updateReclaim(out)
	}
	if err != nil {
		g.mu.Unlock()
		writeErr(w, err)
		return
	}
	// 放手事务已提交，但资源仍占用。节点推送阻塞也不会开授予窗口。
	sess := g.conns[l.Device]
	g.mu.Unlock()
	if sess != nil {
		g.pushLeaseTo(sess, out, pushOp)
	}
	if req.Resource != "" || releaseAllowed {
		if err := g.startReclaim(l.Device, l.ID); err != nil {
			writeErr(w, err)
			return
		}
	}
	writeJSON(w, http.StatusOK, leaseJSON(out))
}

// busySameToken 判定 BUSY 冲突是否来自请求方同令牌持有的租约：只看
// Holding.Holder（即库里的 holder_token_id），不看 holder 展示标签（#494）。
func busySameToken(holdings []lease.Holding, wants []string, tokenID string) bool {
	for _, h := range holdings {
		if h.Holder != tokenID {
			continue
		}
		for _, hr := range h.Resources {
			for _, w := range wants {
				if lease.Conflicts(w, hr) {
					return true
				}
			}
		}
	}
	return false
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
