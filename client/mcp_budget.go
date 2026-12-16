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
}

// 64 entries and 1 MiB bound queued bursts without rejecting a single large
// request when the queue is empty (file operations can carry larger payloads).
const mcpQueueLimit = 64
const mcpQueueBytesLimit = 1 << 20

type mcpOutput struct {
	mu     sync.Mutex
	out    io.Writer
	err    error
	failed chan error
}

func (o *mcpOutput) Write(p []byte) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.err != nil {
		return 0, o.err
	}
	n, err := o.out.Write(p)
	if err == nil && n != len(p) {
		err = io.ErrShortWrite
	}
	if err != nil {
		o.err = err
		o.failed <- err
	}
	return n, err
}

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
	stop := make(chan struct{})
	defer close(stop)
	var mu sync.Mutex
	queued, queuedBytes := 0, 0
	pending := make(map[string]map[*mcpPending]bool)
	output := &mcpOutput{out: out, failed: make(chan error, 1)}
	readDone := make(chan error, 1)
	go func() {
		defer close(queue)
		dec := json.NewDecoder(in)
		enc := json.NewEncoder(output)
		enc.SetEscapeHTML(false)
		for {
			select {
			case <-stop:
				return
			default:
			}
			item := &mcpPending{}
			err := dec.Decode(&item.raw)
			item.deadline = now().Add(mcpReturnBudget)
			if err != nil {
				readDone <- err
				return
			}
			var req rpcRequest
			parsed := json.Unmarshal(item.raw, &req) == nil
			if parsed && req.JSONRPC == "2.0" && len(req.ID) == 0 && req.Method != "" {
				if req.Method == "notifications/cancelled" {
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
				}
				continue
			}
			if parsed && req.JSONRPC == "2.0" && req.Method != "" {
				item.id = mcpRequestID(req.ID)
			}
			mu.Lock()
			full := queued >= mcpQueueLimit || (queued > 0 && queuedBytes+len(item.raw) > mcpQueueBytesLimit)
			if !full {
				if item.id != "" {
					if pending[item.id] == nil {
						pending[item.id] = make(map[*mcpPending]bool)
					}
					pending[item.id][item] = true
				}
				queued++
				queuedBytes += len(item.raw)
				select {
				case queue <- item:
				case <-stop:
					mu.Unlock()
					return
				}
				mu.Unlock()
				continue
			}
			mu.Unlock()
			if !parsed {
				if len(item.raw) > 0 && item.raw[0] == '[' {
					readDone <- proto.NewError(proto.BAD_REQUEST, "batch JSON-RPC not supported")
					return
				}
				if err = writeRPC(enc, nil, nil, &rpcError{Code: -32700, Message: "parse error"}); err != nil {
					readDone <- err
					return
				}
				continue
			}
			if len(req.ID) == 0 {
				continue
			}
			const message = "mcp-queue-full: request was not dispatched; safe to initiate again"
			if req.Method == "tools/call" && req.JSONRPC == "2.0" {
				err = writeRPC(enc, req.ID, mcpToolError(errors.New(message)), nil)
			} else {
				err = writeRPC(enc, req.ID, nil, &rpcError{Code: -32000, Message: message})
			}
			if err != nil {
				readDone <- err
				return
			}
		}
	}()
	executed := make(chan error, 1)
	go func() {
		enc := json.NewEncoder(output)
		enc.SetEscapeHTML(false)
		initialized := false
		mem := &mcpLeaseMemory{}
		for item := range queue {
			select {
			case <-stop:
				return
			default:
			}
			mu.Lock()
			queued--
			queuedBytes -= len(item.raw)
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
				executed <- err
				return
			}
		}
		err := <-readDone
		if err == io.EOF {
			err = nil
		}
		executed <- err
	}()
	select {
	case err := <-output.failed:
		return err
	case err := <-executed:
		return err
	}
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
