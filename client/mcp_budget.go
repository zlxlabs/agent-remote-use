package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/zlxlabs/agent-remote-use/proto"
)

type mcpPending struct {
	raw       json.RawMessage
	deadline  time.Time
	id        string
	cancelled bool
	err       error
}

// The bounded queue limits memory while allowing a small burst of requests and
// cancellation notifications to be read during a long-running tool call.
const mcpQueueLimit = 64

func mcpRequestID(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	if raw[0] == '"' {
		var id string
		if json.Unmarshal(raw, &id) != nil {
			return ""
		}
		b, _ := json.Marshal(id)
		return string(b)
	}
	var id json.Number
	if json.Unmarshal(raw, &id) != nil || id == "" {
		return ""
	}
	return string(id)
}

func serveMCPWithClock(in io.Reader, out io.Writer, env *Env, now func() time.Time) error {
	if env == nil {
		return proto.NewError(proto.BAD_REQUEST, "mcp env required")
	}
	queue := make(chan *mcpPending, mcpQueueLimit)
	slots := make(chan struct{}, mcpQueueLimit)
	stop := make(chan struct{})
	defer close(stop)
	var mu sync.Mutex
	pending := make(map[string]map[*mcpPending]bool)
	go func() {
		defer close(queue)
		dec := json.NewDecoder(in)
		for {
			select {
			case slots <- struct{}{}:
			case <-stop:
				return
			}
			item := &mcpPending{}
			item.err = dec.Decode(&item.raw)
			item.deadline = now().Add(mcpReturnBudget)
			if item.err == nil {
				var req rpcRequest
				if json.Unmarshal(item.raw, &req) == nil && req.JSONRPC == "2.0" {
					if req.Method == "notifications/cancelled" && len(req.ID) == 0 {
						var params struct {
							RequestID json.RawMessage `json:"requestId"`
						}
						if json.Unmarshal(req.Params, &params) == nil {
							mu.Lock()
							for p := range pending[mcpRequestID(params.RequestID)] {
								p.cancelled = true
							}
							mu.Unlock()
						}
					} else if req.Method != "" {
						item.id = mcpRequestID(req.ID)
						if item.id != "" {
							mu.Lock()
							if pending[item.id] == nil {
								pending[item.id] = make(map[*mcpPending]bool)
							}
							pending[item.id][item] = true
							mu.Unlock()
						}
					}
				}
			}
			select {
			case queue <- item:
			case <-stop:
				return
			}
			if item.err != nil {
				return
			}
		}
	}()
	enc := json.NewEncoder(out)
	enc.SetEscapeHTML(false)
	initialized := false
	mem := &mcpLeaseMemory{}
	for item := range queue {
		<-slots
		if item.err != nil {
			if item.err == io.EOF {
				return nil
			}
			return item.err
		}
		mu.Lock()
		cancelled := item.cancelled
		if item.id != "" {
			delete(pending[item.id], item)
			if len(pending[item.id]) == 0 {
				delete(pending, item.id)
			}
		}
		mu.Unlock()
		if cancelled {
			continue
		}
		if err := serveOne(enc, item.raw, env, &initialized, mem, item.deadline, now); err != nil {
			return err
		}
	}
	return nil
}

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
	if err := submitCall(ctx, c, callID, body, &out); err != nil {
		var uce *UncertainCallError
		if errors.As(err, &uce) {
			return mcpCallResultUnknown(callID), nil
		}
		return mcpToolError(err), nil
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
