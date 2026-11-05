package gateway

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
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
}

type Gateway struct {
	db    *sql.DB
	clock lease.Clock
	dir   string

	mu    sync.Mutex
	conns map[string]*wsSession

	decls []proto.AdapterDecl

	// 租约排队（lease_queue.go）与心跳/清扫停止信号（lease_recover.go）。
	queue     []*queueEntry
	heartStop chan struct{}
	sweepStop chan struct{}

	// leaseSeqs 是每设备会话内单调递增的租约更新序号（hello 时清零，
	// 节点新会话 resetLeases 同步清零）；callTimeout 是服务端调用超时
	// （调用语义默认 60 秒，ARU_CALL_TIMEOUT 秒可覆盖，供部署与 e2e 调整）。
	leaseSeqs   map[string]int64
	callTimeout time.Duration
}

func hashToken(token string) string {
	s := sha256.Sum256([]byte(token))
	return hex.EncodeToString(s[:])
}

// callTimeoutFromEnv 读 ARU_CALL_TIMEOUT（秒）作为服务端调用超时；
// 未设置时用调用语义默认 60 秒；已设置但非法（非整数或非正数）返回错误，
// 网关启动失败——不做静默回退。
func callTimeoutFromEnv() (time.Duration, error) {
	if v := os.Getenv("ARU_CALL_TIMEOUT"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n <= 0 {
			return 0, proto.NewError(proto.BAD_REQUEST, "ARU_CALL_TIMEOUT must be a positive integer of seconds, got "+v)
		}
		return time.Duration(n) * time.Second, nil
	}
	return 60 * time.Second, nil
}

func Open(dataDir string, clock lease.Clock) (*Gateway, error) {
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
	// PRAGMA 经 DSN 参数下发：database/sql 连接池的每条新连接都会应用；
	// 单独 Exec 只作用于首条连接，并发写（心跳/清扫）会立即 SQLITE_BUSY。
	db, err := sql.Open("sqlite", "file:"+dbPath+"?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=foreign_keys(ON)")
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
	g := &Gateway{
		db:          db,
		clock:       clock,
		dir:         dataDir,
		conns:       make(map[string]*wsSession),
		decls:       append([]proto.AdapterDecl(nil), declRegistry...),
		leaseSeqs:   make(map[string]int64),
		callTimeout: callTimeout,
	}
	// 停机顺延必须在服务可用前完成；心跳与过期清扫随后启动。
	g.recoverLeases()
	g.startHeartbeat()
	g.startSweeper()
	return g, nil
}

func (g *Gateway) Close() error {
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
	return mux
}

func Init(dataDir string) (string, error) {
	g, err := Open(dataDir, lease.SystemClock{})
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

func Run(listen, dataDir string) error {
	if listen == "" || dataDir == "" {
		return proto.NewError(proto.BAD_REQUEST, "gateway run requires --listen and --data-dir")
	}
	g, err := Open(dataDir, lease.SystemClock{})
	if err != nil {
		return err
	}
	defer g.Close()
	ln, err := net.Listen("tcp", listen)
	if err != nil {
		return err
	}
	proto.Log("-", "-", "-", "listening on "+ln.Addr().String())
	return http.Serve(ln, g.Handler())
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
		case proto.BUSY, proto.CALL_ID_CONFLICT, proto.LEASE_EXPIRED:
			status = http.StatusConflict
		case proto.NOT_FOUND, proto.NO_MATCH:
			status = http.StatusNotFound
		case proto.DEVICE_UNAVAILABLE:
			status = http.StatusServiceUnavailable
		case proto.INTERNAL:
			status = http.StatusInternalServerError
		}
		writeJSON(w, status, pe)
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

func (g *Gateway) knownAction(resource, tool string) bool {
	for _, d := range g.decls {
		if d.Resource != resource {
			continue
		}
		for _, a := range d.Actions {
			if a.Name == tool {
				return true
			}
		}
	}
	return false
}

func (g *Gateway) Disconnect(device string) {
	g.mu.Lock()
	s := g.conns[device]
	g.mu.Unlock()
	if s != nil {
		s.close("disconnect")
	}
}
