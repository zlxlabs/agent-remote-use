package lcu

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
)

type rpcFrame struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type rpcReply struct {
	result json.RawMessage
	err    error
}

type mcpClient struct {
	reader          *json.Decoder
	writer          io.Writer
	writeMu         sync.Mutex
	pendingMu       sync.Mutex
	pending         map[string]chan rpcReply
	onServerRequest func(*mcpClient, rpcFrame)
	closed          chan struct{}
	closeOnce       sync.Once
	failureMu       sync.Mutex
	failure         error
	nextID          atomic.Uint64
}

func newMCPClient(reader io.ReadCloser, writer io.Writer, onRequest func(*mcpClient, rpcFrame)) *mcpClient {
	c := &mcpClient{
		reader: json.NewDecoder(reader), writer: writer, pending: make(map[string]chan rpcReply),
		onServerRequest: onRequest, closed: make(chan struct{}),
	}
	go func() {
		defer reader.Close()
		c.readLoop()
	}()
	return c
}

func (c *mcpClient) readLoop() {
	for {
		var frame rpcFrame
		if err := c.reader.Decode(&frame); err != nil {
			if !errors.Is(err, io.EOF) {
				c.fail(fmt.Errorf("decode LCU MCP frame: %w", err))
			} else {
				c.fail(io.EOF)
			}
			return
		}
		if frame.JSONRPC != "2.0" {
			c.fail(fmt.Errorf("invalid LCU JSON-RPC version %q", frame.JSONRPC))
			return
		}
		if len(frame.ID) != 0 && frame.Method != "" {
			if c.onServerRequest == nil {
				_ = c.writeFrame(map[string]any{"jsonrpc": "2.0", "id": frame.ID, "result": map[string]any{"action": "cancel"}})
			} else {
				c.onServerRequest(c, frame)
			}
			continue
		}
		if len(frame.ID) == 0 {
			continue
		}
		id := rpcIDKey(frame.ID)
		c.pendingMu.Lock()
		ch := c.pending[id]
		delete(c.pending, id)
		c.pendingMu.Unlock()
		if ch != nil {
			if frame.Error != nil {
				ch <- rpcReply{err: fmt.Errorf("LCU JSON-RPC %d: %s", frame.Error.Code, frame.Error.Message)}
			} else {
				ch <- rpcReply{result: frame.Result}
			}
		}
	}
}

func (c *mcpClient) call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	key, ch, err := c.sendCall(method, params)
	if err != nil {
		return nil, err
	}
	select {
	case reply, ok := <-ch:
		if !ok {
			return nil, c.failureError()
		}
		return reply.result, reply.err
	case <-ctx.Done():
		c.forgetCall(key)
		return nil, ctx.Err()
	}
}

// A value is a matching upstream reply; a closed channel is only transport failure.
func (c *mcpClient) sendCall(method string, params any) (string, <-chan rpcReply, error) {
	id := c.nextID.Add(1)
	idJSON, _ := json.Marshal(id)
	key := string(idJSON)
	ch := make(chan rpcReply, 1)
	c.pendingMu.Lock()
	select {
	case <-c.closed:
		c.pendingMu.Unlock()
		return "", nil, c.failureError()
	default:
	}
	c.pending[key] = ch
	c.pendingMu.Unlock()
	request := map[string]any{"jsonrpc": "2.0", "id": id, "method": method}
	if params != nil {
		request["params"] = params
	}
	if err := c.writeFrame(request); err != nil {
		c.forgetCall(key)
		return "", nil, err
	}
	return key, ch, nil
}

func (c *mcpClient) forgetCall(key string) {
	c.pendingMu.Lock()
	delete(c.pending, key)
	c.pendingMu.Unlock()
}

func (c *mcpClient) notify(method string, params any) error {
	frame := map[string]any{"jsonrpc": "2.0", "method": method}
	if params != nil {
		frame["params"] = params
	}
	return c.writeFrame(frame)
}

func (c *mcpClient) respond(id json.RawMessage, result any) error {
	return c.writeFrame(map[string]any{"jsonrpc": "2.0", "id": id, "result": result})
}

func (c *mcpClient) writeFrame(value any) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	select {
	case <-c.closed:
		return c.failureError()
	default:
	}
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	data = append(data, '\n')
	if _, err := c.writer.Write(data); err != nil {
		c.fail(fmt.Errorf("write LCU MCP frame: %w", err))
		return err
	}
	return nil
}

func (c *mcpClient) fail(err error) {
	c.closeOnce.Do(func() {
		c.failureMu.Lock()
		c.failure = err
		c.failureMu.Unlock()
		c.pendingMu.Lock()
		for key, ch := range c.pending {
			delete(c.pending, key)
			close(ch)
		}
		close(c.closed)
		c.pendingMu.Unlock()
	})
}

func (c *mcpClient) failureError() error {
	c.failureMu.Lock()
	defer c.failureMu.Unlock()
	if c.failure != nil {
		return c.failure
	}
	return io.EOF
}

func rpcIDKey(raw json.RawMessage) string {
	var compact bytes.Buffer
	if json.Compact(&compact, raw) == nil {
		return compact.String()
	}
	return string(raw)
}
