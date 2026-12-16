package gateway

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/zlxlabs/agent-remote-use/lease"
	"github.com/zlxlabs/agent-remote-use/proto"

	_ "modernc.org/sqlite"
)

type identity struct {
	tokenID string
	kind    string
	user    string
	device  string
	// capabilities 是令牌声明的非默认能力（raw/exec，逗号分隔）；
	// ui 隐含存在。能力闸见 capability.go。
	capabilities string
}

// sqliteDSN 构造带连接级 pragma 的 DSN。pragma 放在连接串里（而不是 Open 后
// db.Exec）才能让连接池里每条新连接都生效：否则后开的连接没有 busy_timeout，
// 与后台清扫并发时直接 SQLITE_BUSY（PR #8 run 42045026503）。
// _txlock=immediate 让事务以 BEGIN IMMEDIATE 开始，避免读后写升级锁在
// busy_timeout 之外直接失败。
// 路径转成绝对路径（保持相对路径相对进程 cwd 的语义）后按 file URI 编码：
// 空格转 %20，Windows 盘符转正斜杠并补前导斜杠（file:///C:/...，SQLite 按
// URI 规范解码回原路径）。
func sqliteDSN(path string) string {
	if len(path) >= 2 && path[1] == ':' && isASCIILetter(path[0]) {
		path = "/" + strings.ReplaceAll(path, "\\", "/")
	} else if abs, err := filepath.Abs(path); err == nil {
		path = abs
	}
	p := filepath.ToSlash(path)
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	u := url.URL{
		Scheme:   "file",
		Path:     p,
		RawQuery: "_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(ON)&_txlock=immediate",
	}
	return u.String()
}

func isASCIILetter(b byte) bool {
	return (b >= 'A' && b <= 'Z') || (b >= 'a' && b <= 'z')
}

type Gateway struct {
	db    *sql.DB
	clock lease.Clock
	dir   string

	storageLimit int64
	// auditKey 是审计 HMAC 的网关密钥（--secret-arg 只记 HMAC），
	// Open 时从 gateway_state 加载或生成。
	auditKey []byte

	mu               sync.Mutex
	reservedBytes    int64
	inFlightFiles    map[string]int64
	conns            map[string]*wsSession
	callWaiters      map[string]chan proto.WSMessage // 按 dispatch ID 登记，不随会话替换；受 mu 保护。
	callWatched      chan string                     // 测试暂停点：等待者已登记。
	beforeResultSend func()                          // 测试暂停点：已找到等待者，尚未交付。
	resourceAdapters map[string]map[string]string
	desktopOnly      map[string]bool
	// reclaimInFlight 是每设备已下发、未收到终态的回收/重验资源
	// （resource -> ReclaimID）。draining 状态行只表达互斥，不表达回收是否还在
	// 跑：部分归还不置 reclaim_pending，设备状态上报的重验与 admin clear 若只
	// 看状态行，会把回收进行中的资源当成设备故障停住的资源重新下发清理，
	// 节点侧旧清理会杀掉已放回的新实例（真机互斥被打破）。登记在 sess.write
	// 前建立，结果到达或连接断开时解除。
	reclaimInFlight map[string]map[string]string

	decls []proto.AdapterDecl

	// 租约排队（lease_queue.go）与心跳/清扫停止信号（lease_recover.go）。
	queue     []*queueEntry
	heartStop chan struct{}
	sweepStop chan struct{}

	alertStop   chan struct{}
	alertDone   chan struct{}
	alertCancel context.CancelFunc
	alertMu     sync.Mutex
	alerted     map[alertKey]alertedResource
	alertURL    string

	// leaseSeqs 是每设备会话内单调递增的租约更新序号（hello 时清零，
	// 节点新会话 resetLeases 同步清零）；callTimeout 是服务端调用超时
	// （调用语义默认 60 秒，ARU_CALL_TIMEOUT 秒可覆盖，供部署与 e2e 调整）。
	leaseSeqs   map[string]int64
	callTimeout time.Duration

	// readiness 记住每设备当前 boot 与资源就绪序号；只在同一次节点启动内比较。
	readiness readinessGate
}

func hashToken(token string) string {
	s := sha256.Sum256([]byte(token))
	return hex.EncodeToString(s[:])
}

// callTimeoutFromEnv 读 ARU_CALL_TIMEOUT（秒）作为服务端调用超时；
// 未设置时用调用语义默认 60 秒；已设置但非法或超过服务端上限返回错误，
// 网关启动失败——不做静默回退。
func callTimeoutFromEnv() (time.Duration, error) {
	if v := os.Getenv("ARU_CALL_TIMEOUT"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n <= 0 || time.Duration(n) > proto.MaxCallTimeout/time.Second {
			return 0, proto.NewError(proto.BAD_REQUEST, "ARU_CALL_TIMEOUT must be a positive integer within the supported limit, got "+v)
		}
		return time.Duration(n) * time.Second, nil
	}
	return 60 * time.Second, nil
}

// openStore 打开网关存储并执行迁移，不执行服务进程启动恢复或启动后台任务。
func openStore(dataDir string, clock lease.Clock) (*Gateway, error) {
	if dataDir == "" {
		return nil, proto.NewError(proto.BAD_REQUEST, "data-dir required")
	}
	if clock == nil {
		clock = lease.SystemClock{}
	}
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return nil, err
	}
	dbPath := filepath.Join(dataDir, "aru.db")
	db, err := sql.Open("sqlite", sqliteDSN(dbPath))
	if err != nil {
		return nil, err
	}
	if err := migrate(db); err != nil {
		_ = db.Close()
		return nil, err
	}
	callTimeout, err := callTimeoutFromEnv()
	if err != nil {
		_ = db.Close()
		return nil, err
	}
	alertURL, err := alertWebhookFromEnv()
	if err != nil {
		_ = db.Close()
		return nil, err
	}
	g := &Gateway{
		db:               db,
		clock:            clock,
		dir:              dataDir,
		storageLimit:     proto.DefaultStorageLimit,
		inFlightFiles:    make(map[string]int64),
		conns:            make(map[string]*wsSession),
		resourceAdapters: make(map[string]map[string]string),
		desktopOnly:      make(map[string]bool),
		reclaimInFlight:  make(map[string]map[string]string),
		decls:            append([]proto.AdapterDecl(nil), declRegistry...),
		leaseSeqs:        make(map[string]int64),
		callTimeout:      callTimeout,
		readiness:        readinessGate{seq: make(map[string]int64), boot: make(map[string]string)},
		alertURL:         alertURL,
		alerted:          make(map[alertKey]alertedResource),
	}
	return g, nil
}

// Open 准备网关服务进程；CLI 只打开存储时必须使用 openStore。
func Open(dataDir string, clock lease.Clock) (*Gateway, error) {
	g, err := openStore(dataDir, clock)
	if err != nil {
		return nil, err
	}
	// 审计密钥必须在服务可用前就绪（第一个调用就可能打码 secret）。
	if err := g.ensureAuditKey(); err != nil {
		_ = g.db.Close()
		return nil, err
	}
	// 启动时清理崩溃遗留的孤儿文件；服务与周期清扫随后启动。
	if _, err := g.cleanupExpiredFiles(g.clock.Now()); err != nil {
		_ = g.db.Close()
		return nil, err
	}
	// 停机顺延必须在服务可用前完成；心跳与过期清扫随后启动。
	g.recoverLeases()
	g.startHeartbeat()
	g.startSweeper()
	return g, nil
}

func (g *Gateway) Close() error {
	g.stopAlertScanner()
	g.stopSweeper()
	g.stopHeartbeat()
	if g.db == nil {
		return nil
	}
	return g.db.Close()
}

func (g *Gateway) Handler() http.Handler {
	mux := http.NewServeMux()
	mount(g, mux)
	mux.HandleFunc("GET /v1/node/ws", g.handleWS)
	mux.HandleFunc("GET /healthz", handleHealthz)
	return mux
}

func Init(dataDir string) (string, error) {
	g, err := openStore(dataDir, lease.SystemClock{})
	if err != nil {
		return "", err
	}
	defer g.Close()
	var n int
	if err := g.db.QueryRow(`SELECT COUNT(1) FROM tokens WHERE kind = ?`, proto.KindAdmin).Scan(&n); err != nil {
		return "", err
	}
	if n > 0 {
		return "", proto.NewError(proto.BAD_REQUEST, "gateway already initialized")
	}
	plain, rec, err := newToken(proto.KindAdmin, "", "")
	if err != nil {
		return "", err
	}
	if err := g.insertToken(rec); err != nil {
		return "", err
	}
	path := filepath.Join(dataDir, "admin.token")
	if err := os.WriteFile(path, []byte(plain+"\n"), 0o600); err != nil {
		return "", err
	}
	return plain, nil
}

// Run 起网关并阻塞到第一个 serve 错误返回。listens 是普通监听地址
// （tlsEnabled 时整体走 --tls 旧行为：全部包 TLS）；tlsListens 是迁移期
// HTTP/HTTPS 并存用的地址，一律包 TLS，复用同一 <data-dir>/tls/ 身份（#238）。
func Run(listens, tlsListens []string, dataDir string, storageLimit int64, tlsEnabled bool) error {
	if len(listens) == 0 && len(tlsListens) == 0 || dataDir == "" {
		return proto.NewError(proto.BAD_REQUEST, "gateway run requires --listen or --listen-tls, and --data-dir")
	}
	// 校验全部地址后才打开存储或绑定任何端口。空主机不等于显式通配。
	for _, addresses := range [][]string{listens, tlsListens} {
		for _, address := range addresses {
			host, _, err := net.SplitHostPort(address)
			if err != nil || host == "" {
				return proto.NewError(proto.BAD_REQUEST, fmt.Sprintf("invalid gateway listen address %q: expected host:port with a non-empty host", address))
			}
		}
	}
	listeners := make([]net.Listener, 0, len(listens)+len(tlsListens))
	pins := make([]string, 0, len(listens)+len(tlsListens))
	closeListeners := func() {
		for _, ln := range listeners {
			_ = ln.Close()
		}
	}
	defer closeListeners()
	start := func(address string, useTLS bool) error {
		ln, err := net.Listen("tcp", address)
		if err != nil {
			return err
		}
		listeners = append(listeners, ln)
		pin := ""
		if useTLS {
			ln, pin, err = tlsListener(ln, dataDir)
			if err != nil {
				return err
			}
			listeners[len(listeners)-1] = ln
		}
		pins = append(pins, pin)
		return nil
	}
	for _, address := range listens {
		if err := start(address, tlsEnabled); err != nil {
			return err
		}
	}
	for _, address := range tlsListens {
		if err := start(address, true); err != nil {
			return err
		}
	}
	g, err := Open(dataDir, lease.SystemClock{})
	if err != nil {
		return err
	}
	if storageLimit > 0 {
		g.storageLimit = storageLimit
	}
	defer g.Close()
	for i, ln := range listeners {
		if pins[i] != "" {
			// pin 是公钥指纹非机密，打进启动日志方便复制到客户端 --gateway-pin。
			proto.Log("-", "-", "-", "tls pin="+pins[i])
		}
		// 日志格式保持 "listening on <addr>"：现有 e2e 以它为就绪信号并截取地址。
		proto.Log("-", "-", "-", "listening on "+ln.Addr().String())
	}
	if g.alertURL == "" {
		proto.Log("-", "-", "-", "alert-disabled")
	} else {
		g.startAlertScanner()
	}
	serveErr := make(chan error, len(listeners))
	var wg sync.WaitGroup
	for _, ln := range listeners {
		wg.Add(1)
		go func(listener net.Listener) {
			defer wg.Done()
			serveErr <- http.Serve(listener, g.Handler())
		}(ln)
	}
	err = <-serveErr
	closeListeners()
	wg.Wait()
	return err
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		proto.Log("-", "-", "-", "write json: "+err.Error())
	}
}

func writeErr(w http.ResponseWriter, err error) {
	var pe *proto.Error
	if errors.As(err, &pe) {
		status := http.StatusBadRequest
		switch pe.Code {
		case proto.UNAUTHORIZED:
			status = http.StatusUnauthorized
		case proto.BUSY, proto.CALL_ID_CONFLICT, proto.LEASE_EXPIRED, proto.CONFLICT:
			status = http.StatusConflict
		case proto.NOT_FOUND, proto.NO_MATCH:
			status = http.StatusNotFound
		case proto.DEVICE_UNAVAILABLE:
			status = http.StatusServiceUnavailable
		case proto.INTERNAL:
			status = http.StatusInternalServerError
		case proto.STORAGE_FULL:
			status = http.StatusInsufficientStorage
		}
		writeJSON(w, status, pe)
		return
	}
	var pathErr *os.PathError
	var linkErr *os.LinkError
	if errors.As(err, &pathErr) || errors.As(err, &linkErr) {
		proto.Log("-", "-", "-", "internal path error: "+err.Error())
		writeJSON(w, http.StatusInternalServerError, proto.NewError(proto.INTERNAL, "internal storage error"))
		return
	}
	writeJSON(w, http.StatusInternalServerError, proto.NewError(proto.INTERNAL, err.Error()))
}

func readJSON(r *http.Request, v any) error {
	defer r.Body.Close()
	body, err := io.ReadAll(io.LimitReader(r.Body, proto.MaxWSMessage))
	if err != nil {
		return proto.NewError(proto.BAD_REQUEST, err.Error())
	}
	if len(body) == 0 {
		return proto.NewError(proto.BAD_REQUEST, "empty body")
	}
	if err := json.Unmarshal(body, v); err != nil {
		return proto.NewError(proto.BAD_REQUEST, err.Error())
	}
	return nil
}

func (g *Gateway) declarationFor(device, resource string) (proto.AdapterDecl, bool) {
	g.mu.Lock()
	adapterName := g.resourceAdapters[device][resource]
	g.mu.Unlock()
	if adapterName == "" {
		return proto.AdapterDecl{}, false
	}
	for _, decl := range g.decls {
		if decl.Name == adapterName && declarationResourceMatches(decl.Resource, resource) {
			return decl, true
		}
	}
	return proto.AdapterDecl{}, false
}

func (g *Gateway) validateResourceAdapters(resourceAdapters map[string]string) error {
	if _, rejected := g.filterResourceAdapters(resourceAdapters, nil); len(rejected) > 0 {
		return fmt.Errorf("%s", rejected[0].Reason)
	}
	return nil
}

// filterResourceAdapters 逐资源校验节点 hello 上报的资源适配器与声明摘要，
// 返回可参与授予的映射与被拒资源的原因。单个资源被拒只影响该资源：未知
// 适配器、资源不匹配或摘要漂移的资源不进入 accepted（无法被授予），由调用
// 方写 tool_unavailable 原因并打 resource_adapter_rejected 日志；旧节点未
// 上报摘要（键缺失或空值）时只做名称与资源模式校验，不因缺摘要拒绝。
func (g *Gateway) filterResourceAdapters(resourceAdapters, adapterDigests map[string]string) (map[string]string, []proto.ResourceReadiness) {
	resources := make([]string, 0, len(resourceAdapters))
	for resource := range resourceAdapters {
		resources = append(resources, resource)
	}
	sort.Strings(resources)
	accepted := make(map[string]string, len(resourceAdapters))
	var rejected []proto.ResourceReadiness
	for _, resource := range resources {
		decl, reason := g.declMismatchReason(resourceAdapters[resource], resource)
		if reason == "" && adapterDigests[resource] != "" {
			// 比对前把内置声明的 Resource 实例化为实际资源名：profile 化适配器
			// （webbridge/ego/agentdevice）的节点侧 Decl() 上报的就是实例名，
			// 而内置声明是模式形；资源与模式的匹配已由 declMismatchReason 单独
			// 校验，摘要核对的是其余字段是否漂移。
			decl.Resource = resource
			if adapterDigests[resource] != proto.DeclDigest(decl) {
				reason = fmt.Sprintf("adapter declaration digest mismatch for resource %q adapter %q", resource, resourceAdapters[resource])
			}
		}
		if reason != "" {
			rejected = append(rejected, proto.ResourceReadiness{Resource: resource, Ready: false, Reason: reason})
			continue
		}
		accepted[resource] = resourceAdapters[resource]
	}
	return accepted, rejected
}

// declMismatchReason 查找与 adapterName+resource 匹配的内置声明；未命中返回原因。
func (g *Gateway) declMismatchReason(adapterName, resource string) (proto.AdapterDecl, string) {
	foundName := false
	for _, decl := range g.decls {
		if decl.Name != adapterName {
			continue
		}
		foundName = true
		if declarationResourceMatches(decl.Resource, resource) {
			return decl, ""
		}
	}
	if !foundName {
		return proto.AdapterDecl{}, fmt.Sprintf("unknown adapter %q", adapterName)
	}
	return proto.AdapterDecl{}, fmt.Sprintf("resource %q does not match adapter %q", resource, adapterName)
}

func (g *Gateway) knownAction(device, resource, tool string) bool {
	decl, ok := g.declarationFor(device, resource)
	if !ok {
		return false
	}
	for _, a := range decl.Actions {
		if a.Name == tool {
			return true
		}
	}
	return false
}

func declarationResourceMatches(declared, resource string) bool {
	return lease.DeclarationMatches(declared, resource)
}

func (g *Gateway) Disconnect(device string) {
	g.mu.Lock()
	s := g.conns[device]
	g.mu.Unlock()
	if s != nil {
		s.close("disconnect")
	}
}
