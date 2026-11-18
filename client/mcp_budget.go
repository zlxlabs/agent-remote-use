package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/zlxlabs/agent-remote-use/proto"
)

func mcpCallResultUnknown(callID string) mcpToolResult {
	text, err := mcpMarshalJSON(map[string]any{
		"call_id": callID,
		"status":  proto.RESULT_UNKNOWN,
		"note":    "result unknown; use call_id to query the result; do not resend",
	})
	if err != nil {
		return mcpToolError(err)
	}
	return mcpToolResult{Content: []mcpContent{{Type: "text", Text: text}}}
}

func mcpRunningResult(callID, status string) mcpToolResult {
	text, err := mcpMarshalJSON(map[string]any{
		"call_id": callID,
		"status":  status,
		"note":    mcpBudgetRunningNote,
	})
	if err != nil {
		return mcpToolError(err)
	}
	return mcpToolResult{Content: []mcpContent{{Type: "text", Text: text}}}
}

// clampLeaseWaitUntil 把 MCP lease_acquire 的 wait 截到当前剩余预算减去
// 5 秒余量。解析失败不拦，交 op.Run 报同样的错。
func clampLeaseWaitUntil(args map[string]string, deadline time.Time, now func() time.Time) {
	d, err := parseDurationFlag(args["wait"])
	if err != nil {
		return
	}
	maxWait := (deadline.Sub(now()) - 5*time.Second) / time.Second * time.Second
	if maxWait < 0 {
		maxWait = 0
	}
	if d > maxWait {
		args["wait"] = maxWait.String()
	}
}

func mcpLeaseResultUnknown() mcpToolResult {
	text, err := mcpMarshalJSON(map[string]any{
		"status": proto.RESULT_UNKNOWN,
		"note":   "lease result unknown; use aru status or lease list to confirm whether it was granted",
	})
	if err != nil {
		return mcpToolError(err)
	}
	return mcpToolResult{Content: []mcpContent{{Type: "text", Text: text}}}
}

// deviceCallMCPWith 是 device_call 的可注入预算与轮询间隔版。
func deviceCallMCPWith(env *Env, args map[string]string, budget, interval time.Duration) (mcpToolResult, *rpcError) {
	now := time.Now
	return deviceCallMCPUntil(env, args, now().Add(budget), interval, now)
}

func deviceCallMCPUntil(env *Env, args map[string]string, deadline time.Time, interval time.Duration, now func() time.Time) (mcpToolResult, *rpcError) {
	callID := args["call_id"]
	if callID == "" {
		id, err := proto.NewID("c_")
		if err != nil {
			return mcpToolError(err), nil
		}
		callID = id
	}
	body := map[string]any{
		"call_id":  callID,
		"lease_id": args["lease"],
		"resource": args["resource"],
		"tool":     args["tool"],
		"params":   json.RawMessage(args["params"]),
		"wait":     false,
	}
	c := &Client{Gateway: env.Gateway, Token: env.Token, Pin: env.Pin}
	ctx, cancel := context.WithDeadline(context.Background(), deadline)
	defer cancel()
	var out map[string]any
	if err := c.DoContext(ctx, "POST", "/v1/calls", body, &out); err != nil {
		var pe *proto.Error
		if errors.As(err, &pe) {
			return mcpToolError(err), nil
		}
		return mcpCallResultUnknown(callID), nil
	}
	status, _ := out["status"].(string)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for status == proto.CallRunning || status == proto.CallUnknown {
		if !now().Before(deadline) {
			return mcpRunningResult(callID, status), nil
		}
		select {
		case <-ctx.Done():
			return mcpRunningResult(callID, status), nil
		case <-ticker.C:
		}
		var poll map[string]any
		if err := c.DoContext(ctx, "GET", "/v1/calls/"+callID, nil, &poll); err != nil {
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return mcpRunningResult(callID, status), nil
			}
			return mcpToolError(fmt.Errorf("call %s: %w", callID, err)), nil
		}
		out = poll
		status, _ = out["status"].(string)
	}
	text, err := mcpMarshalJSON(out)
	if err != nil {
		return mcpToolError(err), nil
	}
	return mcpToolResult{Content: []mcpContent{{Type: "text", Text: text}}}, nil
}
