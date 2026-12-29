package webbridge

import (
	"context"
	"encoding/json"

	"github.com/zlxlabs/agent-remote-use/proto"
)

// closeSessionModeField 是 close_session 的显式关闭模式参数：不带 mode 时
// 上游扩展把聚焦窗口的活跃标签页 ungroup 后放入 releasedTabIds 放过而不
// 关闭，回收后标签页残留（kimi-webbridge v2.0.39 + 扩展 2.0.37 实测，#481）。
const closeSessionModeField = "mode"

// sessionTrack 按 session（leaseID:slotName）记录上游会话连续性。记录只在
// 回收清理证明通过或管理员 ClearSession 成功后删除；LeaseReleased 不清除——
// 扩展重载清空 chrome.storage.session 后租约内归还，必须在回收时暴露为隔离。
type sessionTrack struct {
	firstWorkID   string
	workIdChanged bool
}

// closeSessionProof 是 close_session 响应 data 的形状（kimi-webbridge
// v2.0.39 实测）。
type closeSessionProof struct {
	Success         *bool             `json:"success"`
	Stale           bool              `json:"stale"`
	ClosedTabIds    *[]int            `json:"closedTabIds"`
	MissingTabIds   *[]int            `json:"missingTabIds"`
	ReleasedTabIds  []int             `json:"releasedTabIds"`
	HandoffTabIds   []int             `json:"handoffTabIds"`
	FailedTabs      []json.RawMessage `json:"failedTabs"`
	RemainingTabIds []int             `json:"remainingTabIds"`
}

// CleanupSession 实现节点回收序列的会话清理：委托给 CleanupSessionContext
// 并自带不设截止；回收路径应直接调 CleanupSessionContext 把回收截止带到
// close_session 的 HTTP 请求上（#465）。
func (a *Adapter) CleanupSession(leaseID, resource string) error {
	return a.CleanupSessionContext(context.Background(), leaseID, resource)
}

// CleanupSessionContext 在 ctx 截止内对守护进程发一次 close_session 并评估
// 回收清理证明（#481）：上游会话重置（workId 变化、stale）或本租约打开的
// 标签页未被确认关闭/消失时返回 TOOL_UNAVAILABLE，节点据此把资源置为
// quarantined；只有证明通过才算清理成功。
func (a *Adapter) CleanupSessionContext(ctx context.Context, leaseID, resource string) error {
	profile, ok := ProfileFromResource(resource)
	if !ok || profile != a.cfg.Profile.Name {
		return proto.NewError(proto.BAD_REQUEST, "WebBridge cleanup resource does not match profile")
	}
	return a.cleanupOwnedSession(ctx, leaseID, profile, true)
}

// CleanupLeavesOnlyTabs reports an explicit offline probe for a known sent
// session. The node must also prove its calls and cleanup workers have returned.
func CleanupLeavesOnlyTabs(err error) bool { return err == errExtensionDisconnected }

func (a *Adapter) cleanupError(session string, err error) error {
	if err == errExtensionDisconnected {
		a.mu.Lock()
		sent := a.sent[session] == sentCommand
		a.mu.Unlock()
		if !sent {
			return proto.NewError(proto.TOOL_UNAVAILABLE, errExtensionDisconnected.Message)
		}
	}
	return err
}

func (a *Adapter) cleanupOwnedSession(ctx context.Context, leaseID, slotName string, allowUnsent bool) error {
	session := leaseID + ":" + slotName
	a.mu.Lock()
	reclaimed := a.sent[session] == reclaimedUnsent
	lost := a.lost[session]
	a.mu.Unlock()
	if reclaimed {
		return nil
	}
	if lost {
		return proto.NewError(proto.TOOL_UNAVAILABLE, "WebBridge session lost with daemon")
	}
	if allowUnsent {
		done, err := a.cleanupUnsentOffline(ctx, session)
		if err != nil || done {
			return err
		}
	}
	params, err := json.Marshal(map[string]string{sessionField: session})
	if err != nil {
		return err
	}
	a.mu.Lock()
	track := a.tracks[session]
	checkWorkID := track != nil && track.firstWorkID != "" && !track.workIdChanged
	a.mu.Unlock()
	if checkWorkID {
		result, err := a.invokeContext(ctx, "list_tabs", params)
		if err != nil {
			return a.cleanupError(session, err)
		}
		var response struct {
			Data struct {
				WorkID string `json:"workId"`
			} `json:"data"`
		}
		if err := json.Unmarshal(result, &response); err != nil || response.Data.WorkID == "" {
			return proto.NewError(proto.TOOL_UNAVAILABLE,
				"upstream_session_reset: list_tabs before close_session omitted workId; inspect for leftover tabs and use admin clear")
		}
	}
	_, err = a.invokeContext(ctx, "close_session", params)
	if err == nil {
		a.mu.Lock()
		delete(a.sent, session)
		a.mu.Unlock()
	}
	return a.cleanupError(session, err)
}

// trackSessionCall 在非 close_session 调用成功后记录 data.workId 连续性；
// 字段缺失按旧版守护进程处理，不产生追踪记录。
func (a *Adapter) trackSessionCall(session, tool string, result []byte) {
	var response struct {
		Data struct {
			WorkID string `json:"workId"`
		} `json:"data"`
	}
	if err := json.Unmarshal(result, &response); err != nil {
		return
	}
	if response.Data.WorkID == "" {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	track := a.tracks[session]
	if track == nil {
		track = &sessionTrack{}
		a.tracks[session] = track
	}
	if track.firstWorkID == "" {
		track.firstWorkID = response.Data.WorkID
	} else if track.firstWorkID != response.Data.WorkID {
		track.workIdChanged = true
	}
}

// parseCloseSessionProof 是 close_session 响应的唯一解析与基础证明入口
// （回收证明与管理员解除共用，消除两处手写分叉）：顶层 ok 已由 postCommand
// 验证，但以下任一情况都返回 TOOL_UNAVAILABLE，调用方不得删除任何追踪/
// 隔离状态——data 无法解码或缺失（缺失/null）；stale（upstream_session_reset）；
// 缺乏正向成功确认（success 缺失或 false，如 data:{} / success:null，
// upstream_tabs_unclosed）；failedTabs/remainingTabIds/releasedTabIds/
// handoffTabIds 任一非空（upstream_tabs_unclosed）。错误串把可 grep 标识
// 前移到首部：网关持久化隔离详情截断至 200 字节。
func parseCloseSessionProof(result []byte) (*closeSessionProof, error) {
	var response struct {
		Data *closeSessionProof `json:"data"`
	}
	if err := json.Unmarshal(result, &response); err != nil {
		return nil, proto.NewError(proto.TOOL_UNAVAILABLE,
			"upstream_tabs_unclosed: close_session response is malformed and cannot be proven clean; inspect for leftover tabs and use admin clear")
	}
	if response.Data == nil {
		return nil, proto.NewError(proto.TOOL_UNAVAILABLE,
			"upstream_tabs_unclosed: close_session response lacks a data payload to prove the cleanup; inspect for leftover tabs and use admin clear")
	}
	proof := response.Data
	if proof.Stale {
		return nil, proto.NewError(proto.TOOL_UNAVAILABLE,
			"upstream_session_reset: close_session reported the upstream session stale; inspect for leftover tabs and use admin clear")
	}
	if proof.Success == nil || !*proof.Success {
		return nil, proto.NewError(proto.TOOL_UNAVAILABLE,
			"upstream_tabs_unclosed: close_session did not confirm success (success missing or false); inspect and close leftover tabs, then use admin clear")
	}
	if len(proof.FailedTabs) > 0 || len(proof.RemainingTabIds) > 0 || len(proof.ReleasedTabIds) > 0 || len(proof.HandoffTabIds) > 0 {
		return nil, proto.NewError(proto.TOOL_UNAVAILABLE,
			"upstream_tabs_unclosed: close_session left tabs failed, remaining, released or handed off; inspect and close leftover tabs, then use admin clear")
	}
	return proof, nil
}

// settleCloseSession 在 close_session 响应顶层 ok 之后评估回收清理证明
// （#481）：基础证明由 parseCloseSessionProof 承担；在此之上仅叠加回收期
// 独有的 workIdChanged 证明。命中时返回 TOOL_UNAVAILABLE 且不删除追踪记录
// （节点隔离资源，管理员核实后解除）。全部通过才在同一 a.mu 临界区内删除
// 该 session 的追踪记录与会话登记。agent 手动 Invoke("close_session") 走同一
// 条路径，证明未过同样不得抹记录。
func (a *Adapter) settleCloseSession(session string, result []byte) error {
	proof, err := parseCloseSessionProof(result)
	if err != nil {
		return err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	track := a.tracks[session]
	if track != nil && track.workIdChanged {
		return proto.NewError(proto.TOOL_UNAVAILABLE,
			"upstream_session_reset: the upstream extension session was reset during the lease (extension reload wipes its session storage); inspect for leftover tabs and use admin clear")
	}
	if track != nil && proof.ClosedTabIds == nil && proof.MissingTabIds == nil {
		return proto.NewError(proto.TOOL_UNAVAILABLE,
			"upstream_tabs_unclosed: close_session response lacks tab reconciliation fields; inspect and close leftover tabs, then use admin clear")
	}
	delete(a.tracks, session)
	delete(a.sessions, session)
	delete(a.lost, session)
	return nil
}

// ClearSession is called only after an administrator explicitly clears a quarantined
// resource. A session lost with the daemon, or left unverified by a failed reclaim
// proof (#481), is not cleared by health alone: close_session is re-issued to the
// daemon and only a clean result of THIS call removes the session records
// (重新探活成功不算回收完成). The reclaim-time proof (workId continuity and
// reconciliation checks) is waived here on purpose: the administrator has
// inspected the browser manually, so requiring the amnesic extension to prove
// again would deadlock the resource in quarantine forever.
func (a *Adapter) ClearSession(leaseID, resource string) error {
	profile, ok := ProfileFromResource(resource)
	if !ok || profile != a.cfg.Profile.Name {
		return proto.NewError(proto.BAD_REQUEST, "WebBridge clear resource does not match profile")
	}
	return a.clearOwnedSession(leaseID, profile)
}

func (a *Adapter) clearOwnedSession(leaseID, slotName string) error {
	session := leaseID + ":" + slotName
	a.mu.Lock()
	reclaimed := a.sent[session] == reclaimedUnsent
	a.mu.Unlock()
	if reclaimed {
		return nil
	}
	if err := CheckLoopbackBinding(a.cfg.Profile.Args); err != nil {
		return err
	}
	if err := a.waitClearReady(); err != nil {
		return err
	}
	a.mu.Lock()
	lost := a.lost[session]
	_, tracked := a.tracks[session]
	a.mu.Unlock()
	if !lost && !tracked {
		return a.cleanupOwnedSession(context.Background(), leaseID, slotName, false)
	}
	p, err := a.readyProcess()
	if err != nil {
		return err
	}
	ctx := context.Background()
	tabLifecycle, err := a.probe(ctx, p, true)
	if err != nil {
		if err == errExtensionDisconnected {
			return a.cleanupError(session, err)
		}
		return proto.NewError(proto.TOOL_UNAVAILABLE, err.Error())
	}
	args := map[string]json.RawMessage{}
	if tabLifecycle {
		args[closeSessionModeField] = json.RawMessage(`"explicit"`)
	}
	// lost 会话不能走 Invoke（它对 lost 会话直接拒绝）；重置/未验证会话不走
	// 回收期独有证明（workIdChanged 由管理员人工核实替代），
	// 基础证明由 parseCloseSessionProof 承担，只按本次 close_session 自身结果放行。
	result, err := a.postCommand(ctx, p, "close_session", args, session)
	if err != nil {
		return err
	}
	if _, err := parseCloseSessionProof(result); err != nil {
		return err
	}
	a.mu.Lock()
	delete(a.lost, session)
	delete(a.sessions, session)
	delete(a.tracks, session)
	delete(a.sent, session)
	a.mu.Unlock()
	return nil
}
