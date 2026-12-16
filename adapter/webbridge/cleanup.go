package webbridge

import (
	"context"
	"encoding/json"
	"errors"
	"sort"
	"strconv"
	"strings"

	"github.com/zlxlabs/agent-remote-use/proto"
)

// closeSessionModeField 是 close_session 的显式关闭模式参数：不带 mode 时
// 上游扩展把聚焦窗口的活跃标签页 ungroup 后放入 releasedTabIds 放过而不
// 关闭，回收后标签页残留（kimi-webbridge v2.0.39 + 扩展 2.0.37 实测，#481）。
const closeSessionModeField = "mode"

// sessionTrack 按 session（leaseID:slotName）记录上游会话连续性与本租约
// 打开的标签页：firstWorkID 写一次、workIdChanged 单调 false→true、
// createdTabs 只增（不变式轴表）。记录只在回收清理证明通过或管理员
// ClearSession 成功后删除；LeaseReleased 不清除——扩展重载清空
// chrome.storage.session 后租约内归还，必须在回收时暴露为隔离。
type sessionTrack struct {
	firstWorkID   string
	workIdChanged bool
	createdTabs   map[int]bool
}

// closeSessionProof 是 close_session 响应 data 的形状（kimi-webbridge
// v2.0.39 实测）；ClosedTabIds/MissingTabIds 用指针区分「字段缺失（旧版
// 守护进程不支持标签页对账）」与「字段存在但为空数组（支持且无对账项）」。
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

// accountTabs 汇总被 close_session 确认已关闭或确认已不存在的标签页。
func (p closeSessionProof) accountTabs() map[int]bool {
	accounted := make(map[int]bool)
	if p.ClosedTabIds != nil {
		for _, id := range *p.ClosedTabIds {
			accounted[id] = true
		}
	}
	if p.MissingTabIds != nil {
		for _, id := range *p.MissingTabIds {
			accounted[id] = true
		}
	}
	return accounted
}

// formatTabIDs 把未对账标签页格式化为错误串里的稳定片段（残留可见性）。
func formatTabIDs(ids []int) string {
	parts := make([]string, len(ids))
	for i, id := range ids {
		parts[i] = strconv.Itoa(id)
	}
	return "[" + strings.Join(parts, ",") + "]"
}

// sortedTabIDs 把标签页集合排序列出（错误串确定性）。
func sortedTabIDs(set map[int]bool) []int {
	ids := make([]int, 0, len(set))
	for id := range set {
		ids = append(ids, id)
	}
	sort.Ints(ids)
	return ids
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
	return a.cleanupOwnedSession(ctx, leaseID, profile)
}

func (a *Adapter) cleanupOwnedSession(ctx context.Context, leaseID, slotName string) error {
	session := leaseID + ":" + slotName
	a.mu.Lock()
	lost := a.lost[session]
	sent, known := a.sent[session]
	a.mu.Unlock()
	if lost {
		return proto.NewError(proto.TOOL_UNAVAILABLE, "WebBridge session lost with daemon")
	}
	if known && !sent && errors.Is(a.probeExtension(), errExtensionDisconnected) {
		a.mu.Lock()
		delete(a.sent, session)
		a.mu.Unlock()
		return nil
	}
	params, err := json.Marshal(map[string]string{sessionField: session})
	if err != nil {
		return err
	}
	_, err = a.invokeContext(ctx, "close_session", params)
	return err
}

// trackSessionCall 在非 close_session 调用成功后记录 data.workId 连续性与
// navigate 打开的 data.tabId；字段缺失按旧版守护进程处理，不产生追踪记录。
func (a *Adapter) trackSessionCall(session, tool string, result []byte) {
	var response struct {
		Data struct {
			WorkID string `json:"workId"`
			TabID  int    `json:"tabId"`
		} `json:"data"`
	}
	if err := json.Unmarshal(result, &response); err != nil {
		return
	}
	if response.Data.WorkID == "" && !(tool == "navigate" && response.Data.TabID > 0) {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if response.Data.WorkID == "" && !a.tabLifecycle {
		// 旧版守护进程（无 tab_lifecycle 也无 workId）：navigate 的 tabId
		// 无从对账，不追踪，避免新证明对旧版流量造成假隔离（主审 Finding 1）。
		return
	}
	track := a.tracks[session]
	if track == nil {
		track = &sessionTrack{createdTabs: map[int]bool{}}
		a.tracks[session] = track
	}
	if response.Data.WorkID != "" {
		if track.firstWorkID == "" {
			track.firstWorkID = response.Data.WorkID
		} else if track.firstWorkID != response.Data.WorkID {
			track.workIdChanged = true
		}
	}
	if tool == "navigate" && response.Data.TabID > 0 {
		track.createdTabs[response.Data.TabID] = true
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
// 独有证明，以下任一命中返回 TOOL_UNAVAILABLE 且不删除追踪记录（节点隔离
// 资源，管理员核实后解除）——
//  1. workIdChanged：租约内上游扩展会话被重置（扩展重载清空 session 存储），
//     即使本次响应本身正常也不放行；
//  2. 已追踪到本租约打开的标签页时（createdTabs 非空）无条件对账：响应
//     缺失对账字段（closedTabIds/missingTabIds 丢失或 null）或存在未落入
//     closedTabIds ∪ missingTabIds 的 tabId，均不放行（覆盖「字段丢失
//     静默放行」「扩展重载后未再发业务调用直接归还」与「同 profile 多槽位
//     静默失忆」）。
//
// 全部通过才在同一 a.mu 临界区内删除该 session 的追踪记录与会话登记。
// agent 手动 Invoke("close_session") 走同一条路径，证明未过同样不得抹记录。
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
	if track != nil && len(track.createdTabs) > 0 {
		if proof.ClosedTabIds == nil && proof.MissingTabIds == nil {
			// 已追踪到本租约打开的标签页，但响应缺失对账字段（字段丢失或
			// null）：无法证明已关闭，不放行。
			return proto.NewError(proto.TOOL_UNAVAILABLE,
				"upstream_tabs_unclosed: close_session response lacks tab reconciliation while this lease opened tabs "+formatTabIDs(sortedTabIDs(track.createdTabs))+"; inspect and close leftover tabs, then use admin clear")
		}
		accounted := proof.accountTabs()
		var unaccounted []int
		for id := range track.createdTabs {
			if !accounted[id] {
				unaccounted = append(unaccounted, id)
			}
		}
		if len(unaccounted) > 0 {
			sort.Ints(unaccounted)
			return proto.NewError(proto.TOOL_UNAVAILABLE,
				"upstream_session_reset: upstream no longer tracks lease-opened tabs "+formatTabIDs(unaccounted)+"; inspect and close leftover tabs, then use admin clear")
		}
	}
	delete(a.tracks, session)
	delete(a.sessions, session)
	delete(a.lost, session)
	delete(a.sent, session)
	return nil
}

// ClearSession is called only after an administrator explicitly clears a quarantined
// resource. A session lost with the daemon, or left unverified by a failed reclaim
// proof (#481), is not cleared by health alone: close_session is re-issued to the
// daemon and only a clean result of THIS call removes the session records
// (重新探活成功不算回收完成). The reclaim-time proof (workId continuity and
// created-tab reconciliation) is waived here on purpose: the administrator has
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
	if err := a.Start(); err != nil {
		return err
	}
	if err := a.probeExtension(); errors.Is(err, errExtensionDisconnected) {
		a.mu.Lock()
		delete(a.lost, session)
		delete(a.sessions, session)
		delete(a.tracks, session)
		delete(a.sent, session)
		a.mu.Unlock()
		return nil
	} else if err != nil {
		return err
	}
	a.mu.Lock()
	lost := a.lost[session]
	_, tracked := a.tracks[session]
	a.mu.Unlock()
	if !lost && !tracked {
		return a.cleanupOwnedSession(context.Background(), leaseID, slotName)
	}
	if err := a.Health(); err != nil {
		return err
	}
	args := map[string]json.RawMessage{}
	if a.tabLifecycleSupported() {
		args[closeSessionModeField] = json.RawMessage(`"explicit"`)
	}
	// lost 会话不能走 Invoke（它对 lost 会话直接拒绝）；重置/未验证会话不走
	// 回收期独有证明（workIdChanged/createdTabs 对账由管理员人工核实替代），
	// 但基础证明（data 完整、success 确认、无未关闭标签页信号）由共享
	// parseCloseSessionProof 承担，只按本次 close_session 自身结果放行。
	result, err := a.postCommand(context.Background(), "close_session", args, session)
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
