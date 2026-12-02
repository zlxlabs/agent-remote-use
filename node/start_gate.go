package node

import (
	"context"
	"errors"
	"time"

	"github.com/zlxlabs/agent-remote-use/proto"
)

// CANCELED 已是网关的调用终态错误（不是协议的通用错误枚举）。
const callCanceledCode = "CANCELED"

func callCanceled() error {
	return proto.NewError(callCanceledCode, "call canceled")
}

func callContextError(ctx context.Context) error {
	cause := context.Cause(ctx)
	if errors.Is(cause, context.Canceled) {
		return callCanceled()
	}
	return cause
}

// leaseStartError 调用者同时持有 opsMu 和 mu，与回收、租约更新和重连重置互斥。
func (n *Node) leaseStartError(leaseID, resource string, now time.Time) error {
	if n.reclaiming[leaseID].blocks(resource) {
		return proto.NewError(proto.LEASE_EXPIRED, "lease is being reclaimed")
	}
	l := n.leases[leaseID]
	if l == nil || l.wire.Device != n.cfg.Device || !wireHolds(&l.wire, resource) {
		return proto.NewError(proto.LEASE_EXPIRED, "lease not valid on node")
	}
	if !l.expiry.IsZero() && !now.Before(l.expiry) {
		return proto.NewError(proto.LEASE_EXPIRED, "lease countdown elapsed")
	}
	return nil
}

// beginInflight 是准备工作的准入，不授权启动上游。
func (n *Node) beginInflight(env *callEnv) error {
	n.opsMu.Lock()
	defer n.opsMu.Unlock()
	if n.pendingCalls[env.DispatchID].canceled {
		return callCanceled()
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if err := n.leaseStartError(env.LeaseID, env.Resource, n.now()); err != nil {
		return err
	}
	ctx, cancel := context.WithCancelCause(env.callCtx())
	env.ctx = ctx
	delete(n.pendingCalls, env.DispatchID)
	n.inflight[env.DispatchID] = &inflightCall{
		dispatchID: env.DispatchID,
		leaseID:    env.LeaseID,
		resource:   env.Resource,
		tool:       env.Tool,
		cancel:     cancel,
		done:       make(chan struct{}),
	}
	return nil
}

// markStarted 是唯一的上游启动闸。租约校验、取消检查和 started 写入
// 在同一临界区；started 之后的取消由适配器和调用 context 接收。
func (n *Node) markStarted(env *callEnv) (context.Context, error) {
	n.opsMu.Lock()
	defer n.opsMu.Unlock()
	n.mu.Lock()
	defer n.mu.Unlock()
	ic := n.inflight[env.DispatchID]
	if ic == nil {
		return nil, proto.NewError(proto.INTERNAL, "inflight call missing")
	}
	now := n.now()
	if err := n.leaseStartError(ic.leaseID, ic.resource, now); err != nil {
		return nil, err
	}
	if err := callContextError(env.callCtx()); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancelCause(env.callCtx())
	ic.upstreamCancel = cancel
	ic.started = true
	ic.startedAt = now.Unix()
	return ctx, nil
}

// claimFSPushCommit orders publication against cancelInflight, without holding
// opsMu across filesystem I/O. A claim permits an attempt, not a success.
func (n *Node) claimFSPushCommit(dispatchID string, upstreamCtx context.Context) error {
	n.opsMu.Lock()
	defer n.opsMu.Unlock()
	if err := callContextError(upstreamCtx); err != nil {
		return err
	}
	n.inflight[dispatchID].fsPushCommitClaimed = true
	return nil
}

func (n *Node) markReturned(env *callEnv) error {
	n.opsMu.Lock()
	defer n.opsMu.Unlock()
	ic := n.inflight[env.DispatchID]
	ic.returned = true
	ic.upstreamCancel(nil)
	return callContextError(env.callCtx())
}

// callCanceler 是已启动调用的适配器级取消入口。
type callCanceler interface{ CancelCall(dispatchID string) bool }

// cancelInflight 在锁内提交状态与上下文信号；适配器的取消动作由调用方在锁外执行。
func (n *Node) cancelInflight(ic *inflightCall, reason error) callCanceler {
	n.opsMu.Lock()
	defer n.opsMu.Unlock()
	if n.inflight[ic.dispatchID] != ic || ic.fsPushCommitClaimed {
		return nil
	}
	// 显式取消可以放弃上传。回收只取消 prepare 或仍在执行的上游；
	// 独立上游 context 使回收即使与返回同刻，也不能打断后续上传。
	if ic.cancel != nil && (!ic.started || proto.Is(reason, callCanceledCode)) {
		ic.cancel(reason)
	}
	if !ic.started || ic.returned {
		return nil
	}
	inv, _ := n.invoker(ic.resource)
	c, _ := inv.(callCanceler)
	if c != nil && ic.upstreamCancel != nil {
		ic.upstreamCancel(reason)
	}
	return c
}

// pendingCall 保留早到取消，或跟踪已收帧但尚未准入的调用。
type pendingCall struct {
	leaseID  string
	framed   bool
	canceled bool
}

const maxPendingCalls = 1024

func (n *Node) reserveCallFrame(msg proto.WSMessage) error {
	n.opsMu.Lock()
	defer n.opsMu.Unlock()
	p, ok := n.pendingCalls[msg.DispatchID]
	if !ok && len(n.pendingCalls) >= maxPendingCalls {
		return proto.NewError(proto.INTERNAL, "too many calls awaiting node registration")
	}
	if ok && p.leaseID != msg.LeaseID {
		return proto.NewError(proto.BAD_REQUEST, "call frame does not match cancellation lease")
	}
	p.leaseID, p.framed = msg.LeaseID, true
	n.pendingCalls[msg.DispatchID] = p
	return nil
}

func (n *Node) handleCallCancel(msg proto.WSMessage) error {
	n.opsMu.Lock()
	ic := n.inflight[msg.DispatchID]
	if ic == nil && msg.DispatchID != "" && msg.LeaseID != "" {
		n.mu.Lock()
		l := n.leases[msg.LeaseID]
		var completed bool
		if l != nil {
			_, completed = l.completed[msg.DispatchID]
		}
		n.mu.Unlock()
		if l == nil || completed {
			n.opsMu.Unlock()
			return nil
		}
		p, ok := n.pendingCalls[msg.DispatchID]
		if ok && p.leaseID != msg.LeaseID {
			n.opsMu.Unlock()
			return proto.NewError(proto.BAD_REQUEST, "cancel frame does not match call lease")
		}
		if !ok && len(n.pendingCalls) >= maxPendingCalls {
			n.opsMu.Unlock()
			// 不丢弃取消再收后续 call 帧；让会话失败并按既有机制重连。
			return proto.NewError(proto.INTERNAL, "too many cancellations awaiting node registration")
		}
		p.leaseID, p.canceled = msg.LeaseID, true
		n.pendingCalls[msg.DispatchID] = p
	}
	n.opsMu.Unlock()
	if ic != nil {
		if c := n.cancelInflight(ic, callCanceled()); c != nil {
			go c.CancelCall(ic.dispatchID) // 不让适配器阻塞 WebSocket 收帧。
		}
	}
	return nil
}

// clearPendingCallsLocked 清除租约已结束的登记；会话结束只清除从未收帧的项。
func (n *Node) clearPendingCallsLocked(leaseID string) {
	for dispatch, p := range n.pendingCalls {
		if p.leaseID == leaseID || (leaseID == "" && !p.framed) {
			delete(n.pendingCalls, dispatch)
		}
	}
}

func (n *Node) finishInflight(dispatchID string) {
	n.opsMu.Lock()
	defer n.opsMu.Unlock()
	leaseID := n.pendingCalls[dispatchID].leaseID
	delete(n.pendingCalls, dispatchID)
	if ic := n.inflight[dispatchID]; ic != nil {
		leaseID = ic.leaseID
		delete(n.inflight, dispatchID)
		ic.cancel(nil)
		close(ic.done)
	}
	// 注销与记下完成同锁，覆盖 result 仍未入 outbox 的窗口。
	n.mu.Lock()
	defer n.mu.Unlock()
	if l := n.leases[leaseID]; l != nil {
		if l.completed == nil {
			l.completed = make(map[string]struct{})
		}
		l.completed[dispatchID] = struct{}{}
	}
}
