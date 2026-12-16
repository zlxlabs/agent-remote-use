package webbridge

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	webbridgedecl "github.com/zlxlabs/agent-remote-use/adapter/webbridge/decl"
	"github.com/zlxlabs/agent-remote-use/proto"
)

const (
	ConfigFile       = "webbridge.json"
	sessionField     = "session"
	actionField      = "action"
	defaultHealth    = "/status"
	defaultInterval  = 5 * time.Second
	startupTimeout   = 5 * time.Second
	startupPollEvery = 25 * time.Millisecond
	maxProfileSlots  = 16
	resourcePrefix   = "browser:webbridge:"
)

func resourceName(slotName string) string { return resourcePrefix + slotName }

type Profile struct {
	Name       string   `json:"name"`
	Port       int      `json:"port"`
	Command    string   `json:"command"`
	Args       []string `json:"args,omitempty"`
	HealthPath string   `json:"health_path,omitempty"`
	Slots      *int     `json:"slots,omitempty"`
}

type Config struct {
	DataDir        string
	Profile        Profile
	Client         *http.Client
	LookupIP       func(context.Context, string, string) ([]net.IP, error)
	CheckInterval  time.Duration
	ReadyTimeout   time.Duration
	ReadyPollEvery time.Duration
	OnLost         func(resource, leaseID string)
}

type Adapter struct {
	cfg       Config
	client    *http.Client
	startMu   sync.Mutex
	mu        sync.Mutex
	cmd       *exec.Cmd
	port      int
	exited    chan struct{}
	lastError error
	sessions  map[string]struct{}
	lost      map[string]bool
	tracks    map[string]*sessionTrack
	// Missing entries are unknown. Reclaimed unsent sessions remain until process exit
	// to block late calls and allow cleanup retries.
	sent           map[string]sendState
	tabLifecycle   bool
	stop           chan struct{}
	stopped        chan struct{}
	started        bool
	startedOnce    bool
	monitorStarted bool
}

func New(cfg Config) (*Adapter, error) {
	if cfg.DataDir == "" {
		return nil, proto.NewError(proto.BAD_REQUEST, "WebBridge data-dir required")
	}
	if err := validateProfile(cfg.Profile); err != nil {
		return nil, err
	}
	if cfg.Client == nil {
		cfg.Client = &http.Client{Timeout: time.Minute}
	}
	if cfg.LookupIP == nil {
		cfg.LookupIP = net.DefaultResolver.LookupIP
	}
	if cfg.CheckInterval == 0 {
		cfg.CheckInterval = defaultInterval
	}
	if cfg.ReadyTimeout == 0 {
		cfg.ReadyTimeout = startupTimeout
	}
	if cfg.ReadyPollEvery == 0 {
		cfg.ReadyPollEvery = startupPollEvery
	}
	if cfg.Profile.HealthPath == "" {
		cfg.Profile.HealthPath = defaultHealth
	}
	return &Adapter{
		cfg:      cfg,
		client:   cfg.Client,
		sessions: make(map[string]struct{}),
		lost:     make(map[string]bool),
		tracks:   make(map[string]*sessionTrack),
		sent:     make(map[string]sendState),
		stop:     make(chan struct{}),
		stopped:  make(chan struct{}),
	}, nil
}

func LoadProfiles(dataDir string) ([]Profile, error) {
	if dataDir == "" {
		return nil, nil
	}
	configPath := filepath.Join(dataDir, ConfigFile)
	b, err := os.ReadFile(configPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("read WebBridge config: %w", err)
	}
	var cfg struct {
		Profiles []Profile `json:"profiles"`
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&cfg); err != nil {
		return nil, fmt.Errorf("decode WebBridge config: %w", err)
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return nil, proto.NewError(proto.BAD_REQUEST, "WebBridge config has trailing JSON")
	}
	if len(cfg.Profiles) == 0 {
		return nil, proto.NewError(proto.BAD_REQUEST, "WebBridge profiles required")
	}
	seen := make(map[string]bool, len(cfg.Profiles))
	ports := make(map[int]bool, len(cfg.Profiles))
	for _, p := range cfg.Profiles {
		if err := validateProfile(p); err != nil {
			return nil, err
		}
		if seen[p.Name] {
			return nil, proto.NewError(proto.BAD_REQUEST, "duplicate WebBridge profile "+p.Name)
		}
		seen[p.Name] = true
		if p.Port != 0 && ports[p.Port] {
			return nil, proto.NewError(proto.BAD_REQUEST, "duplicate WebBridge port")
		}
		if p.Port != 0 {
			ports[p.Port] = true
		}
	}
	return cfg.Profiles, nil
}

func validateProfile(p Profile) error {
	if p.Name == "" || strings.TrimSpace(p.Name) != p.Name || strings.ContainsAny(p.Name, `/\\:#`) || p.Name == "." || p.Name == ".." {
		return proto.NewError(proto.BAD_REQUEST, "invalid WebBridge profile name")
	}
	if p.Port < 0 || p.Port > 65535 {
		return proto.NewError(proto.BAD_REQUEST, "invalid WebBridge port")
	}
	if p.Command == "" {
		return proto.NewError(proto.BAD_REQUEST, "WebBridge command required")
	}
	if p.HealthPath != "" && (!strings.HasPrefix(p.HealthPath, "/") || strings.Contains(p.HealthPath, "..")) {
		return proto.NewError(proto.BAD_REQUEST, "invalid WebBridge health path")
	}
	if p.Slots != nil && (*p.Slots < 1 || *p.Slots > maxProfileSlots) {
		return proto.NewError(proto.BAD_REQUEST, "invalid WebBridge slots")
	}
	return nil
}

func (a *Adapter) Decl() proto.AdapterDecl {
	d := webbridgedecl.Declaration
	d.Resource = resourceName(a.cfg.Profile.Name)
	d.Actions = append([]proto.ActionDecl(nil), d.Actions...)
	return d
}

func BindSession(params []byte, leaseID, profile string) ([]byte, error) {
	if leaseID == "" || profile == "" {
		return nil, proto.NewError(proto.BAD_REQUEST, "lease id and profile required for WebBridge session")
	}
	var values map[string]json.RawMessage
	if len(params) == 0 || string(params) == "null" {
		values = make(map[string]json.RawMessage)
	} else if err := json.Unmarshal(params, &values); err != nil || values == nil {
		return nil, proto.NewError(proto.BAD_REQUEST, "WebBridge params must be a JSON object")
	}
	if _, ok := values[sessionField]; ok {
		return nil, proto.NewError(proto.BAD_REQUEST, "parameter not allowed: "+sessionField+" is filled by the node with the lease and profile; use device_tools to list allowed parameters")
	}
	session, err := json.Marshal(leaseID + ":" + profile)
	if err != nil {
		return nil, err
	}
	values[sessionField] = session
	return json.Marshal(values)
}

func ProfileFromResource(resource string) (string, bool) {
	profile, ok := strings.CutPrefix(resource, resourcePrefix)
	if !ok || profile == "" || strings.ContainsAny(profile, `/\\:#`) {
		return "", false
	}
	return profile, true
}

func (a *Adapter) Start() error {
	a.startMu.Lock()
	defer a.startMu.Unlock()
	a.mu.Lock()
	if a.startedOnce {
		if a.started {
			a.mu.Unlock()
			return nil
		}
		err := a.lastError
		a.mu.Unlock()
		if err != nil {
			return err
		}
		return proto.NewError(proto.TOOL_UNAVAILABLE, "WebBridge daemon unavailable")
	}
	a.startedOnce = true
	a.mu.Unlock()
	if err := a.startProcess(); err != nil {
		a.mu.Lock()
		a.lastError = err
		a.mu.Unlock()
		return err
	}
	if err := a.waitReady(); err != nil {
		_ = a.stopProcess()
		a.mu.Lock()
		a.lastError = err
		a.mu.Unlock()
		return err
	}
	a.mu.Lock()
	a.started = true
	a.lastError = nil
	a.mu.Unlock()
	a.mu.Lock()
	if !a.monitorStarted {
		a.monitorStarted = true
		go a.monitor()
	}
	a.mu.Unlock()
	return nil
}

func (a *Adapter) startProcess() error {
	if err := CheckLoopbackBinding(a.cfg.Profile.Args); err != nil {
		return err
	}
	port := a.cfg.Profile.Port
	if port == 0 {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			return proto.NewError(proto.TOOL_UNAVAILABLE, "allocate WebBridge port: "+err.Error())
		}
		port = ln.Addr().(*net.TCPAddr).Port
		if err := ln.Close(); err != nil {
			return err
		}
	}
	home := a.homePath()
	if err := os.MkdirAll(home, 0o700); err != nil {
		return proto.NewError(proto.INTERNAL, "create WebBridge HOME: "+err.Error())
	}
	args := make([]string, len(a.cfg.Profile.Args))
	for i, arg := range a.cfg.Profile.Args {
		args[i] = strings.ReplaceAll(arg, "{port}", strconv.Itoa(port))
	}
	cmd := exec.Command(a.cfg.Profile.Command, args...)
	cmd.Env = daemonEnv(os.Environ(), home, port, a.cfg.Profile.Name)
	if err := cmd.Start(); err != nil {
		return proto.NewError(proto.TOOL_UNAVAILABLE, "start WebBridge daemon: "+err.Error())
	}
	a.mu.Lock()
	a.cmd = cmd
	a.port = port
	a.exited = make(chan struct{})
	a.started = false
	a.mu.Unlock()
	go func() {
		_ = cmd.Wait()
		a.mu.Lock()
		close(a.exited)
		a.mu.Unlock()
	}()
	return nil
}

func (a *Adapter) homePath() string {
	return filepath.Join(a.cfg.DataDir, "webbridge", a.cfg.Profile.Name, "home")
}

func daemonEnv(parent []string, home string, port int, profile string) []string {
	out := make([]string, 0, len(parent)+4)
	for _, item := range parent {
		name, _, ok := strings.Cut(item, "=")
		if ok && (strings.EqualFold(name, "HOME") || strings.EqualFold(name, "USERPROFILE")) {
			continue
		}
		out = append(out, item)
	}
	return append(out,
		"HOME="+home,
		"USERPROFILE="+home,
		"ARU_WEBBRIDGE_PORT="+strconv.Itoa(port),
		"ARU_WEBBRIDGE_PROFILE="+profile,
	)
}

func (a *Adapter) waitReady() error {
	deadline := time.NewTimer(a.cfg.ReadyTimeout)
	defer deadline.Stop()
	tick := time.NewTicker(a.cfg.ReadyPollEvery)
	defer tick.Stop()
	for {
		if err := a.probeDaemon(); err == nil {
			return nil
		}
		a.mu.Lock()
		exited := a.exited
		a.mu.Unlock()
		select {
		case <-exited:
			return proto.NewError(proto.TOOL_UNAVAILABLE, "WebBridge daemon exited before health check")
		case <-deadline.C:
			return proto.NewError(proto.TOOL_UNAVAILABLE, "WebBridge daemon health check timed out")
		case <-tick.C:
		}
	}
}

type sendState uint8

const (
	unsent sendState = iota
	sentCommand
	reclaimedUnsent
)

var errExtensionDisconnected = errors.New("WebBridge extension is not connected")

func (a *Adapter) probeDaemon() error    { return a.probe(context.Background(), false) }
func (a *Adapter) probeExtension() error { return a.probe(context.Background(), true) }

// cleanupUnsentOffline skips upstream cleanup only for an explicit unsent proof.
func (a *Adapter) cleanupUnsentOffline(ctx context.Context, session string) (bool, error) {
	a.mu.Lock()
	state, known := a.sent[session]
	a.mu.Unlock()
	if known && state == reclaimedUnsent {
		return true, nil
	}
	if !known || state != unsent {
		return false, nil
	}
	if err := a.Start(); err != nil {
		return false, err
	}
	err := a.probe(ctx, true)
	if err == nil {
		return false, nil
	}
	if !errors.Is(err, errExtensionDisconnected) {
		return false, proto.NewError(proto.TOOL_UNAVAILABLE, err.Error())
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	state, known = a.sent[session]
	if known && state == reclaimedUnsent {
		return true, nil
	}
	if !known || state != unsent || a.lost[session] {
		return false, proto.NewError(proto.TOOL_UNAVAILABLE, err.Error())
	}
	a.sent[session] = reclaimedUnsent
	delete(a.sessions, session)
	delete(a.tracks, session)
	delete(a.lost, session)
	return true, nil
}

// tabLifecycleSupported 读回 probe 缓存的 capabilities.tab_lifecycle 标志：
// 支持时 close_session 需带 mode explicit（#481），旧版守护进程默认不发。
func (a *Adapter) tabLifecycleSupported() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.tabLifecycle
}

func (a *Adapter) probe(ctx context.Context, requireExtension bool) error {
	addr, err := a.address()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, addr+a.cfg.Profile.HealthPath, nil)
	if err != nil {
		return err
	}
	resp, err := a.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1025))
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK || len(body) > 1024 {
		return fmt.Errorf("WebBridge health status %d", resp.StatusCode)
	}
	var health struct {
		Running            bool `json:"running"`
		ExtensionConnected bool `json:"extension_connected"`
		Capabilities       struct {
			TabLifecycle int `json:"tab_lifecycle"`
		} `json:"capabilities"`
	}
	if err := json.Unmarshal(body, &health); err != nil {
		return err
	}
	a.mu.Lock()
	a.tabLifecycle = health.Capabilities.TabLifecycle >= 1
	a.mu.Unlock()
	if !health.Running {
		return fmt.Errorf("WebBridge daemon is not running")
	}
	if requireExtension && !health.ExtensionConnected {
		return errExtensionDisconnected
	}
	return nil
}

func (a *Adapter) address() (string, error) {
	a.mu.Lock()
	cmd := a.cmd
	exited := a.exited
	port := a.port
	a.mu.Unlock()
	if cmd == nil || cmd.Process == nil {
		return "", proto.NewError(proto.TOOL_UNAVAILABLE, "WebBridge daemon is not running")
	}
	select {
	case <-exited:
		return "", proto.NewError(proto.TOOL_UNAVAILABLE, "WebBridge daemon exited")
	default:
	}
	return "http://127.0.0.1:" + strconv.Itoa(port), nil
}

func (a *Adapter) monitor() {
	defer close(a.stopped)
	tick := time.NewTicker(a.cfg.CheckInterval)
	defer tick.Stop()
	for {
		select {
		case <-a.stop:
			return
		case <-tick.C:
		}
		select {
		case <-a.exited:
			a.mu.Lock()
			var lost []struct{ resource, leaseID string }
			for session := range a.sessions {
				if a.lost[session] {
					continue
				}
				a.lost[session] = true
				leaseID, slotName, ok := sessionParts(session, a.cfg.Profile.Name)
				if !ok {
					leaseID = strings.TrimSuffix(session, ":"+a.cfg.Profile.Name)
					slotName = a.cfg.Profile.Name
				}
				lost = append(lost, struct{ resource, leaseID string }{resourceName(slotName), leaseID})
			}
			a.started = false
			a.lastError = proto.NewError(proto.TOOL_UNAVAILABLE, "WebBridge daemon exited")
			a.mu.Unlock()
			if a.cfg.OnLost != nil {
				for _, item := range lost {
					a.cfg.OnLost(item.resource, item.leaseID)
				}
			}
			// 重启失败不退出 monitor：下一轮探活继续尝试，失败写日志，
			// 否则该 profile 永远无法恢复。OnLost 已在 startMu 外完成。
			if err := a.restartProcess(); err != nil {
				continue
			}
		default:
		}
		if err := a.probeDaemon(); err != nil {
			a.mu.Lock()
			a.lastError = proto.NewError(proto.TOOL_UNAVAILABLE, "WebBridge daemon unavailable")
			a.mu.Unlock()
			continue
		}
		a.mu.Lock()
		a.lastError = nil
		a.mu.Unlock()
	}
}

// restartProcess 在 startMu 内完成拉起与探活，让 Start/Health/Invoke 等到
// 重启定局再读 started/lastError。OnLost 必须在锁外调用，否则回收路径
// 再进 Health/Start 会死锁。Close 不持 startMu，可与重启并发。锁顺序
// startMu → mu。
func (a *Adapter) restartProcess() error {
	a.startMu.Lock()
	defer a.startMu.Unlock()
	if err := a.startProcess(); err != nil {
		proto.Log("-", "-", a.cfg.Profile.Name, "WebBridge restart failed: "+err.Error())
		a.mu.Lock()
		a.lastError = err
		a.mu.Unlock()
		return err
	}
	if err := a.waitReady(); err != nil {
		_ = a.stopProcess()
		proto.Log("-", "-", a.cfg.Profile.Name, "WebBridge restart health check failed: "+err.Error())
		a.mu.Lock()
		a.lastError = err
		a.mu.Unlock()
		return err
	}
	a.mu.Lock()
	a.started = true
	a.lastError = nil
	a.mu.Unlock()
	return nil
}

func (a *Adapter) Close() error {
	a.mu.Lock()
	monitorStarted := a.monitorStarted
	a.mu.Unlock()
	select {
	case <-a.stop:
	default:
		close(a.stop)
	}
	if monitorStarted {
		<-a.stopped
	}
	return a.stopProcess()
}

func (a *Adapter) stopProcess() error {
	a.mu.Lock()
	cmd := a.cmd
	if cmd == nil || cmd.Process == nil {
		a.mu.Unlock()
		return nil
	}
	select {
	case <-a.exited:
		a.mu.Unlock()
		return nil
	default:
	}
	process := cmd.Process
	a.mu.Unlock()
	if err := process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
		return err
	}
	<-a.exited
	return nil
}

func (a *Adapter) LeaseGranted(leaseID string) {
	a.grantSession(leaseID, a.cfg.Profile.Name)
}

func (a *Adapter) grantSession(leaseID, slotName string) {
	a.mu.Lock()
	session := leaseID + ":" + slotName
	if a.sent[session] == reclaimedUnsent {
		a.mu.Unlock()
		return
	}
	a.sessions[session] = struct{}{}
	if _, known := a.sent[session]; !known {
		a.sent[session] = unsent
	}
	a.mu.Unlock()
}

func (a *Adapter) LeaseReleased(leaseID string) {
	a.mu.Lock()
	delete(a.sessions, leaseID+":"+a.cfg.Profile.Name)
	a.mu.Unlock()
}

// postCommand 向守护进程发一次 /command 请求，session 由调用方给定
// （Invoke 的正常调用与 ClearSession 的丢失会话重发共用）。请求受 ctx 截止
// 约束；单次传输/超时错误只返回给本次调用方，不写 a.lastError——该共享字段
// 仅由守护进程生命周期与后台探活维护，单次调用失败不代表守护进程不可用
// （#465）。
func (a *Adapter) postCommand(ctx context.Context, tool string, args map[string]json.RawMessage, session string) ([]byte, error) {
	body, err := json.Marshal(struct {
		Action  string                     `json:"action"`
		Args    map[string]json.RawMessage `json:"args"`
		Session string                     `json:"session"`
	}{tool, args, session})
	if err != nil {
		return nil, err
	}
	addr, err := a.address()
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, addr+"/command", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	a.mu.Lock()
	if a.sent[session] == reclaimedUnsent {
		a.mu.Unlock()
		return nil, proto.NewError(proto.LEASE_EXPIRED, "WebBridge session already reclaimed")
	}
	a.sent[session] = sentCommand
	a.mu.Unlock()
	resp, err := a.client.Do(req)
	if err != nil {
		return nil, proto.NewError(proto.TOOL_UNAVAILABLE, "WebBridge command failed")
	}
	defer resp.Body.Close()
	result, err := io.ReadAll(io.LimitReader(resp.Body, proto.MaxWSMessage+1))
	if err != nil {
		return nil, proto.NewError(proto.INTERNAL, "read WebBridge response: "+err.Error())
	}
	if len(result) > proto.MaxWSMessage {
		return nil, proto.NewError(proto.INTERNAL, "WebBridge response exceeds limit")
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, proto.NewError(proto.INTERNAL, fmt.Sprintf("WebBridge HTTP status %d", resp.StatusCode))
	}
	var response struct {
		OK    *bool `json:"ok"`
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(result, &response); err != nil {
		return nil, proto.NewError(proto.INTERNAL, "decode WebBridge response: "+err.Error())
	}
	if response.OK == nil {
		return nil, proto.NewError(proto.INTERNAL, "WebBridge response missing ok")
	}
	if !*response.OK {
		return nil, proto.NewError(proto.INTERNAL, fmt.Sprintf("WebBridge upstream %s: %s", response.Error.Code, truncateUpstreamMessage(response.Error.Message)))
	}
	return result, nil
}

func truncateUpstreamMessage(message string) string {
	const limit = 256
	runes := []rune(message)
	if len(runes) > limit {
		return string(runes[:limit]) + "…"
	}
	return message
}

func (a *Adapter) Health() error {
	if err := CheckLoopbackBinding(a.cfg.Profile.Args); err != nil {
		return err
	}
	if err := a.Start(); err != nil {
		return err
	}
	a.mu.Lock()
	err := a.lastError
	a.mu.Unlock()
	if err != nil {
		return err
	}
	if err := a.probeExtension(); err != nil {
		return proto.NewError(proto.TOOL_UNAVAILABLE, err.Error())
	}
	return nil
}

func (a *Adapter) Invoke(tool string, params []byte) ([]byte, error) {
	return a.invokeContext(context.Background(), tool, params)
}

// invokeContext 是 Invoke 的带上下文版本：清理路径经它把节点回收截止传给
// close_session 的 HTTP 请求（#465）。
func (a *Adapter) invokeContext(ctx context.Context, tool string, params []byte) ([]byte, error) {
	if _, ok := declaredAction(tool); !ok {
		return nil, proto.NewError(proto.BAD_REQUEST, "WebBridge action is not declared: "+tool+" is not in the adapter declaration; use device_tools to list available actions and parameters")
	}
	var values map[string]json.RawMessage
	if err := json.Unmarshal(params, &values); err != nil || values == nil {
		return nil, proto.NewError(proto.BAD_REQUEST, "WebBridge params must be a JSON object")
	}
	var session string
	if err := json.Unmarshal(values[sessionField], &session); err != nil || session == "" {
		return nil, proto.NewError(proto.BAD_REQUEST, "WebBridge session is required")
	}
	delete(values, sessionField)
	if _, ok := values[actionField]; ok {
		return nil, proto.NewError(proto.BAD_REQUEST, "action is filled by node")
	}
	if tool == "navigate" {
		var target string
		if err := json.Unmarshal(values["url"], &target); err != nil {
			return nil, proto.NewError(proto.INVALID_URL, "navigate requires an http or https URL")
		}
		if err := validateURL(context.Background(), target, a.cfg.LookupIP); err != nil {
			return nil, err
		}
	}
	if err := a.Start(); err != nil {
		return nil, err
	}
	a.mu.Lock()
	if a.lost[session] {
		a.mu.Unlock()
		return nil, proto.NewError(proto.LEASE_EXPIRED, "WebBridge session lost with daemon")
	}
	a.mu.Unlock()
	if err := a.probe(ctx, true); err != nil {
		return nil, proto.NewError(proto.TOOL_UNAVAILABLE, err.Error())
	}
	if tool == "close_session" && a.tabLifecycleSupported() {
		// tab_lifecycle 能力下必须显式关闭：否则上游把聚焦窗口活跃标签页
		// 放入 releasedTabIds 放过，回收后标签页残留（#481）。
		values[closeSessionModeField] = json.RawMessage(`"explicit"`)
	}

	result, err := a.postCommand(ctx, tool, values, session)
	if err != nil {
		return nil, err
	}
	if tool == "close_session" {
		// 回收清理证明：只有确认关闭才抹会话登记与追踪记录（#481）；
		// 手动 close_session 未过证明同样如实失败并保留记录。
		return result, a.settleCloseSession(session, result)
	}
	a.trackSessionCall(session, tool, result)
	a.mu.Lock()
	a.sessions[session] = struct{}{}
	a.mu.Unlock()
	return result, nil
}

func declaredAction(name string) (proto.ActionDecl, bool) {
	for _, action := range webbridgedecl.Declaration.Actions {
		if action.Name == name {
			return action, true
		}
	}
	return proto.ActionDecl{}, false
}

func validateURL(ctx context.Context, raw string, lookup func(context.Context, string, string) ([]net.IP, error)) error {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil {
		return proto.NewError(proto.INVALID_URL, "navigate only permits safe http or https URLs")
	}
	host := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	if host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return proto.NewError(proto.INVALID_URL, "navigate rejects loopback hosts")
	}
	if ip := net.ParseIP(host); ip != nil {
		if forbiddenAddress(ip) {
			return proto.NewError(proto.INVALID_URL, "navigate rejects loopback and link-local addresses")
		}
		return nil
	}
	lookupCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	ips, err := lookup(lookupCtx, "ip", host)
	if err != nil || len(ips) == 0 {
		return proto.NewError(proto.INVALID_URL, "navigate host could not be resolved safely")
	}
	for _, ip := range ips {
		if forbiddenAddress(ip) {
			return proto.NewError(proto.INVALID_URL, "navigate rejects loopback and link-local addresses")
		}
	}
	return nil
}

func forbiddenAddress(ip net.IP) bool {
	return ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast()
}
