package lcu

import (
	"context"
	"time"
)

func (a *Adapter) invokeJS(info CallInfo, params map[string]any, timeout int, s *leaseSession, w *lcuWorker) ([]byte, error) {
	s.mu.Lock()
	s.inJS, s.approvals = true, nil
	s.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(timeout+5000)*time.Millisecond)
	defer cancel()
	_, replies, err := w.client.sendCall("tools/call", map[string]any{"name": "js", "arguments": params})
	if err == nil {
		select {
		case reply, ok := <-replies:
			if ok {
				defer a.releaseCall(s)
				s.endJS()
				if reply.err != nil {
					return nil, reply.err
				}
				return a.processToolResult(reply.result, info, s)
			}
			err = w.client.failureError()
		case <-ctx.Done():
			err = ctx.Err()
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
