package webbridge

import (
	"context"
	"encoding/json"

	"github.com/zlxlabs/agent-remote-use/proto"
)

// CleanupSession 实现节点回收序列的会话清理：委托给 CleanupSessionContext
// 并自带不设截止；回收路径应直接调 CleanupSessionContext 把回收截止带到
// close_session 的 HTTP 请求上（#465）。
func (a *Adapter) CleanupSession(leaseID, resource string) error {
	return a.CleanupSessionContext(context.Background(), leaseID, resource)
}

// CleanupSessionContext 在 ctx 截止内对守护进程发一次 close_session：单次
// 慢清理不得越过节点回收预算挂满默认 HTTP 超时。守护进程侧真实拒绝时如实
// 上抛（节点保持资源隔离），只有确认关闭才算清理成功。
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
	a.mu.Unlock()
	if lost {
		return proto.NewError(proto.TOOL_UNAVAILABLE, "WebBridge session lost with daemon")
	}
	params, err := json.Marshal(map[string]string{sessionField: session})
	if err != nil {
		return err
	}
	_, err = a.invokeContext(ctx, "close_session", params)
	return err
}

// ClearSession is called only after an administrator explicitly clears a quarantined resource.
// A session lost with the daemon is not cleared by health alone: the close_session is
// re-issued to the current daemon and its result is reported as-is — only a confirmed
// close removes the stale session record (重新探活成功不算回收完成).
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
	lost := a.lost[session]
	a.mu.Unlock()
	if !lost {
		return a.cleanupOwnedSession(context.Background(), leaseID, slotName)
	}
	if err := a.Health(); err != nil {
		return err
	}
	// 丢失会话不走 Invoke（它对 lost 会话直接拒绝），直接向守护进程重发
	// close_session：守护进程拒绝时如实上报失败（资源仍隔离）。
	if _, err := a.postCommand(context.Background(), "close_session", map[string]json.RawMessage{}, session); err != nil {
		return err
	}
	a.mu.Lock()
	delete(a.lost, session)
	delete(a.sessions, session)
	a.mu.Unlock()
	return nil
}
