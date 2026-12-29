package client

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/zlxlabs/agent-remote-use/proto"
)

// UncertainCallError 表示调用已发出，但响应丢失或网关返回非终态。
// 它保留本地 call_id，调用方用 `aru call result --id <call_id>`
// 对账，绝不重发（至多一次语义）。
type UncertainCallError struct {
	CallID string
	Err    error
	Status string
}

func (e *UncertainCallError) Error() string {
	if e.Status != "" {
		return fmt.Sprintf("%s: call %s returned status %s; do not resend; reconcile with: aru call result --id %s",
			proto.RESULT_UNKNOWN, e.CallID, e.Status, e.CallID)
	}
	return fmt.Sprintf("%s: call %s was sent but the response was lost (%v); do not resend; reconcile with: aru call result --id %s",
		proto.RESULT_UNKNOWN, e.CallID, e.Err, e.CallID)
}

func (e *UncertainCallError) Unwrap() error { return e.Err }

// defaultCallWait leaves wait_ms unset for the synchronous CLI contract.
const defaultCallWait time.Duration = -1

// submitCall sends exactly one POST and uses the same ID in the body and errors.
// An explicit gateway rejection keeps its error code; response loss (including
// an undecodable success response) leaves the call outcome unknown.
func submitCall(ctx context.Context, c *Client, callID string, body map[string]any, wait time.Duration, out any) error {
	body["call_id"] = callID
	path := "/v1/calls"
	if wait >= 0 {
		path += "?wait_ms=" + strconv.FormatInt(wait.Milliseconds(), 10)
	}
	if err := c.DoContext(ctx, "POST", path, body, out); err != nil {
		var pe *proto.Error
		if errors.As(err, &pe) {
			return fmt.Errorf("call %s: %w", callID, err)
		}
		return &UncertainCallError{CallID: callID, Err: err}
	}
	return nil
}
