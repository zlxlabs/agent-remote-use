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
	if n.reclaiming[leaseID] {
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
	n.mu.Lock()
	defer n.mu.Unlock()
	if err := n.leaseStartError(env.LeaseID, env.Resource, n.now()); err != nil {
		return err
	}
	ctx, cancel := context.WithCancelCause(env.callCtx())
	env.ctx = ctx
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
func (n *Node) markStarted(env *callEnv) error {
	n.opsMu.Lock()
	defer n.opsMu.Unlock()
	n.mu.Lock()
	defer n.mu.Unlock()
	ic := n.inflight[env.DispatchID]
	if ic == nil {
		return proto.NewError(proto.INTERNAL, "inflight call missing")
	}
	now := n.now()
	if err := n.leaseStartError(ic.leaseID, ic.resource, now); err != nil {
		return err
	}
	if ic.canceled != nil {
		return ic.canceled
	}
	if err := callContextError(env.callCtx()); err != nil {
		return err
	}
	ic.started = true
	ic.startedAt = now.Unix()
	return nil
}

func (n *Node) cancelInflight(ic *inflightCall, reason error) {
	n.opsMu.Lock()
	if n.inflight[ic.dispatchID] != ic {
		n.opsMu.Unlock()
		return
	}
	if !ic.started {
		if ic.canceled == nil {
			ic.canceled = reason
			ic.cancel(reason)
		}
		n.opsMu.Unlock()
		return
	}
	n.opsMu.Unlock()

	inv, _ := n.invoker(ic.resource)
	c, supportsCancel := inv.(callCanceler)
	// 已启动的不可取消适配器在回收时继续 drain（包含产物上传）。
	// 支持取消的适配器也继承 ctx，封住 CancelCall 早于句柄登记的空档。
	if ic.cancel != nil && (supportsCancel || proto.Is(reason, callCanceledCode)) {
		ic.cancel(reason)
	}
	if supportsCancel {
		c.CancelCall(ic.dispatchID)
	}
}

func (n *Node) finishInflight(dispatchID string) {
	n.opsMu.Lock()
	defer n.opsMu.Unlock()
	if ic := n.inflight[dispatchID]; ic != nil {
		delete(n.inflight, dispatchID)
		ic.cancel(nil)
		close(ic.done)
	}
}
