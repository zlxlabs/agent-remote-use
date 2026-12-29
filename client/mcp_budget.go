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

// mcpQueueLimit and mcpQueueBytesLimit bound both the pending-call queue and
// the rejection queue. 64 entries and 1 MiB absorb a burst without rejecting
// one oversized request when that queue is empty (file payloads can exceed
// 1 MiB). A rejection entry stores only the request id and the rejection kind.
const mcpQueueLimit = 64
const mcpQueueBytesLimit = 1 << 20

const (
	mcpRejectParse = iota
	mcpRejectQueueFullTool
	mcpRejectQueueFullRPC
)

// errMCPClientNotReading ends the session when the client keeps sending
// requests while not reading output, so both queues are full.
var errMCPClientNotReading = errors.New("mcp-client-not-reading")

const mcpQueueFullMessage = "mcp-queue-full: request was not dispatched; safe to initiate again"

type mcpReject struct {
	id   json.RawMessage
	kind int
	n    int
}

type mcpOutput struct {
	mu     sync.Mutex
	out    io.Writer
	err    error
	failed chan error
	stop   func()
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
		o.stop()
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

func writeMCPReject(enc *json.Encoder, item mcpReject) error {
	switch item.kind {
	case mcpRejectQueueFullTool:
		return writeRPC(enc, item.id, mcpToolError(errors.New(mcpQueueFullMessage)), nil)
	case mcpRejectQueueFullRPC:
		return writeRPC(enc, item.id, nil, &rpcError{Code: -32000, Message: mcpQueueFullMessage})
	case mcpRejectParse:
		return writeRPC(enc, nil, nil, &rpcError{Code: -32700, Message: "parse error"})
	default:
		return fmt.Errorf("mcp reject kind %d", item.kind)
	}
}

// serveMCPWithClock 的不变式：
// I1 读协程从不写输出，也不等待任何可能被客户端不读输出拖住的东西。
//
//	读标准输入仍可能阻塞，这是既有裁决，不在这里打断。
//
// I2 待处理调用与拒绝队列都有界：各 mcpQueueLimit 条、mcpQueueBytesLimit 字节。
//
//	拒绝项只保存请求编号和拒绝类型，不保留原始请求。
//
// I3 一旦判定会话失败，尚未开始的 tools/call 不再派发。
// I4 已经派发的调用不取消、不重发。
//
// 客户端持续灌入请求却不读输出时，拒绝队列也会满。读协程立刻以
// mcp-client-not-reading 结束会话，不等待、不静默丢弃。已经卡在 Write
// 里的写协程可以留到写入解除；公开的 ServeMCP 不改成可中断输出。
// 生产入口返回后进程即退出，残留的写协程不会活过进程。
func serveMCPWithClock(in io.Reader, out io.Writer, env *Env, now func() time.Time) error {
	if env == nil {
		return proto.NewError(proto.BAD_REQUEST, "mcp env required")
	}
	envCopy := *env
	envCopy.connections = &connectionHolder{}
	env = &envCopy
	queue := make(chan *mcpPending, mcpQueueLimit)
	reject := make(chan mcpReject, mcpQueueLimit)
	session := make(chan error, 1)
	done := make(chan struct{}, 2)
	stopped := make(chan struct{})
	var mu sync.Mutex
	var stoppedFlag bool
	var stopOnce sync.Once
	queued, queuedBytes := 0, 0
	rejN, rejBytes := 0, 0
	pending := make(map[string]map[*mcpPending]bool)
	stop := func() {
		stopOnce.Do(func() {
			mu.Lock()
			stoppedFlag = true
			close(stopped)
			mu.Unlock()
		})
	}
	fail := func(err error) {
		stop()
		select {
		case session <- err:
		default:
		}
	}
	// Send cannot block: the count is incremented under mu before the send and
	// is never less than the number of items already in the channel, and the
	// count stays within the buffer size. A full queue returns immediately.
	tryEnqueue := func(item *mcpPending) (accepted, stopping bool) {
		mu.Lock()
		if stoppedFlag {
			mu.Unlock()
			return false, true
		}
		full := queued >= mcpQueueLimit || (queued > 0 && queuedBytes+len(item.raw) > mcpQueueBytesLimit)
		if full {
			mu.Unlock()
			return false, false
		}
		if item.id != "" {
			if pending[item.id] == nil {
				pending[item.id] = make(map[*mcpPending]bool)
			}
			pending[item.id][item] = true
		}
		queued++
		queuedBytes += len(item.raw)
		mu.Unlock()
		select {
		case queue <- item:
			return true, false
		case <-stopped:
			return false, true
		}
	}
	tryReject := func(id json.RawMessage, kind int) (accepted, stopping bool) {
		n := len(id)
		mu.Lock()
		if stoppedFlag {
			mu.Unlock()
			return false, true
		}
		if rejN >= mcpQueueLimit || (rejN > 0 && rejBytes+n > mcpQueueBytesLimit) {
			mu.Unlock()
			return false, false
		}
		rejN++
		rejBytes += n
		item := mcpReject{id: id, kind: kind, n: n}
		mu.Unlock()
		select {
		case reject <- item:
			return true, false
		case <-stopped:
			return false, true
		}
	}
	output := &mcpOutput{out: out, failed: make(chan error, 1), stop: stop}
	go func() {
		enc := json.NewEncoder(output)
		enc.SetEscapeHTML(false)
		for {
			select {
			case <-stopped:
				return
			case item, ok := <-reject:
				if !ok {
					done <- struct{}{}
					return
				}
				mu.Lock()
				if stoppedFlag {
					mu.Unlock()
					return
				}
				rejN--
				rejBytes -= item.n
				mu.Unlock()
				if err := writeMCPReject(enc, item); err != nil {
					fail(err)
					return
				}
			}
		}
	}()
	go func() {
		enc := json.NewEncoder(output)
		enc.SetEscapeHTML(false)
		initialized := false
		mem := &mcpLeaseMemory{}
		for {
			select {
			case <-stopped:
				return
			case item, ok := <-queue:
				if !ok {
					done <- struct{}{}
					return
				}
				mu.Lock()
				if stoppedFlag {
					mu.Unlock()
					return
				}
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
					fail(err)
					return
				}
			}
		}
	}()
	go func() {
		dec := json.NewDecoder(in)
		clean := false
		defer func() {
			if clean {
				close(queue)
				close(reject)
			}
		}()
		for {
			select {
			case <-stopped:
				return
			default:
			}
			var raw json.RawMessage
			err := dec.Decode(&raw)
			if err != nil {
				mu.Lock()
				dead := stoppedFlag
				mu.Unlock()
				if dead {
					return
				}
				if errors.Is(err, io.EOF) {
					clean = true
					return
				}
				fail(err)
				return
			}
			deadline := now().Add(mcpReturnBudget)
			var req rpcRequest
			parsed := json.Unmarshal(raw, &req) == nil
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
			item := &mcpPending{raw: raw, deadline: deadline}
			if parsed && req.JSONRPC == "2.0" && req.Method != "" {
				item.id = mcpRequestID(req.ID)
			}
			accepted, stopping := tryEnqueue(item)
			if stopping {
				return
			}
			if accepted {
				continue
			}
			if !parsed {
				if len(raw) > 0 && raw[0] == '[' {
					fail(proto.NewError(proto.BAD_REQUEST, "batch JSON-RPC not supported"))
					return
				}
				accepted, stopping = tryReject(nil, mcpRejectParse)
				if stopping {
					return
				}
				if !accepted {
					fail(errMCPClientNotReading)
					return
				}
				continue
			}
			if len(req.ID) == 0 {
				continue
			}
			kind := mcpRejectQueueFullRPC
			if req.Method == "tools/call" && req.JSONRPC == "2.0" {
				kind = mcpRejectQueueFullTool
			}
			id := append(json.RawMessage(nil), req.ID...)
			accepted, stopping = tryReject(id, kind)
			if stopping {
				return
			}
			if !accepted {
				fail(errMCPClientNotReading)
				return
			}
		}
	}()
	finished := 0
	for finished < 2 {
		select {
		case err := <-output.failed:
			return err
		case err := <-session:
			return err
		case <-done:
			finished++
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

func deviceCallMCPUntil(env *Env, args map[string]string, deadline time.Time, now func() time.Time) (mcpToolResult, *rpcError) {
	body := map[string]any{
		"lease_id": args["lease"], "resource": args["resource"],
		"tool": args["tool"], "params": json.RawMessage(args["params"]),
	}
	return mcpDeviceCall(env, args["call_id"], body, deadline, now)
}

func mcpDeviceCall(env *Env, callID string, body map[string]any, deadline time.Time, now func() time.Time) (mcpToolResult, *rpcError) {
	var out map[string]any
	if err := submitMCPCall(env, callID, body, deadline, now, &out); err != nil {
		return mcpSubmitCallError(err), nil
	}
	status, _ := out["status"].(string)
	if status == proto.CallRunning || status == proto.CallUnknown {
		id, _ := out["call_id"].(string)
		if body["wait"] == false && status == proto.CallRunning {
			out["note"] = "long call; poll with call_result"
		} else {
			return mcpRunningResult(id, status), nil
		}
	}
	text, err := mcpMarshalJSON(out)
	if err != nil {
		return mcpToolError(err), nil
	}
	return mcpToolResult{Content: []mcpContent{{Type: "text", Text: text}}}, nil
}

// submitMCPCall delegates waiting to the POST, leaving time to deliver the
// response before the MCP deadline. Explicit wait=false stays asynchronous.
func submitMCPCall(env *Env, callID string, body map[string]any, deadline time.Time, now func() time.Time, out any) error {
	parent := env.Context
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithDeadline(parent, deadline)
	defer cancel()
	end, _ := ctx.Deadline()
	remaining := min(end.Sub(now()), time.Until(end))
	if remaining <= 0 || ctx.Err() != nil {
		return proto.NewError(proto.INTERNAL, "MCP_TIMEOUT: return budget exhausted before dispatch")
	}
	var err error
	if callID == "" {
		callID, err = proto.NewID("c_")
		if err != nil {
			return err
		}
	}
	wait := min(remaining-min(time.Second, remaining/4), proto.MaxCallWait)
	if body["wait"] == false {
		wait = 0
	}
	return submitCall(ctx, env.client(), callID, body, wait, out)
}

func mcpSubmitCallError(err error) mcpToolResult {
	var uncertain *UncertainCallError
	if errors.As(err, &uncertain) {
		return mcpCallResultUnknown(uncertain.CallID)
	}
	return mcpToolError(err)
}
