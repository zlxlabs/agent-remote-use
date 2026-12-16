package node

import (
	"fmt"
	"time"

	"github.com/zlxlabs/agent-remote-use/proto"
)

type reconnectState struct {
	delay      time.Duration
	lastError  string
	lastLog    time.Time
	suppressed int
}

func (r *reconnectState) nextDelay() time.Duration {
	if r.delay == 0 {
		r.delay = 50 * time.Millisecond
	} else if r.delay < 5*time.Second {
		r.delay *= 2
		if r.delay > 5*time.Second {
			r.delay = 5 * time.Second
		}
	}
	return r.delay
}

func (r *reconnectState) log(device string, err error, now time.Time) {
	message := fmt.Sprint(err)
	if !r.lastLog.IsZero() && message == r.lastError && now.Sub(r.lastLog) < time.Minute {
		r.suppressed++
		return
	}
	msg := "session-ended-with-err session ended " + message
	if r.suppressed > 0 {
		msg += fmt.Sprintf(" node-reconnect-suppressed=%d", r.suppressed)
	}
	proto.Log("-", "-", device, msg)
	r.lastError, r.lastLog, r.suppressed = message, now, 0
}
