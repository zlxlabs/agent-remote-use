package node

import (
	"context"
	"time"

	"github.com/zlxlabs/agent-remote-use/proto"
)

// cachedResult 带入队时刻；写失败不会延长结果寿命。
type cachedResult struct {
	msg proto.WSMessage
	at  time.Time
}

func (n *Node) cachedResultTTL() time.Duration {
	if n.cfg.ResultCacheTTL > 0 {
		return n.cfg.ResultCacheTTL
	}
	return 5 * time.Minute
}

func (n *Node) cacheResult(msg proto.WSMessage) {
	n.resultsMu.Lock()
	n.resultPending = append(n.resultPending, cachedResult{msg: msg, at: n.now()})
	n.resultsMu.Unlock()
	select {
	case n.resultNotify <- struct{}{}:
	default:
	}
}

// reportCachedResults 只由当前会话调用：先在 hello_ok 后同步冲刷，之后
// 由同一会话的 writeResults 消费。写失败时队首和整个余批都留给下次会话。
func (n *Node) reportCachedResults(write func(proto.WSMessage) error) error {
	for {
		n.resultsMu.Lock()
		if len(n.resultPending) == 0 {
			n.resultsMu.Unlock()
			return nil
		}
		entry := n.resultPending[0]
		n.resultsMu.Unlock()

		msg := entry.msg
		if n.now().Sub(entry.at) > n.cachedResultTTL() {
			msg.ResultExpired = true
		}
		if err := write(msg); err != nil {
			proto.Log(msg.CallID, msg.LeaseID, n.cfg.Device, "call_result write: "+err.Error())
			return err
		}

		n.resultsMu.Lock()
		n.resultPending[0] = cachedResult{}
		n.resultPending = n.resultPending[1:]
		if len(n.resultPending) == 0 {
			n.resultPending = nil
		}
		n.resultsMu.Unlock()
	}
}

func (n *Node) writeResults(ctx context.Context, write func(proto.WSMessage) error) error {
	for ctx.Err() == nil {
		select {
		case <-ctx.Done():
			return nil
		case <-n.resultNotify:
			if err := n.reportCachedResults(write); err != nil {
				return err
			}
		}
	}
	return nil
}
