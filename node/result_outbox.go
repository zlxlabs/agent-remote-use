package node

import (
	"context"
	"slices"
	"time"

	"github.com/zlxlabs/agent-remote-use/proto"
)

// cachedResult 带入队时刻；写失败不会延长结果寿命。
type cachedResult struct {
	msg  proto.WSMessage
	at   time.Time
	sent bool // 仅当前会话的发送者读写。确认处理不读取 sent。
}

func (n *Node) cachedResultTTL() time.Duration {
	if n.cfg.ResultCacheTTL > 0 {
		return n.cfg.ResultCacheTTL
	}
	return 5 * time.Minute
}

func (n *Node) cacheResult(msg proto.WSMessage) {
	n.resultsMu.Lock()
	delete(n.receivedCalls, msg.DispatchID)
	n.resultPending = append(n.resultPending, &cachedResult{msg: msg, at: n.now()})
	n.resultsMu.Unlock()
	select {
	case n.resultNotify <- struct{}{}:
	default:
	}
}

// unfinishedDispatchIDs 拍摄调用与 outbox 的同一份快照。cacheResult 在同一把锁下
// 交接，避免重连恰好发生在调用注销之后、结果入队之前而漏报 dispatch。
func (n *Node) unfinishedDispatchIDs() []string {
	n.resultsMu.Lock()
	defer n.resultsMu.Unlock()
	ids := make([]string, 0, len(n.receivedCalls)+len(n.resultPending))
	for id := range n.receivedCalls {
		ids = append(ids, id)
	}
	for _, entry := range n.resultPending {
		ids = append(ids, entry.msg.DispatchID)
	}
	slices.Sort(ids)
	return slices.Compact(ids)
}

func (n *Node) ackCallResult(dispatchID string) {
	n.resultsMu.Lock()
	defer n.resultsMu.Unlock()
	for i, entry := range n.resultPending {
		if entry.msg.DispatchID == dispatchID {
			if i == 0 {
				n.resultPending[0] = nil
				n.resultPending = n.resultPending[1:]
			} else {
				n.resultPending = slices.Delete(n.resultPending, i, i+1)
			}
			return
		}
	}
}

// reportCachedResults 只由当前会话的发送者调用。写成功仅标记本会话已发；
// 持久化确认才删除队列中的条目。拍快照，避免持锁写网络或与确认删除竞争。
func (n *Node) reportCachedResults(write func(proto.WSMessage) error) error {
	n.resultsMu.Lock()
	pending := slices.Clone(n.resultPending)
	n.resultsMu.Unlock()
	for _, entry := range pending {
		if entry.sent {
			continue
		}
		msg := entry.msg
		if n.now().Sub(entry.at) > n.cachedResultTTL() {
			msg.ResultExpired = true
		}
		if err := write(msg); err != nil {
			proto.Log(msg.CallID, msg.LeaseID, n.cfg.Device, "call_result write: "+err.Error())
			return err
		}
		entry.sent = true
	}
	return nil
}

func (n *Node) writeResults(ctx context.Context, write func(proto.WSMessage) error) error {
	// 新会话重发所有未确认条目。上次的发送者已退出，可以重置发送标记。
	n.resultsMu.Lock()
	for _, entry := range n.resultPending {
		entry.sent = false
	}
	n.resultsMu.Unlock()
	for ctx.Err() == nil {
		if err := n.reportCachedResults(write); err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return nil
		case <-n.resultNotify:
		}
	}
	return nil
}
