package node

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/zlxlabs/agent-remote-use/proto"
)

// inflightCall 是一次已通过租约校验的调用；启动上游（started）与进入回收
// 用 opsMu 互斥：启动前被回收标记的调用不再启动上游，返回 LEASE_EXPIRED。
type inflightCall struct {
	dispatchID string
	leaseID    string
	resource   string
	tool       string
	startedAt  int64
	started    bool
	canceled   bool
	done       chan struct{}
}

// SessionCleaner 由有会话概念的适配器实现（WebBridge 的 close_session；
// 第二个消费者）。回收与 clear 时节点对资源调用一次清理。
type SessionCleaner interface {
	CleanupSession(leaseID, resource string) error
}

// NoSessionCleanup 表示适配器无会话清理步骤；理由是显式安全契约的一部分。
type NoSessionCleanup interface {
	NoSessionCleanupReason() string
}

func validateCleanupContract(resource string, inv Invoker) error {
	if inv == nil {
		return proto.NewError(proto.INTERNAL, "no adapter registered for cleanup of "+resource)
	}
	if cleanerFor(inv) != nil {
		return nil
	}
	if exempt, ok := inv.(NoSessionCleanup); ok && strings.TrimSpace(exempt.NoSessionCleanupReason()) != "" {
		return nil
	}
	return proto.NewError(proto.INTERNAL, "adapter for "+resource+" declares neither SessionCleaner nor non-empty NoSessionCleanup")
}

type SessionClearer interface {
	ClearSession(leaseID, resource string) error
}

func cleanerFor(inv Invoker) SessionCleaner {
	c, _ := inv.(SessionCleaner)
	return c
}

// beginInflight 在锁内复核租约并登记在途调用；与回收互斥。
// 复核内容与 authorizeStage 相同：租约存在、设备匹配、持有资源、倒计时未到点。
func (n *Node) beginInflight(env *callEnv) error {
	n.opsMu.Lock()
	defer n.opsMu.Unlock()
	if n.reclaiming[env.LeaseID] {
		return proto.NewError(proto.LEASE_EXPIRED, "lease is being reclaimed")
	}
	l, ok := n.lookupLease(env.LeaseID)
	if !ok || l.wire.Device != env.Device || !wireHolds(&l.wire, env.Resource) {
		return proto.NewError(proto.LEASE_EXPIRED, "lease not valid on node")
	}
	if !l.expiry.IsZero() && !n.now().Before(l.expiry) {
		return proto.NewError(proto.LEASE_EXPIRED, "lease countdown elapsed")
	}
	n.inflight[env.DispatchID] = &inflightCall{
		dispatchID: env.DispatchID,
		leaseID:    env.LeaseID,
		resource:   env.Resource,
		tool:       env.Tool,
		done:       make(chan struct{}),
	}
	return nil
}

// markStarted 在锁内核对未被回收取消后标记上游即将启动。
// 被取消的调用不再启动上游，返回 LEASE_EXPIRED。
func (n *Node) markStarted(dispatchID string) error {
	n.opsMu.Lock()
	defer n.opsMu.Unlock()
	ic, ok := n.inflight[dispatchID]
	if !ok {
		return proto.NewError(proto.INTERNAL, "inflight call missing")
	}
	if ic.canceled {
		return proto.NewError(proto.LEASE_EXPIRED, "reclaim canceled call before upstream start")
	}
	ic.started = true
	ic.startedAt = n.now().Unix()
	return nil
}

func (n *Node) finishInflight(dispatchID string) {
	n.opsMu.Lock()
	ic, ok := n.inflight[dispatchID]
	if ok {
		delete(n.inflight, dispatchID)
	}
	n.opsMu.Unlock()
	if ok {
		close(ic.done)
	}
}

// drainInflight 等待在途调用结束，整体截止 drainTimeout（生产 30 秒，测试
// 可注入）：截止时间在入口算一次，每个调用按剩余时间等待。共享单个 timer
// 的旧实现里，timer 触发后 channel 里残留的火会让同一时刻完成的调用被
// 随机误判超时，后面的调用也因此失去剩余时间预算。
func (n *Node) drainInflight(pending []*inflightCall) bool {
	if len(pending) == 0 {
		return true
	}
	deadline := time.Now().Add(n.drainTimeout())
	for _, ic := range pending {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return false
		}
		timer := time.NewTimer(remaining)
		select {
		case <-ic.done:
			timer.Stop()
		case <-timer.C:
			return false
		}
	}
	return true
}

func (n *Node) drainTimeout() time.Duration {
	if n.cfg.DrainTimeout > 0 {
		return n.cfg.DrainTimeout
	}
	return 30 * time.Second
}

func (n *Node) abortGrace() time.Duration {
	if n.cfg.AbortGrace > 0 {
		return n.cfg.AbortGrace
	}
	return 5 * time.Second
}

// runningInflight 返回 pending 中已启动且未返回的调用；started 由 opsMu 保护。
func (n *Node) runningInflight(pending []*inflightCall) []*inflightCall {
	n.opsMu.Lock()
	defer n.opsMu.Unlock()
	var out []*inflightCall
	for _, ic := range pending {
		select {
		case <-ic.done:
			continue
		default:
		}
		if ic.started {
			out = append(out, ic)
		}
	}
	return out
}

func (n *Node) waitInflight(pending []*inflightCall, timeout time.Duration) bool {
	if len(pending) == 0 {
		return true
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for _, ic := range pending {
		select {
		case <-ic.done:
		case <-timer.C:
			select {
			case <-ic.done:
			default:
				return false
			}
		}
	}
	return true
}

// abortable 报告动作是否被适配器声明为可中止。
func (n *Node) abortable(resource, tool string) bool {
	for _, decl := range n.cfg.Decls {
		if !declarationMatchesResource(decl.Resource, resource) {
			continue
		}
		for _, action := range decl.Actions {
			if action.Name == tool {
				return action.Abortable
			}
		}
	}
	return false
}

// abortPending 实现回收的中止分支：等待超时后仍有 HTTP 上游未结束时，
// 若全部是适配器声明可中止的动作，先执行 close_session（适配器清理）再等
// abortGrace（生产 5 秒）；全部返回则继续回收，否则无法确认已停止，进隔离。
func (n *Node) abortPending(leaseID string, pending []*inflightCall) (aborted []*inflightCall, ok bool) {
	running := n.runningInflight(pending)
	if len(running) == 0 {
		return nil, true
	}
	for _, ic := range running {
		if !n.abortable(ic.resource, ic.tool) {
			return nil, false
		}
	}
	byResource := make(map[string]bool)
	for _, ic := range running {
		byResource[ic.resource] = true
	}
	for r := range byResource {
		inv, has := n.invoker(r)
		if !has {
			return nil, false
		}
		cleaner := cleanerFor(inv)
		if cleaner == nil {
			return nil, false
		}
		if err := cleaner.CleanupSession(leaseID, r); err != nil {
			return nil, false
		}
	}
	if !n.waitInflight(running, n.abortGrace()) {
		return nil, false
	}
	return running, true
}

// leaseProc 是 lease.json 落盘的进程归属信息：PID 与进程启动时间都匹配才终止。
type leaseProc struct {
	PID       int    `json:"pid"`
	StartTime string `json:"start_time"`
}

// terminateLeaseProcs 终止租约目录内 lease.json 声明的进程组。
// PID 与进程启动时间都匹配才终止；PID 已不存在视为已自行退出；
// 无法确认归属（平台不支持、信息损坏、启动时间不匹配）不杀，返回错误进隔离。
func (n *Node) terminateLeaseProcs(leaseID string) error {
	if n.cfg.DataDir == "" {
		return nil
	}
	path := filepath.Join(n.cfg.DataDir, "leases", leaseID, "lease.json")
	b, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	var lp leaseProc
	if err := json.Unmarshal(b, &lp); err != nil {
		return fmt.Errorf("lease.json unreadable: %w", err)
	}
	if lp.PID <= 0 {
		return nil
	}
	start, running, ok := procStartTime(lp.PID)
	if !ok {
		return proto.NewError(proto.INTERNAL, fmt.Sprintf("cannot confirm ownership of pid %d", lp.PID))
	}
	if !running {
		return nil
	}
	if start != lp.StartTime {
		return proto.NewError(proto.INTERNAL, fmt.Sprintf("pid %d reused (start time mismatch)", lp.PID))
	}
	return killProcessGroup(lp.PID)
}

// cleanupResource 跑适配器清理；免清理适配器必须显式声明非空理由。
func (n *Node) cleanupResource(leaseID, resource string) error {
	inv, ok := n.invoker(resource)
	if !ok {
		return proto.NewError(proto.INTERNAL, "no adapter registered for cleanup of "+resource)
	}
	if cleaner := cleanerFor(inv); cleaner != nil {
		return cleaner.CleanupSession(leaseID, resource)
	}
	if exempt, ok := inv.(NoSessionCleanup); ok && strings.TrimSpace(exempt.NoSessionCleanupReason()) != "" {
		return nil
	}
	return proto.NewError(proto.INTERNAL, "adapter for "+resource+" declares neither SessionCleaner nor NoSessionCleanup")
}

func (n *Node) clearResource(leaseID, resource string) error {
	inv, ok := n.invoker(resource)
	if !ok {
		return proto.NewError(proto.INTERNAL, "no adapter registered for cleanup of "+resource)
	}
	if clearer, ok := inv.(SessionClearer); ok {
		return clearer.ClearSession(leaseID, resource)
	}
	return n.cleanupResource(leaseID, resource)
}

// removeLeaseDir 删除租约目录；DataDir 未配置时无目录可删。runReclaim
// （正常全量回收尾段）与 runClear（LeaseEnded=true 补完回收尾段）共用；
// 失败返回错误，调用方保持隔离、目录保留。
func (n *Node) removeLeaseDir(leaseID string) error {
	if n.cfg.DataDir == "" {
		return nil
	}
	if err := os.RemoveAll(n.leaseDir(leaseID)); err != nil {
		return fmt.Errorf("remove lease dir: %w", err)
	}
	return nil
}

// runReclaim 执行回收序列：拒绝新调用（锁内移除租约）、等在途最多
// drainTimeout、超时走中止分支、终止进程树、适配器清理、删租约目录、
// 健康检查，然后把结果回报网关。健康检查因设备级原因失败停在 draining。
// 顺序与基线一致：删目录必须在适配器清理之后——Windows 上 exec Job 里的
// 进程工作目录就在租约目录，Job 关闭前 RemoveAll 必然失败。
func (n *Node) runReclaim(msg proto.WSMessage, reply func(proto.WSMessage) error) {
	leaseID := msg.LeaseID
	partial := len(msg.Resources) > 0

	n.opsMu.Lock()
	n.reclaiming[leaseID] = true
	n.mu.Lock()
	entry, hadLease := n.leases[leaseID]
	var leaseResources []string
	if hadLease {
		leaseResources = wireResources(&entry.wire)
		if partial {
			remaining := make([]string, 0, len(leaseResources))
			for _, resource := range leaseResources {
				if !containsStr(msg.Resources, resource) {
					remaining = append(remaining, resource)
				}
			}
			if len(remaining) == 0 {
				delete(n.leases, leaseID)
			} else {
				retained := *entry
				retained.wire.Resources = remaining
				retained.wire.Resource = ""
				n.leases[leaseID] = &retained
			}
		} else {
			delete(n.leases, leaseID)
		}
	}
	n.mu.Unlock()
	var pending []*inflightCall
	for _, ic := range n.inflight {
		if ic.leaseID != leaseID {
			continue
		}
		if partial && !containsStr(msg.Resources, ic.resource) {
			continue
		}
		if !ic.started {
			ic.canceled = true
		}
		pending = append(pending, ic)
	}
	n.opsMu.Unlock()
	reclaimResources := msg.Resources
	if !partial {
		reclaimResources = msg.LeaseResources
	}
	status := proto.ReclaimOK
	errMsg := ""
	acc := newVerdictAcc(reclaimResources)
	if !partial && len(reclaimResources) == 0 {
		status = proto.ReclaimQuarantine
		errMsg = "full reclaim missing lease resource list"
	}
	if len(reclaimResources) > 0 {
		n.releaseLeaseObservers(leaseID, reclaimResources)
	}
	cleaned := make(map[string]bool)
	abortedDispatchID := ""
	var abortedDispatchIDs []string
	var stuckCalls []proto.ReclaimStuckCall
	recordRunningCalls := func(calls []*inflightCall) {
		for _, ic := range n.runningInflight(calls) {
			stuckCalls = append(stuckCalls, proto.ReclaimStuckCall{
				DispatchID: ic.dispatchID,
				Resource:   ic.resource,
				Tool:       ic.tool,
				StartedAt:  ic.startedAt,
			})
		}
	}
	if !n.drainInflight(pending) {
		running := n.runningInflight(pending)
		execOnly := len(running) > 0
		for _, ic := range running {
			if ic.resource != execResource {
				execOnly = false
				break
			}
		}
		if execOnly {
			// 在途 exec 的终止权在 exec 适配器（内存中的进程树 / Job）：
			// lease.json 只在 Linux 落盘，macOS / Windows 上不存在，读它判
			// 在途进程生死是 no-op（#178 第一条）。无清理能力或清理失败
			// 不放宽，直接隔离。
			inv, has := n.invoker(execResource)
			var cleaner SessionCleaner
			if has {
				cleaner = cleanerFor(inv)
			}
			if cleaner == nil {
				status = proto.ReclaimQuarantine
				errMsg = "exec resource has no session cleaner"
				acc.failAll(proto.ReclaimStepProcs, errMsg)
				recordRunningCalls(running)
			} else if err := cleaner.CleanupSession(leaseID, execResource); err != nil {
				status = proto.ReclaimQuarantine
				errMsg = err.Error()
				acc.failAll(proto.ReclaimStepProcs, errMsg)
				recordRunningCalls(running)
			} else {
				// 适配器已清理 exec 资源，尾段不重复跑适配器清理。
				for _, ic := range running {
					cleaned[ic.resource] = true
				}
				if !n.waitInflight(running, n.abortGrace()) {
					status = proto.ReclaimQuarantine
					errMsg = "inflight calls did not return during reclaim"
					acc.failAll(proto.ReclaimStepInflight, errMsg)
					recordRunningCalls(running)
				}
			}
		} else if aborted, ok := n.abortPending(leaseID, pending); !ok {
			if status == proto.ReclaimOK {
				status = proto.ReclaimQuarantine
				errMsg = "inflight calls did not return during reclaim"
				acc.failAll(proto.ReclaimStepInflight, errMsg)
			}
			recordRunningCalls(pending)
		} else {
			// 中止分支已经跑过清理的资源不再重复跑（close_session 幂等，
			// 但对已关闭会话重复调用只会留噪声证据）。
			for _, ic := range aborted {
				cleaned[ic.resource] = true
				if abortedDispatchID == "" {
					abortedDispatchID = ic.dispatchID
				}
				abortedDispatchIDs = append(abortedDispatchIDs, ic.dispatchID)
			}
		}
	}
	if status == proto.ReclaimOK && !partial {
		if err := n.terminateLeaseProcs(leaseID); err != nil {
			status = proto.ReclaimQuarantine
			errMsg = err.Error()
			acc.failAll(proto.ReclaimStepProcs, errMsg)
		}
	}
	if status == proto.ReclaimOK {
		for _, r := range reclaimResources {
			if cleaned[r] {
				continue
			}
			if err := n.cleanupResource(leaseID, r); err != nil {
				acc.failOne(r, proto.ReclaimStepAdapterCleanup, err.Error())
				if errMsg == "" {
					errMsg = "adapter cleanup: " + err.Error()
				} else {
					errMsg += "; adapter cleanup " + r + ": " + err.Error()
				}
			}
		}
	}
	if status == proto.ReclaimOK && !partial {
		if err := n.removeLeaseDir(leaseID); err != nil {
			status = proto.ReclaimQuarantine
			errMsg = err.Error()
			acc.failAll(proto.ReclaimStepLeaseDir, errMsg)
		}
	}
	if status == proto.ReclaimOK {
		healthStatus, healthErr, healthFailed := n.healthCheck(reclaimResources)
		if healthStatus == proto.ReclaimDraining {
			status = healthStatus
			if healthErr != "" {
				if errMsg != "" {
					errMsg += "; "
				}
				errMsg += healthErr
			}
		} else {
			for _, r := range healthFailed {
				acc.unready(r, healthErr)
			}
			if healthErr != "" {
				if errMsg != "" {
					errMsg += "; "
				}
				errMsg += healthErr
			}
		}
	}
	if msg.Reason == proto.ReclaimResourceLost || msg.Reason == proto.ReclaimWebBridgeLost {
		status = proto.ReclaimQuarantine
		if errMsg == "" {
			errMsg = "active session lost for resource"
		}
		acc.failAll(proto.ReclaimStepAdapterCleanup, errMsg)
	}

	n.opsMu.Lock()
	delete(n.reclaiming, leaseID)
	n.opsMu.Unlock()

	n.enforceAdapterStartFailures(acc)
	verdicts := acc.stamp(n.nextReadinessSeq())
	n.rememberResourceVerdicts(verdicts)
	res := proto.WSMessage{
		Type:              proto.WSReclaimResult,
		Op:                msg.Reason,
		LeaseID:           leaseID,
		Device:            n.cfg.Device,
		BootID:            n.bootID,
		Resources:         msg.Resources,
		FailedResources:   failedFromVerdicts(verdicts),
		ResourceVerdicts:  verdicts,
		ReclaimStuckCalls: stuckCalls,
		DispatchID:        abortedDispatchID,
		ReclaimID:         msg.ReclaimID,
		Status:            status,
		Error:             errMsg,
	}
	// 中止分支的调用真实以 FAILED 结束（close_session 使上游返回错误），
	// 走专用字段上报，不占用 Status（那是回收结果）。
	if len(abortedDispatchIDs) > 0 {
		res.AbortedResult = &proto.AbortedResult{DispatchIDs: abortedDispatchIDs, Status: proto.CallFailed}
	}
	proto.Log("-", leaseID, n.cfg.Device, "reclaim done status="+status+" "+errMsg)
	if err := reply(res); err != nil {
		proto.Log("-", leaseID, n.cfg.Device, "reclaim_result write: "+err.Error())
	}
	var healResources []string
	for _, verdict := range verdicts {
		if verdict.FailedStep == proto.ReclaimStepInflight {
			healResources = append(healResources, verdict.Resource)
		}
	}
	if status == proto.ReclaimQuarantine && len(healResources) > 0 {
		originalReason := proto.ReclaimStepInflight + ": " + errMsg
		go n.healInflightReclaim(leaseID, pending, healResources, originalReason, reply)
	}
}

// runClear 重新执行失败的回收步骤（适配器清理）、补完已结束租约的回收
// （终止归属进程、删除租约目录）与健康检查，逐资源回报。只有网关显式
// LeaseEnded=true（租约已归还/过期/回收）才补完终局步骤；false 表示租约
// 仍持有活跃资源（部分归还），绝不删目录、不终止租约进程。补完顺序与
// runReclaim 尾段一致：适配器清理已在上面跑完，再终止归属进程、删目录。
func (n *Node) runClear(msg proto.WSMessage, reply func(proto.WSMessage) error) {
	res := n.clearResult(msg)
	proto.Log("-", msg.LeaseID, n.cfg.Device, msg.Op+" done status="+res.Status+" "+res.Error)
	if err := reply(res); err != nil {
		proto.Log("-", msg.LeaseID, n.cfg.Device, "reclaim_result write: "+err.Error())
	}
}

func (n *Node) clearResult(msg proto.WSMessage) proto.WSMessage {
	status := proto.ReclaimOK
	errMsg := ""
	acc := newVerdictAcc(msg.Resources)
	for _, r := range msg.Resources {
		if msg.LeaseID != "" {
			if err := n.clearResource(msg.LeaseID, r); err != nil {
				acc.failOne(r, proto.ReclaimStepAdapterCleanup, err.Error())
				if errMsg == "" {
					errMsg = "adapter cleanup: " + err.Error()
				} else {
					errMsg += "; adapter cleanup " + r + ": " + err.Error()
				}
			}
		}
	}
	if msg.LeaseEnded && msg.LeaseID != "" {
		if err := n.terminateLeaseProcs(msg.LeaseID); err != nil {
			status = proto.ReclaimQuarantine
			errMsg = err.Error()
			acc.failAll(proto.ReclaimStepProcs, errMsg)
		} else if err := n.removeLeaseDir(msg.LeaseID); err != nil {
			status = proto.ReclaimQuarantine
			errMsg = err.Error()
			acc.failAll(proto.ReclaimStepLeaseDir, errMsg)
		}
	}
	if status == proto.ReclaimOK {
		healthStatus, healthErr, healthFailed := n.healthCheck(msg.Resources)
		if healthStatus == proto.ReclaimDraining {
			status = healthStatus
			errMsg = healthErr
		} else {
			for _, r := range healthFailed {
				acc.unready(r, healthErr)
			}
			if healthErr != "" {
				errMsg = healthErr
			}
		}
	}
	n.enforceAdapterStartFailures(acc)
	verdicts := acc.stamp(n.nextReadinessSeq())
	n.rememberResourceVerdicts(verdicts)
	return proto.WSMessage{
		Type:             proto.WSReclaimResult,
		Op:               msg.Op,
		LeaseID:          msg.LeaseID,
		Device:           n.cfg.Device,
		BootID:           n.bootID,
		Resources:        msg.Resources,
		FailedResources:  failedFromVerdicts(verdicts),
		ResourceVerdicts: verdicts,
		ReclaimID:        msg.ReclaimID,
		Status:           status,
		Error:            errMsg,
	}
}

func containsStr(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}
