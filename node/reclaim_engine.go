package node

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/zlxlabs/agent-remote-use/proto"
)

// inflightCall 是一次已通过租约校验的调用；启动上游（started）与进入回收
// 用 opsMu 互斥：启动前被回收标记的调用不再启动上游，返回 LEASE_EXPIRED。
type inflightCall struct {
	dispatchID          string
	leaseID             string
	resource            string
	tool                string
	startedAt           int64
	started             bool
	returned            bool
	fsPushCommitClaimed bool // guarded by opsMu; late cancellation cannot stop publication
	cancel              context.CancelCauseFunc
	upstreamCancel      context.CancelCauseFunc
	done                chan struct{}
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

// drainInflight shares one timeout across the entire call set.
func drainInflight(pending []*inflightCall, timeout time.Duration) bool {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	return drainInflightUntil(ctx, pending)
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

// runningInflight 不包含还未启动上游或已进入收尾的调用。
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
		if ic.started && !ic.returned {
			out = append(out, ic)
		}
	}
	return out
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

var errInflightReclaim = errors.New("inflight calls did not return during reclaim")

// abortPending spends only the time left on the original reclaim deadline.
func (n *Node) abortPending(ctx context.Context, leaseID string, pending []*inflightCall) ([]*inflightCall, error) {
	running := n.runningInflight(pending)
	for _, ic := range running {
		if !n.abortable(ic.resource, ic.tool) {
			return nil, errInflightReclaim
		}
	}
	byResource := make(map[string]bool)
	for _, ic := range running {
		if byResource[ic.resource] {
			continue
		}
		byResource[ic.resource] = true
		inv, _ := n.invoker(ic.resource)
		cleaner := cleanerFor(inv)
		if cleaner == nil {
			return nil, fmt.Errorf("abort resource %s has no session cleaner", ic.resource)
		}
		if err := n.reclaimCleanup(ctx, cleaner, leaseID, ic.resource); err != nil {
			return nil, err
		}
	}
	if !drainInflightUntil(ctx, pending) {
		return nil, errInflightReclaim
	}
	return running, nil
}

type leaseProc struct {
	PID       int    `json:"pid"`
	StartTime string `json:"start_time"`
	BootID    string `json:"boot_id"`
	// Mode/PGID 是 darwin 的显式观察记录：{"mode":"observe_only","pgid":N}。
	// 空 Mode 仍走 Linux 强身份终止路径。
	Mode string `json:"mode,omitempty"`
	PGID int    `json:"pgid,omitempty"`
}

// terminateLeaseProcs 回收所有已发布的组；任何一条归属或终止失败都阻止删目录。
// 历史 lease.json 也独立处理，不能因新版有记录就跳过升级前的残留。
func (n *Node) terminateLeaseProcs(ctx context.Context, leaseID string) error {
	// Exec requires a configured data directory; the desktop-only temporary
	// lease tree never contains process records that authorize termination.
	if n.cfg.DataDir == "" {
		return nil
	}
	dir, err := n.reclaimLeaseDir(leaseID)
	if err != nil {
		return err
	}
	var allErr error
	legacy := filepath.Join(dir, "lease.json")
	if b, err := os.ReadFile(legacy); err == nil {
		allErr = terminateLeaseProcRecord(ctx, legacy, b, true)
	} else if !os.IsNotExist(err) {
		allErr = err
	}
	procs := filepath.Join(dir, "procs")
	entries, err := os.ReadDir(procs)
	if os.IsNotExist(err) {
		return allErr
	}
	if err != nil {
		return errors.Join(allErr, err)
	}
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return errors.Join(allErr, err)
		}
		path := filepath.Join(procs, entry.Name())
		// 空的预留记录也参加检查：它表示 Start 后身份发布前可能崩溃。
		if !entry.Type().IsRegular() || filepath.Ext(path) != ".json" {
			allErr = errors.Join(allErr, fmt.Errorf("unexpected process record %s", path))
			continue
		}
		b, err := os.ReadFile(path)
		if err == nil {
			err = terminateLeaseProcRecord(ctx, path, b, false)
		}
		allErr = errors.Join(allErr, err)
	}
	return allErr
}

func terminateLeaseProcRecord(ctx context.Context, path string, b []byte, legacy bool) error {
	if err := rejectUnpublishedProcRecord(path, b); err != nil {
		return err
	}
	var lp leaseProc
	if err := json.Unmarshal(b, &lp); err != nil {
		return fmt.Errorf("unreadable process record %s: %w", path, err)
	}
	if lp.Mode != "" {
		return terminateObserveOnlyProc(ctx, path, lp)
	}
	if legacy && lp.PID <= 0 {
		return nil // 历史格式允许无进程占位；新格式的未完成意图必须隔离。
	}
	if lp.PID <= 0 || lp.StartTime == "" || (!legacy && lp.BootID == "") {
		return fmt.Errorf("incomplete process identity in %s", path)
	}
	if err := terminateOwnedProcessGroup(ctx, lp); err != nil {
		return fmt.Errorf("process record %s: %w", path, err)
	}
	return nil
}

// cleanupResource 跑适配器清理；免清理适配器必须显式声明非空理由。
func (n *Node) cleanupResource(leaseID, resource string) error {
	ctx, cancel := n.reclaimDeadline(time.Now())
	defer cancel()
	return n.cleanupResourceUntil(ctx, leaseID, resource)
}

func (n *Node) cleanupResourceUntil(ctx context.Context, leaseID, resource string) error {
	inv, ok := n.invoker(resource)
	if !ok {
		return proto.NewError(proto.INTERNAL, "no adapter registered for cleanup of "+resource)
	}
	if cleaner := cleanerFor(inv); cleaner != nil {
		return n.reclaimCleanup(ctx, cleaner, leaseID, resource)
	}
	if exempt, ok := inv.(NoSessionCleanup); ok && strings.TrimSpace(exempt.NoSessionCleanupReason()) != "" {
		return nil
	}
	return proto.NewError(proto.INTERNAL, "adapter for "+resource+" declares neither SessionCleaner nor NoSessionCleanup")
}

func (n *Node) clearResource(ctx context.Context, leaseID, resource string) error {
	inv, ok := n.invoker(resource)
	if !ok {
		return proto.NewError(proto.INTERNAL, "no adapter registered for cleanup of "+resource)
	}
	if clearer, ok := inv.(SessionClearer); ok {
		return n.reclaimStep(ctx, []string{resource}, func() error { return clearer.ClearSession(leaseID, resource) })
	}
	return n.cleanupResourceUntil(ctx, leaseID, resource)
}

type reclaimRound struct {
	command proto.WSMessage
	reply   func(proto.WSMessage) error // guarded by opsMu until the round ends
}

// redirectReclaimLocked handles only another ID for exactly the same work.
// A straggler or an overlapping clear has no matching terminal result to relay.
func (n *Node) redirectReclaimLocked(msg proto.WSMessage, resources []string, reply func(proto.WSMessage) error) (string, func(error)) {
	old := n.reclaimActive[n.reclaimSlot(msg.LeaseID, resources[0])]
	if old == nil || old.command.ReclaimID == "" || old.command.ReclaimID == msg.ReclaimID || msg.ReclaimID == "" ||
		old.command.LeaseID != msg.LeaseID || old.command.Reason != msg.Reason ||
		!slices.Equal(old.command.Resources, msg.Resources) || !slices.Equal(old.command.LeaseResources, msg.LeaseResources) {
		return "", nil
	}
	busySent := make(chan struct{})
	var sendErr error
	old.reply = func(terminal proto.WSMessage) error {
		<-busySent
		if sendErr != nil {
			return sendErr
		}
		return reply(terminal)
	}
	return old.command.ReclaimID, func(err error) {
		sendErr = err
		close(busySent)
	}
}

// reclaimScope 是回收窗口内对某个租约的准入封锁范围。全量回收封锁整份租约，
// 部分回收只封锁本次归还的资源：同一租约下仍持有的其他资源继续放行。
// 受 opsMu 保护，与 inflightCall 的启动闸互斥。
type reclaimScope struct {
	full      int // 在途全量回收数；非零封锁该租约下的全部资源
	resources map[string]struct{}
}

func (s *reclaimScope) blocks(resource string) bool {
	if s == nil {
		return false
	}
	if s.full > 0 {
		return true
	}
	_, ok := s.resources[resource]
	return ok
}

// registerReclaimLocked 按真实回收范围登记封锁；调用者持有 opsMu。
func (n *Node) registerReclaimLocked(leaseID string, resources []string, full bool) {
	scope := n.reclaiming[leaseID]
	if scope == nil {
		scope = &reclaimScope{resources: make(map[string]struct{})}
		n.reclaiming[leaseID] = scope
	}
	if full {
		scope.full++
	}
	for _, resource := range resources {
		scope.resources[resource] = struct{}{}
	}
}

// releaseReclaimLocked 只解除本次登记的封锁；同一租约上并发的其他回收
// 保留各自的范围。调用者持有 opsMu。
func (n *Node) releaseReclaimLocked(leaseID string, resources []string, full bool) {
	scope := n.reclaiming[leaseID]
	if scope == nil {
		return
	}
	if full && scope.full > 0 {
		scope.full--
	}
	for _, resource := range resources {
		delete(scope.resources, resource)
	}
	if scope.full == 0 && len(scope.resources) == 0 {
		delete(n.reclaiming, leaseID)
	}
}

// runReclaim 执行回收序列：拒绝新调用（锁内移除租约）、等在途最多
// drainTimeout、超时走中止分支、终止进程树、适配器清理、删租约目录、
// 健康检查，然后把结果回报网关。健康检查因设备级原因失败停在 draining。
// 顺序与基线一致：删目录必须在适配器清理之后——Windows 上 exec Job 里的
// 进程工作目录就在租约目录，Job 关闭前 RemoveAll 必然失败。
func (n *Node) runReclaim(msg proto.WSMessage, reply func(proto.WSMessage) error) {
	start := time.Now()
	ctx, cancel := n.reclaimDeadline(start)
	defer cancel()
	leaseID := msg.LeaseID
	ctx = withReclaimLease(ctx, leaseID)
	partial := len(msg.Resources) > 0
	reclaimResources := msg.Resources
	if !partial {
		reclaimResources = msg.LeaseResources
	}
	if msg.Reason == proto.ReclaimRestart {
		for _, resource := range reclaimResources {
			if inv, ok := n.invoker(resource); ok {
				if forgetter, ok := inv.(interface{ ForgetUnsentSession(string) }); ok {
					forgetter.ForgetUnsentSession(leaseID)
				}
			}
		}
	}
	msg.Op = msg.Reason
	round := &reclaimRound{command: msg, reply: reply}
	n.opsMu.Lock()
	if err := n.beginReclaimLocked(reclaimResources, round); err != nil {
		previous, sent := n.redirectReclaimLocked(msg, reclaimResources, reply)
		n.opsMu.Unlock()
		if sent != nil {
			// BUSY must be on the wire before the original result, whose ID is unchanged.
			busy := proto.WSMessage{Type: proto.WSReclaimResult, Op: msg.Op, LeaseID: leaseID, Device: n.cfg.Device,
				BootID: n.bootID, Resources: msg.Resources, ReclaimID: msg.ReclaimID,
				ErrorCode: proto.BUSY, Error: err.Error(), PreviousReclaimID: previous}
			sendErr := reply(busy)
			sent(sendErr)
			if sendErr != nil {
				proto.Log("-", leaseID, n.cfg.Device, "reclaim_result BUSY write: "+sendErr.Error())
			}
		} else {
			n.replyReclaim("reclaim", n.busyReclaimResult(msg, reclaimResources, err), reply)
		}
		return
	}

	n.registerReclaimLocked(leaseID, reclaimResources, !partial)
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
	if n.leases[leaseID] == nil {
		n.clearPendingCallsLocked(leaseID)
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
		pending = append(pending, ic)
	}
	n.opsMu.Unlock()
	n.holdReclaimForTest(leaseID)
	status := proto.ReclaimOK
	errMsg := ""
	acc := newVerdictAcc(reclaimResources)
	if !partial && len(reclaimResources) == 0 {
		status = proto.ReclaimQuarantine
		errMsg = "full reclaim missing lease resource list"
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
	reason := reclaimCancelCause{error: proto.NewError(proto.LEASE_EXPIRED, "lease is being reclaimed"), ctx: ctx}
	for _, ic := range pending {
		if c := n.cancelInflight(ic, reason); c != nil {
			if err := n.reclaimCancelCall(ctx, c, ic.dispatchID, ic.resource); err != nil {
				status, errMsg = proto.ReclaimQuarantine, "cancel during reclaim: "+err.Error()
				acc.failAll(proto.ReclaimStepAdapterCleanup, errMsg)
				recordRunningCalls(pending)
				break
			}
		}
	}
	if status == proto.ReclaimOK && len(reclaimResources) > 0 {
		if err := n.reclaimStep(ctx, reclaimResources, func() error {
			n.releaseLeaseObservers(leaseID, reclaimResources)
			return nil
		}); err != nil {
			status, errMsg = proto.ReclaimQuarantine, err.Error()
			acc.failAll(proto.ReclaimStepAdapterCleanup, errMsg)
		}
	}
	drainCtx, stopDrain := context.WithDeadline(ctx, start.Add(n.drainTimeout()))
	drained := status == proto.ReclaimOK && drainInflightUntil(drainCtx, pending)
	stopDrain()
	if status == proto.ReclaimOK && !drained {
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
			// 磁盘记录只服务 Linux 重启后的回收，不能代替在途清理。
			// 无清理能力或清理失败不放宽，直接隔离。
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
			} else if err := n.reclaimCleanup(ctx, cleaner, leaseID, execResource); err != nil {
				status = proto.ReclaimQuarantine
				errMsg = err.Error()
				acc.failAll(proto.ReclaimStepProcs, errMsg)
				recordRunningCalls(running)
			} else {
				// 适配器已清理 exec 资源，尾段不重复跑适配器清理。
				for _, ic := range running {
					cleaned[ic.resource] = true
				}
				if !drainInflightUntil(ctx, pending) {
					status = proto.ReclaimQuarantine
					errMsg = "inflight calls did not return during reclaim"
					acc.failAll(proto.ReclaimStepInflight, errMsg)
					recordRunningCalls(running)
				}
			}
		} else if aborted, err := n.abortPending(ctx, leaseID, pending); err != nil {
			status, errMsg = proto.ReclaimQuarantine, err.Error()
			if errors.Is(err, errInflightReclaim) {
				acc.failAll(proto.ReclaimStepInflight, errMsg)
			} else {
				acc.failAll(proto.ReclaimStepAdapterCleanup, errMsg)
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
		if err := n.reclaimStep(ctx, reclaimResources, func() error { return n.terminateLeaseProcs(ctx, leaseID) }); err != nil {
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
			if err := n.cleanupResourceUntil(ctx, leaseID, r); err != nil {
				if ctx.Err() != nil {
					status, errMsg = proto.ReclaimQuarantine, err.Error()
					acc.failAll(proto.ReclaimStepAdapterCleanup, errMsg)
					break
				}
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
		if err := n.reclaimStep(ctx, reclaimResources, func() error { return n.removeLeaseDir(leaseID) }); err != nil {
			status = proto.ReclaimQuarantine
			errMsg = err.Error()
			acc.failAll(proto.ReclaimStepLeaseDir, errMsg)
		}
	}
	if status == proto.ReclaimOK {
		healthStatus, healthErr, healthFailed, err := n.reclaimHealth(ctx, reclaimResources)
		if err != nil {
			status, errMsg = proto.ReclaimQuarantine, err.Error()
			acc.failAll(proto.ReclaimStepHealth, errMsg)
		} else if healthStatus == proto.ReclaimDraining {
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
	n.releaseReclaimLocked(leaseID, reclaimResources, !partial)
	n.opsMu.Unlock()

	res := n.reclaimResult(msg, acc, status, errMsg)
	res.ReclaimStuckCalls = stuckCalls
	res.DispatchID = abortedDispatchID
	// 中止分支的调用真实以 FAILED 结束（close_session 使上游返回错误），
	// 走专用字段上报，不占用 Status（那是回收结果）。
	if len(abortedDispatchIDs) > 0 {
		res.AbortedResult = &proto.AbortedResult{DispatchIDs: abortedDispatchIDs, Status: proto.CallFailed}
	}
	n.opsMu.Lock()
	n.endReclaimLocked(reclaimResources, leaseID)
	reply = round.reply
	n.opsMu.Unlock()
	n.replyReclaim("reclaim", res, reply)
	var healResources []string
	for _, verdict := range res.ResourceVerdicts {
		if verdict.FailedStep == proto.ReclaimStepInflight {
			healResources = append(healResources, verdict.Resource)
		}
	}
	if status == proto.ReclaimQuarantine && len(healResources) > 0 {
		originalReason := proto.ReclaimStepInflight + ": " + errMsg
		// 断连会清空本地租约表，终局清理仍以网关的回收范围为准。
		leaseEnded := !partial
		go n.healInflightReclaim(leaseID, pending, healResources, leaseEnded, originalReason, reply)
	}
}

// runClear 重新执行失败的回收步骤（适配器清理）、补完已结束租约的回收
// （终止归属进程、删除租约目录）与健康检查，逐资源回报。只有网关显式
// LeaseEnded=true（租约已归还/过期/回收）才补完终局步骤；false 表示租约
// 仍持有活跃资源（部分归还），绝不删目录、不终止租约进程。补完顺序与
// runReclaim 尾段一致：适配器清理已在上面跑完，再终止归属进程、删目录。
func (n *Node) runClear(msg proto.WSMessage, reply func(proto.WSMessage) error) {
	n.replyReclaim(msg.Op, n.clearResult(msg), reply)
}

func (n *Node) replyReclaim(operation string, res proto.WSMessage, reply func(proto.WSMessage) error) {
	proto.Log("-", res.LeaseID, n.cfg.Device, operation+" done status="+res.Status+" "+res.Error)
	if err := reply(res); err != nil {
		proto.Log("-", res.LeaseID, n.cfg.Device, "reclaim_result write: "+err.Error())
	}
}

func (n *Node) clearResult(msg proto.WSMessage) proto.WSMessage {
	ctx, cancel := n.reclaimDeadline(time.Now())
	defer cancel()
	ctx = withReclaimLease(ctx, msg.LeaseID)
	// Process and directory steps are shared by the entire clear batch.
	// Claim it before doing any work, including lease-less revalidation.
	n.opsMu.Lock()
	err := n.beginReclaimLocked(msg.Resources, &reclaimRound{command: proto.WSMessage{LeaseID: msg.LeaseID}})
	blocked := err == nil && n.hasBlockingInflightLocked(msg)
	if err == nil {
		if blocked {
			// 在途调用尚未返回，命中即隔离；先释放本轮槽位再解锁，
			// 绝不泄漏 reclaimActive。
			n.endReclaimLocked(msg.Resources, msg.LeaseID)
		} else if msg.LeaseID != "" {
			// 清理窗口内封锁同租约的新调用启动，与 runReclaim 的准入封锁一致。
			n.registerReclaimLocked(msg.LeaseID, msg.Resources, msg.LeaseEnded)
		}
	}
	n.opsMu.Unlock()
	if err != nil {
		return n.busyReclaimResult(msg, msg.Resources, err)
	}
	if blocked {
		// 与 runReclaim 的 inflight verdict 细节保持一致，网关兼容后续
		// WSReclaimHealed；清理步骤一律不执行。
		acc := newVerdictAcc(msg.Resources)
		acc.failAll(proto.ReclaimStepInflight, errInflightReclaim.Error())
		return n.reclaimResult(msg, acc, proto.ReclaimQuarantine, errInflightReclaim.Error())
	}
	defer func() {
		n.opsMu.Lock()
		n.endReclaimLocked(msg.Resources, msg.LeaseID)
		n.releaseReclaimLocked(msg.LeaseID, msg.Resources, msg.LeaseEnded)
		n.opsMu.Unlock()
	}()
	acc := newVerdictAcc(msg.Resources)
	status, errMsg := n.clearSteps(ctx, msg, acc)
	return n.reclaimResult(msg, acc, status, errMsg)
}

func (n *Node) busyReclaimResult(msg proto.WSMessage, resources []string, err error) proto.WSMessage {
	acc := newVerdictAcc(resources)
	acc.failAll(proto.ReclaimStepAdapterCleanup, err.Error())
	return n.reclaimResult(msg, acc, proto.ReclaimQuarantine, err.Error())
}

func (n *Node) reclaimResult(msg proto.WSMessage, acc *verdictAcc, status, errMsg string) proto.WSMessage {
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

func (n *Node) clearSteps(ctx context.Context, msg proto.WSMessage, acc *verdictAcc) (status, errMsg string) {
	status = proto.ReclaimOK
	for _, r := range msg.Resources {
		if msg.LeaseID != "" {
			// 白名单分派：仅显式人工 clear（管理员确认后的解除隔离入口）
			// 保留 ClearSession 的历史证明豁免；自动 self_heal/revalidate
			// 一律走完整 CleanupSession 证明，禁止静默放行隔离资源。
			var err error
			if msg.Op == "clear" {
				err = n.clearResource(ctx, msg.LeaseID, r)
			} else {
				err = n.cleanupResourceUntil(ctx, msg.LeaseID, r)
			}
			if err != nil {
				if ctx.Err() != nil {
					status, errMsg = proto.ReclaimQuarantine, err.Error()
					acc.failAll(proto.ReclaimStepAdapterCleanup, errMsg)
					break
				}
				acc.failOne(r, proto.ReclaimStepAdapterCleanup, err.Error())
				if errMsg == "" {
					errMsg = "adapter cleanup: " + err.Error()
				} else {
					errMsg += "; adapter cleanup " + r + ": " + err.Error()
				}
			}
		}
	}
	if status == proto.ReclaimOK && msg.LeaseEnded && msg.LeaseID != "" {
		if err := n.reclaimStep(ctx, msg.Resources, func() error { return n.terminateLeaseProcs(ctx, msg.LeaseID) }); err != nil {
			status = proto.ReclaimQuarantine
			errMsg = err.Error()
			acc.failAll(proto.ReclaimStepProcs, errMsg)
		} else if err := n.reclaimStep(ctx, msg.Resources, func() error { return n.removeLeaseDir(msg.LeaseID) }); err != nil {
			status = proto.ReclaimQuarantine
			errMsg = err.Error()
			acc.failAll(proto.ReclaimStepLeaseDir, errMsg)
		}
	}
	if status == proto.ReclaimOK {
		healthStatus, healthErr, healthFailed, err := n.reclaimHealth(ctx, msg.Resources)
		if err != nil {
			status, errMsg = proto.ReclaimQuarantine, err.Error()
			acc.failAll(proto.ReclaimStepHealth, errMsg)
		} else if healthStatus == proto.ReclaimDraining {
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
	return status, errMsg
}

func containsStr(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}
