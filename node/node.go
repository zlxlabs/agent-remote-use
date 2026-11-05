package node

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/zlxlabs/agent-remote-use/proto"
)

type Invoker interface {
	Invoke(tool string, params []byte) ([]byte, error)
}

type Config struct {
	GatewayURL      string
	Token           string
	Device          string
	DataDir         string
	EnableEcho      bool
	DesktopBin      string
	ProtocolVersion string
	Connected       chan struct{}
	Adapters        map[string]Invoker
	Probe           *Probe
	StatusTicks     <-chan struct{}
}

type Node struct {
	cfg     Config
	bootID  string
	pipe    *pipeline
	version string

	mu     sync.Mutex
	leases map[string]proto.LeaseWire
	inv    map[string]Invoker

	httpClient   *http.Client
	fetchTimeout time.Duration
	fetchBuf     int
	fileMu       sync.Mutex
	fileCache    map[string]map[string]string
}

func New(cfg Config) (*Node, error) {
	if cfg.GatewayURL == "" || cfg.Token == "" || cfg.Device == "" {
		return nil, proto.NewError(proto.BAD_REQUEST, "node run requires --gateway, --token and --device")
	}
	boot, err := proto.NewID("boot_")
	if err != nil {
		return nil, err
	}
	n := &Node{
		cfg:          cfg,
		bootID:       boot,
		pipe:         defaultPipeline(),
		version:      cfg.ProtocolVersion,
		leases:       make(map[string]proto.LeaseWire),
		inv:          make(map[string]Invoker),
		httpClient:   &http.Client{},
		fetchTimeout: proto.FileFetchTimeout,
		fetchBuf:     32 << 10,
		fileCache:    make(map[string]map[string]string),
	}
	if n.version == "" {
		n.version = proto.ProtocolVersion
	}
	for k, v := range cfg.Adapters {
		n.inv[k] = v
	}
	if cfg.EnableEcho {
		n.inv["echo"] = adapterFactories["echo"](cfg.DataDir)
	}
	attachDesktop(n)
	return n, nil
}

func (n *Node) Run(ctx context.Context) error {
	if n.cfg.DataDir != "" {
		if err := os.MkdirAll(n.cfg.DataDir, 0o700); err != nil {
			return err
		}
	}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		err := n.session(ctx)
		if proto.Is(err, proto.VERSION_MISMATCH) {
			return err
		}
		proto.Log("-", "-", n.cfg.Device, "session ended")
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
}

func (n *Node) session(ctx context.Context) error {
	wsURL, err := toWS(n.cfg.GatewayURL, "/v1/node/ws")
	if err != nil {
		return err
	}
	header := http.Header{}
	header.Set("Authorization", "Bearer "+n.cfg.Token)
	conn, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{HTTPHeader: header})
	if err != nil {
		return err
	}
	conn.SetReadLimit(proto.MaxWSMessage)
	defer conn.Close(websocket.StatusNormalClosure, "")

	adapters := make([]string, 0, len(n.inv))
	for k := range n.inv {
		adapters = append(adapters, k)
	}
	hello := proto.WSMessage{
		Type:            "hello",
		ProtocolVersion: n.version,
		Device:          n.cfg.Device,
		BootID:          n.bootID,
		Adapters:        adapters,
	}
	if err := writeWS(conn, hello); err != nil {
		return err
	}
	var reply proto.WSMessage
	if err := readWS(ctx, conn, &reply); err != nil {
		return err
	}
	switch reply.Type {
	case "hello_ok":
		n.resetLeases()
		if n.cfg.Connected != nil {
			select {
			case n.cfg.Connected <- struct{}{}:
			default:
			}
		}
		proto.Log("-", "-", n.cfg.Device, "connected boot_id="+n.bootID)
		return n.serve(ctx, conn)
	case "hello_reject":
		return proto.NewError(proto.VERSION_MISMATCH, reply.Reason)
	default:
		return proto.NewError(proto.BAD_REQUEST, "unexpected hello reply")
	}
}

func (n *Node) serve(ctx context.Context, conn *websocket.Conn) error {
	var writeMu sync.Mutex
	write := func(msg proto.WSMessage) error {
		writeMu.Lock()
		defer writeMu.Unlock()
		return writeWS(conn, msg)
	}
	go n.statusLoop(ctx, write)
	for {
		var msg proto.WSMessage
		if err := readWS(ctx, conn, &msg); err != nil {
			return err
		}
		switch msg.Type {
		case "lease_update":
			n.applyLease(msg)
		case "call":
			go func(msg proto.WSMessage) {
				if err := write(n.handleCall(msg)); err != nil {
					proto.Log(msg.CallID, msg.LeaseID, n.cfg.Device, "call_result write: "+err.Error())
				}
			}(msg)
		}
	}
}

func (n *Node) handleCall(msg proto.WSMessage) proto.WSMessage {
	env := &callEnv{
		CallID:     msg.CallID,
		DispatchID: msg.DispatchID,
		LeaseID:    msg.LeaseID,
		Device:     n.cfg.Device,
		Resource:   msg.Resource,
		Tool:       msg.Tool,
		Params:     msg.Params,
		n:          n,
	}
	if err := n.checkDeviceReady(); err != nil {
		return callFailed(env, err)
	}
	bound, err := bindDesktopSession(env.Resource, env.Params, env.LeaseID)
	if err != nil {
		return callFailed(env, err)
	}
	env.Params = bound
	proto.Log(env.CallID, env.LeaseID, env.Device, "invoke "+env.Tool)
	if err := n.pipe.run(env); err != nil {
		var pe *partialError
		if errors.As(err, &pe) {
			proto.Log(env.CallID, env.LeaseID, env.Device, "partial: "+strings.Join(pe.Missing, ","))
			return proto.WSMessage{
				Type:       "call_result",
				CallID:     env.CallID,
				DispatchID: env.DispatchID,
				Status:     proto.PARTIAL,
				Result:     pe.Result,
				Error:      "PARTIAL: " + strings.Join(pe.Missing, ","),
			}
		}
		return callFailed(env, err)
	}
	result := env.Result
	if len(result) > proto.ResultFileThreshold {
		ref, err := n.uploadLargeResult(env, result)
		if err != nil {
			code := proto.INTERNAL
			var perr *proto.Error
			if errors.As(err, &perr) {
				code = perr.Code
			}
			proto.Log(env.CallID, env.LeaseID, env.Device, "large result upload failed: "+code)
			return proto.WSMessage{
				Type:       "call_result",
				CallID:     env.CallID,
				DispatchID: env.DispatchID,
				Status:     proto.PARTIAL,
				Error:      "PARTIAL: result (" + code + ")",
			}
		}
		result = ref
	}
	return proto.WSMessage{
		Type:       "call_result",
		CallID:     env.CallID,
		DispatchID: env.DispatchID,
		Status:     proto.CallSucceeded,
		Result:     result,
	}
}

func callFailed(env *callEnv, err error) proto.WSMessage {
	text := proto.INTERNAL
	var pe *proto.Error
	if errors.As(err, &pe) {
		// 结构化错误原文（CODE: message）原样回给调用方，不进日志
		text = pe.Error()
	}
	return proto.WSMessage{
		Type:       "call_result",
		CallID:     env.CallID,
		DispatchID: env.DispatchID,
		Status:     proto.CallFailed,
		Error:      text,
	}
}

func (n *Node) applyLease(msg proto.WSMessage) {
	if msg.Lease == nil {
		return
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if msg.Op == "release" {
		delete(n.leases, msg.Lease.ID)
		return
	}
	n.leases[msg.Lease.ID] = *msg.Lease
}

func (n *Node) resetLeases() {
	n.mu.Lock()
	n.leases = make(map[string]proto.LeaseWire)
	n.mu.Unlock()
}

func (n *Node) lookupLease(id string) (proto.LeaseWire, bool) {
	n.mu.Lock()
	defer n.mu.Unlock()
	l, ok := n.leases[id]
	return l, ok
}

func (n *Node) invoker(resource string) (Invoker, bool) {
	n.mu.Lock()
	defer n.mu.Unlock()
	inv, ok := n.inv[resource]
	return inv, ok
}

func writeWS(conn *websocket.Conn, msg proto.WSMessage) error {
	b, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	if len(b) > proto.MaxWSMessage {
		return proto.NewError(proto.BAD_REQUEST, "websocket message exceeds 16MiB")
	}
	return conn.Write(context.Background(), websocket.MessageText, b)
}

func readWS(ctx context.Context, conn *websocket.Conn, msg *proto.WSMessage) error {
	typ, data, err := conn.Read(ctx)
	if err != nil {
		return err
	}
	if typ != websocket.MessageText {
		return proto.NewError(proto.BAD_REQUEST, "text websocket message required")
	}
	return json.Unmarshal(data, msg)
}

func toWS(httpURL, path string) (string, error) {
	u, err := url.Parse(httpURL)
	if err != nil {
		return "", err
	}
	switch u.Scheme {
	case "http":
		u.Scheme = "ws"
	case "https":
		u.Scheme = "wss"
	default:
		return "", fmt.Errorf("unsupported gateway scheme %s", u.Scheme)
	}
	u.Path = path
	u.RawQuery = ""
	u.Fragment = ""
	return u.String(), nil
}

func Run(gatewayURL, token, device, dataDir string, enableEcho bool) error {
	n, err := New(Config{
		GatewayURL: gatewayURL,
		Token:      token,
		Device:     device,
		DataDir:    dataDir,
		EnableEcho: enableEcho,
	})
	if err != nil {
		return err
	}
	return n.Run(context.Background())
}
