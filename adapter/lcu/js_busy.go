package lcu

import (
	"context"
	"time"

	"github.com/zlxlabs/agent-remote-use/proto"
)

func (a *Adapter) invokeJS(info CallInfo, params map[string]any, timeout int, s *leaseSession, w *lcuWorker) ([]byte, error) {
	s.mu.Lock()
	s.inJS, s.approvals = true, nil
	s.mu.Unlock()

	waitContext := a.jsWaitContext
	if waitContext == nil {
		waitContext = func(timeoutMS int) (context.Context, context.CancelFunc) {
			return context.WithTimeout(context.Background(), time.Duration(timeoutMS+5000)*time.Millisecond)
		}
	}
	ctx, cancel := waitContext(timeout)
	defer cancel()
	key, replies, err := w.client.sendCall("tools/call", map[string]any{"name": "js", "arguments": params})
	if err == nil {
		var reply rpcReply
		var ok bool
		select {
		case reply, ok = <-replies:
			if !ok {
				err = proto.NewError(proto.TOOL_UNAVAILABLE, "lcu worker channel closed during js: "+w.client.failureError().Error())
			}
		case <-w.wait:
			// Prefer a matching reply already delivered by MCP, but don't
			// wait for EOF: a descendant may still hold stdout open.
			select {
			case reply, ok = <-replies:
			default:
			}
			if !ok {
				w.client.forgetCall(key)
				s.endJS()
				a.releaseCall(s)
				return nil, proto.NewError(proto.TOOL_UNAVAILABLE, "lcu worker exited during js")
			}
		case <-ctx.Done():
			err = ctx.Err()
		}
		if ok {
			defer a.releaseCall(s)
			s.endJS()
			if reply.err != nil {
				return nil, reply.err
			}
			return a.processToolResult(reply.result, info, s)
		}
	}

	// The caller stopped waiting, not the worker. A transport error also does
	// not prove that JS stopped; only its reply or process exit releases busy.
	go func() {
		select {
		case _, ok := <-replies:
			if !ok {
				<-w.wait
			}
		case <-w.wait:
			if key != "" {
				w.client.forgetCall(key)
			}
		}
		s.endJS()
		a.releaseCall(s)
	}()
	return nil, err
}

func (s *leaseSession) endJS() {
	s.mu.Lock()
	s.inJS = false
	s.mu.Unlock()
}

func (a *Adapter) releaseCall(s *leaseSession) {
	a.mu.Lock()
	s.busy = false
	close(s.idle)
	a.mu.Unlock()
}
