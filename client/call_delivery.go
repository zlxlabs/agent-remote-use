package client

import (
	"context"
	"errors"
	"fmt"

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

// submitCall 是 CLI 与 MCP 所有 POST /v1/calls 路径共用的提交器：请求恰好
// 发一次，绝不重试。call_id 由这里统一写入 body，保证错误报出的 ID 与网关
// 实际收到的 ID 一致。错误二分类：
//   - 网关明确返回的结构化 *proto.Error（4xx/5xx JSON）原样上抛——调用已被
//     明确拒收，结果是确定的失败，不伪装成 RESULT_UNKNOWN；
//   - 其余错误（未获网关响应）包装为 *UncertainCallError，保留 call_id 与
//     RESULT_UNKNOWN。2xx 但响应体不可解析也归此类：网关已受理该调用，
//     查 call result 即可拿到真实终态，丢 ID 才会诱发盲重发。
func submitCall(ctx context.Context, c *Client, callID string, body map[string]any, out any) error {
	body["call_id"] = callID
	if err := c.DoContext(ctx, "POST", "/v1/calls", body, out); err != nil {
		var pe *proto.Error
		if errors.As(err, &pe) {
			return err
		}
		return &UncertainCallError{CallID: callID, Err: err}
	}
	return nil
}
