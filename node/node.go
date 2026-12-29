package node

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/zlxlabs/agent-remote-use/internal/tlspin"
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
	// GatewayPin 是可选的网关公钥指纹（sha256:<64 hex>）。非空时 HTTP 与
	// WebSocket 共用同一个只认该指纹的 transport（tlspin.PinnedHTTPClient）。
	GatewayPin string
	// AllowExec 是设备配置允许的 exec 能力（node run --allow-exec）。
	// 未允许时不注册 exec 适配器，authorize 报 CAPABILITY_DENIED。
	AllowExec bool
	// AllowFS 是设备配置允许的 fs 伴随资源（node run --allow-fs）；FSRoots
	// 非空时把 fs 路径限制在指定根目录列表内，留空允许设备全部可达路径。
	AllowFS       bool
	FSRoots       []string
	LegacyFSRoots []string
	// Decls 是节点已挂载适配器的纯声明数据，回收中止分支据此判断动作。
	Decls []proto.AdapterDecl
	// DrainTimeout 回收等待在途调用的上限（生产 30 秒）；AbortGrace 是
	// close_session 后的追加等待（生产 5 秒）；ResultCacheTTL 是待发结果
	// 的寿命（生产 5 分钟）。零值取生产默认，测试可注入。
	DrainTimeout   time.Duration
	AbortGrace     time.Duration
	ResultCacheTTL time.Duration
	// Now 返回当前时间；倒计时锚定用它，测试注入可控时钟。
	Now func() time.Time
}

type Node struct {
	cfg       Config
	bootID    string
	pipe      *pipeline
	version   string
	startedAt time.Time

	mu     sync.Mutex
	leases map[string]*leaseEntry
	inv    map[string]Invoker

	// opsMu 实现设计要求：节点启动上游与进入回收用同一把锁互斥。
	opsMu             sync.Mutex
	inflight          map[string]*inflightCall
	reclaiming        map[string]*reclaimScope             // 回收窗口的准入封锁范围，受 opsMu 保护
	pendingCalls      map[string]pendingCall               // 收帧到在途登记之间，受 opsMu 保护
	reclaimActive     map[string]*reclaimRound             // 本轮回收或清理持有的资源，受 opsMu 保护
	reclaimStragglers map[string]map[<-chan error]struct{} // 超时且尚未排空，受 opsMu 保护
	reclaimPause      func(leaseID string)                 // 测试在占位之后挂住本轮；生产为 nil

	// lastLeaseSeq 是本会话已见的最大租约更新序号；旧序号丢弃（grant 与
	// release 可能因锁外写乱序到达）。resetLeases 在新会话清零。
	lastLeaseSeq int64
	// readinessSeq 是本进程内就绪/回收判定序号，New 时从 0 起。
	readinessSeq    int64
	readinessNotify chan struct{}
	// readinessMu 保护每资源最近的就绪观测与是否需周期探活的标记。
	readinessMu     sync.Mutex
	readinessStates map[string]resourceReadinessState

	// adapterEventNotify 通知 writer 队列有新事件（cap 1，非阻塞通知）；
	// adapterPending 是跨会话保留的资源丢失事件队列：WS 写失败时事件留在
	// 队首等重连后按原序补发，生产者永不阻塞（eventsMu 保护）。
	eventsMu           sync.Mutex
	adapterEventNotify chan struct{}
	adapterPending     []proto.WSMessage

	// resultPending 跨会话保留，只有网关确认可以移除结果。
	resultsMu     sync.Mutex
	receivedCalls map[string]struct{} // 已收调用帧到结果入队之间；不随租约或会话清理。
	resultPending []*cachedResult
	resultNotify  chan struct{}

	permissionGuideMu           sync.Mutex
	permissionGuideProgress     permissionGuideProgress
	permissionGuideRequestOnce  sync.Once
	permissionGuideStartRequest func(context.Context)

	httpClient   *http.Client
	fetchTimeout time.Duration
	fetchBuf     int
	fileMu       sync.Mutex
	fileCache    map[string]map[string]*cachedFile
	fileInFlight map[string]*fileFlight
}

// leaseEntry 是节点侧的租约记录：线格式 + 本地单调倒计时锚点。
// 收到推送时以本地时间锚定剩余秒数，调用校验用本地单调时钟，避开时钟偏差。
type leaseEntry struct {
	wire      proto.LeaseWire
	expiry    time.Time
	completed map[string]struct{} // 受 n.mu 保护；续租保留，租约移除时销毁。
}

func New(cfg Config) (*Node, error) {
	if cfg.AllowFS {
		if len(cfg.LegacyFSRoots) > 0 {
			proto.Log("-", "-", cfg.Device, "node.json fs_roots is deprecated; move it to "+filepath.Join(cfg.DataDir, "fs.json"))
		}
		roots, err := resolveFSRoots(cfg.DataDir, cfg.LegacyFSRoots, cfg.FSRoots)
		if err != nil {
			return nil, err
		}
		cfg.FSRoots = roots
	}
	if cfg.GatewayURL == "" || cfg.Token == "" || cfg.Device == "" {
		return nil, proto.NewError(proto.BAD_REQUEST, "node run requires --gateway, --token and --device")
	}
	// HTTP 与 WebSocket 共用同一 transport：pin 非空时只认指纹；pin 与 URL
	// 不兼容（如 pin + http://）在构造期报错，启动失败，不发任何请求。
	httpClient, err := tlspin.PinnedHTTPClient(cfg.GatewayURL, cfg.GatewayPin, 0)
	if err != nil {
		return nil, err
	}
	boot, err := proto.NewID("boot_")
	if err != nil {
		return nil, err
	}
	n := &Node{
		cfg:                cfg,
		startedAt:          time.Now(),
		bootID:             boot,
		pipe:               defaultPipeline(),
		version:            cfg.ProtocolVersion,
		leases:             make(map[string]*leaseEntry),
		inv:                make(map[string]Invoker),
		inflight:           make(map[string]*inflightCall),
		reclaiming:         make(map[string]*reclaimScope),
		reclaimActive:      make(map[string]*reclaimRound),
		pendingCalls:       make(map[string]pendingCall),
		receivedCalls:      make(map[string]struct{}),
		resultNotify:       make(chan struct{}, 1),
		httpClient:         httpClient,
		fetchTimeout:       proto.FileFetchTimeout,
		fetchBuf:           32 << 10,
		fileCache:          make(map[string]map[string]*cachedFile),
		fileInFlight:       make(map[string]*fileFlight),
		adapterEventNotify: make(chan struct{}, 1),
		readinessStates:    make(map[string]resourceReadinessState),
		readinessNotify:    make(chan struct{}, 1),
	}
	n.permissionGuideStartRequest = n.maybeRequestPermissionGuide
	if n.version == "" {
		n.version = proto.ProtocolVersion
	}
	for k, v := range cfg.Adapters {
		n.inv[k] = v
	}
	if cfg.EnableEcho {
		n.inv["echo"] = adapterFactories["echo"](cfg.DataDir)
	}
	// D2 的 exec 与 #11 的 desktop 都经 attacher 注册表挂载（适配器生命周期）。
	if err := attachRegisteredAdapters(n); err != nil {
		return nil, err
	}
	for _, decl := range declarationsOf(n.inv) {
		found := false
		for _, existing := range n.cfg.Decls {
			if existing.Resource == decl.Resource {
				found = true
				break
			}
		}
		if !found {
			n.cfg.Decls = append(n.cfg.Decls, decl)
		}
	}
	return n, nil
}

func (n *Node) now() time.Time {
	if n.cfg.Now != nil {
		return n.cfg.Now()
	}
	return time.Now()
}

func (n *Node) Run(ctx context.Context) (runErr error) {
	if n.cfg.DataDir != "" {
		if err := os.MkdirAll(n.cfg.DataDir, 0o700); err != nil {
			return err
		}
	}
	if err := n.startAdapters(); err != nil {
		return err
	}
	defer func() {
		// 仅清理真失败才 Join：纯 Canceled 保持原值供 CLI 精确比较（#303）。
		if closeErr := n.closeAdapters(); closeErr != nil {
			runErr = errors.Join(runErr, closeErr)
		}
	}()
	// Mac 授权纯观察可在启动时开始；请求与设置页推迟到首次 hello_ok。
	n.maybeStartPermissionGuide(ctx)
	originalConnected := n.cfg.Connected
	connected := make(chan struct{}, 1)
	n.cfg.Connected = connected
	defer func() { n.cfg.Connected = originalConnected }()
	var reconnect reconnectState
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		result := make(chan error, 1)
		go func() { result <- n.session(ctx) }()
		var err error
		select {
		case <-connected:
			reconnect = reconnectState{}
			if originalConnected != nil {
				select {
				case originalConnected <- struct{}{}:
				default:
				}
			}
			err = <-result
		case err = <-result:
			// hello_ok and session termination can both be ready here.
			select {
			case <-connected:
				reconnect = reconnectState{}
				if originalConnected != nil {
					select {
					case originalConnected <- struct{}{}:
					default:
					}
				}
			default:
			}
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if proto.Is(err, proto.VERSION_MISMATCH) || proto.Is(err, proto.GATEWAY_PIN_MISMATCH) || proto.Is(err, proto.UNAUTHORIZED) {
			// 版本/pin 不匹配与真实网关认证拒绝：重连无益，直接退出。
			return err
		}
		reconnect.log(n.cfg.Device, err, time.Now())
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(reconnect.nextDelay()):
		}
	}
}

func (n *Node) session(ctx context.Context) error {
	var writeMu sync.Mutex
	wsURL, err := toWS(n.cfg.GatewayURL, "/v1/node/ws")
	if err != nil {
		return err
	}
	header := http.Header{}
	header.Set("Authorization", "Bearer "+n.cfg.Token)
	// WebSocket 拨号复用 n.httpClient（pinned transport）；coder/websocket
	// 的 dial 走 DialOptions.HTTPClient.Do，pin 校验对 wss 生效。
	conn, resp, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{HTTPHeader: header, HTTPClient: n.httpClient})
	if err != nil {
		return websocketAuthenticationRejected(resp, err)
	}
	conn.SetReadLimit(proto.MaxWSMessage)
	defer conn.Close(websocket.StatusNormalClosure, "")

	seq := n.nextReadinessSeq()
	hello := proto.WSMessage{
		Type:                "hello",
		ProtocolVersion:     n.version,
		Device:              n.cfg.Device,
		BootID:              n.bootID,
		ResourceAdapters:    resourceAdaptersOf(n.inv),
		AdapterDigests:      resourceDigestsOf(n.inv),
		ResourceReadiness:   n.collectReadiness(seq, n.evaluate().Status == proto.DeviceOnline),
		InflightDispatchIDs: n.unfinishedDispatchIDs(),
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
		if reply.ProtocolVersion != n.version {
			return proto.NewError(proto.VERSION_MISMATCH, "gateway hello_ok protocol version differs from node")
		}
		n.trackPendingReadiness(reply.ResourceReadiness)
		n.permissionGuideRequestOnce.Do(func() { n.permissionGuideStartRequest(ctx) })
		n.resetLeases()
		write := func(msg proto.WSMessage) error {
			writeMu.Lock()
			defer writeMu.Unlock()
			return writeWS(conn, msg)
		}
		if n.cfg.Connected != nil {
			select {
			case n.cfg.Connected <- struct{}{}:
			default:
			}
		}
		proto.Log("-", "-", n.cfg.Device, "connected boot_id="+n.bootID)
		return n.serve(ctx, conn, write)
	case "hello_reject":
		return proto.NewError(proto.VERSION_MISMATCH, reply.Reason)
	default:
		return proto.NewError(proto.BAD_REQUEST, "unexpected hello reply")
	}
}

func (n *Node) serve(ctx context.Context, conn *websocket.Conn, write func(proto.WSMessage) error) error {
	sessionCtx, cancelSession := context.WithCancelCause(ctx)
	resultsDone := make(chan struct{})
	go func() {
		defer close(resultsDone)
		if err := n.writeResults(sessionCtx, write); err != nil {
			cancelSession(err)
		}
	}()
	eventsDone := make(chan struct{})
	go func() {
		defer close(eventsDone)
		n.writeAdapterEvents(sessionCtx, write)
	}()
	statusDone := make(chan struct{})
	go func() {
		defer close(statusDone)
		n.statusLoop(sessionCtx, write)
	}()
	defer func() {
		cancelSession(nil)
		// 读循环退出后关闭连接，解除可能仍在进行的写，再交出发送权。
		_ = conn.CloseNow()
		<-resultsDone
		<-eventsDone
		<-statusDone
		n.opsMu.Lock()
		n.clearPendingCallsLocked("")
		n.opsMu.Unlock()
	}()
	for {
		var msg proto.WSMessage
		if err := readWS(sessionCtx, conn, &msg); err != nil {
			if cause := context.Cause(sessionCtx); cause != nil {
				return cause
			}
			return err
		}
		switch msg.Type {
		case proto.WSLeaseUpdate:
			n.applyLease(msg)
		case "call":
			if err := n.reserveCallFrame(msg); err != nil {
				return err
			}
			n.resultsMu.Lock()
			n.receivedCalls[msg.DispatchID] = struct{}{}
			n.resultsMu.Unlock()
			go func(msg proto.WSMessage) {
				n.cacheResult(n.handleCall(msg))
			}(msg)
		case proto.WSCallResultAck:
			n.ackCallResult(msg.DispatchID)
		case proto.WSCallCancel:
			if err := n.handleCallCancel(msg); err != nil {
				return err
			}
		case proto.WSReclaim:
			go n.runReclaim(msg, write)
		case proto.WSReclaimClear:
			go n.runClear(msg, write)
		}
	}
}

func (n *Node) handleCall(msg proto.WSMessage) proto.WSMessage {
	// 在途注销覆盖普通产物和大结果上传；authorize 前失败也清除收帧登记。
	defer n.finishInflight(msg.DispatchID)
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
	if err := n.checkDeviceReady(env.Resource); err != nil {
		return callFailed(env, err)
	}
	if inv, ok := n.invoker(env.Resource); ok {
		bound, err := bindSession(inv, env.Resource, env.Params, env.LeaseID)
		if err != nil {
			return callFailed(env, err)
		}
		env.Params = bound
	}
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
			// 大结果存储失败不丢结果：不超过 WS 单条上限时随 PARTIAL 内联
			// 返回给调用方并写明原因（结果未落网关文件存储）；超过上限时
			// 只报结果未保留。不重试。
			msg := proto.WSMessage{
				Type:       "call_result",
				CallID:     env.CallID,
				DispatchID: env.DispatchID,
				Status:     proto.PARTIAL,
				Error:      "PARTIAL: result not retained (" + code + ")",
			}
			inline := msg
			inline.Result = result
			inline.Error += "; inline attached"
			// 给重连时可能增加的过期标记也留足空间。
			inline.ResultExpired = true
			if _, err := marshalWSMessage(inline); err == nil {
				inline.ResultExpired = false
				return inline
			}
			return msg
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
	} else if err != nil {
		// 非结构化错误不丢原因（PR #9 收口）：原文跟在 INTERNAL 之后。
		text = proto.INTERNAL + ": " + err.Error()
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
	if msg.Lease.Seq > 0 {
		if msg.Lease.Seq <= n.lastLeaseSeq {
			last := n.lastLeaseSeq
			n.mu.Unlock()
			proto.Log("-", msg.Lease.ID, n.cfg.Device, fmt.Sprintf("stale lease_update seq=%d last=%d op=%s dropped", msg.Lease.Seq, last, msg.Op))
			return
		}
		n.lastLeaseSeq = msg.Lease.Seq
	}
	if msg.Op == "release" {
		delete(n.leases, msg.Lease.ID)
		n.mu.Unlock()
		n.opsMu.Lock()
		n.clearPendingCallsLocked(msg.Lease.ID)
		n.opsMu.Unlock()
		n.releaseLeaseObservers(msg.Lease.ID, nil)
		return
	}
	var countdown time.Duration
	switch {
	case msg.Lease.RemainingMillis > 0:
		countdown = time.Duration(msg.Lease.RemainingMillis) * time.Millisecond
	case msg.Lease.RemainingSeconds > 0:
		countdown = time.Duration(msg.Lease.RemainingSeconds) * time.Second
	}
	// Anchor the countdown to receipt, not to the gateway's clock. Zero (or an
	// omitted v5 field) is already expired, never an unbounded grant.
	entry := &leaseEntry{
		wire:   *msg.Lease,
		expiry: n.now().Add(countdown),
	}
	if old := n.leases[msg.Lease.ID]; old != nil {
		entry.completed = old.completed
	}
	n.leases[msg.Lease.ID] = entry
	n.mu.Unlock()
	n.observeLease(msg.Lease.ID, wireResources(msg.Lease))
}

func (n *Node) writeAdapterEvents(ctx context.Context, write func(proto.WSMessage) error) {
	for {
		msg, ok := n.nextAdapterEvent(ctx)
		if !ok {
			return
		}
		if err := write(msg); err != nil {
			proto.Log("-", msg.LeaseID, n.cfg.Device, "resource_lost write: "+err.Error())
			// 写失败：事件放回队首，留到重连后按原序补发。
			n.eventsMu.Lock()
			n.adapterPending = append([]proto.WSMessage{msg}, n.adapterPending...)
			n.eventsMu.Unlock()
			return
		}
	}
}

// nextAdapterEvent 取下一笔待发事件：先补发保留队列，再等新事件；
// ctx 取消时返回 false（随会话结束）。
func (n *Node) nextAdapterEvent(ctx context.Context) (proto.WSMessage, bool) {
	for {
		n.eventsMu.Lock()
		if len(n.adapterPending) > 0 {
			msg := n.adapterPending[0]
			n.adapterPending = n.adapterPending[1:]
			n.eventsMu.Unlock()
			return msg, true
		}
		n.eventsMu.Unlock()
		select {
		case <-ctx.Done():
			return proto.WSMessage{}, false
		case <-n.adapterEventNotify:
		}
	}
}

// reportResourceLost queues an event without blocking the adapter's monitor.
func (n *Node) reportResourceLost(resource, leaseID string) {
	msg := proto.WSMessage{Type: proto.WSResourceLost, Device: n.cfg.Device, Resource: resource, LeaseID: leaseID}
	n.eventsMu.Lock()
	n.adapterPending = append(n.adapterPending, msg)
	n.eventsMu.Unlock()
	select {
	case n.adapterEventNotify <- struct{}{}:
	default:
	}
}

func (n *Node) resetLeases() {
	n.mu.Lock()
	n.lastLeaseSeq = 0
	n.leases = make(map[string]*leaseEntry)
	n.mu.Unlock()
}

func (n *Node) lookupLease(id string) (*leaseEntry, bool) {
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
	b, err := marshalWSMessage(msg)
	if err != nil {
		return err
	}
	return conn.Write(context.Background(), websocket.MessageText, b)
}

func marshalWSMessage(msg proto.WSMessage) ([]byte, error) {
	b, err := json.Marshal(msg)
	if err != nil {
		return nil, err
	}
	if len(b) > proto.MaxWSMessage {
		return nil, proto.NewError(proto.BAD_REQUEST, "websocket message exceeds 16MiB")
	}
	return b, nil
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

// websocketAuthenticationRejected 只把真实网关的 HTTP 401 + UNAUTHORIZED JSON
// 提升为终止错误；裸 401、非 JSON、非 UNAUTHORIZED、网络/pin 错误保持原样。
func websocketAuthenticationRejected(resp *http.Response, dialErr error) error {
	if dialErr == nil || resp == nil || resp.Body == nil || resp.StatusCode != http.StatusUnauthorized {
		return dialErr
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil || resp.ContentLength > int64(len(body)) || (len(body) >= 1024 && resp.ContentLength < 0) {
		return dialErr
	}
	var pe proto.Error
	if json.Unmarshal(body, &pe) != nil || pe.Code != proto.UNAUTHORIZED {
		return dialErr
	}
	return &pe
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
