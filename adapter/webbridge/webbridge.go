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
	"syscall"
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
	startupPollEvery = 100 * time.Millisecond
	maxDaemonBackoff = 60 * time.Second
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
	OnReadyChange  func()
}

type Adapter struct {
	cfg      Config
	client   *http.Client
	mu       sync.Mutex
	process  *daemonProcess
	ready    bool
	readyCh  chan struct{}
	sessions map[string]struct{}
	lost     map[string]bool
	tracks   map[string]*sessionTrack
	// Missing entries are unknown. Reclaimed unsent sessions remain until process exit
	// to block late calls and allow cleanup retries.
	sent       map[string]sendState
	stop       context.Context
	cancel     context.CancelFunc
	stopped    chan struct{}
	supervised bool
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
	stop, cancel := context.WithCancel(context.Background())
	return &Adapter{
		cfg:      cfg,
		client:   cfg.Client,
		sessions: make(map[string]struct{}),
		lost:     make(map[string]bool),
		tracks:   make(map[string]*sessionTrack),
		sent:     make(map[string]sendState),
		stop:     stop,
		cancel:   cancel,
		stopped:  make(chan struct{}),
		readyCh:  make(chan struct{}),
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
	if err := CheckLoopbackBinding(a.cfg.Profile.Args); err != nil {
		return err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.stop.Err() != nil {
		return proto.NewError(proto.TOOL_UNAVAILABLE, "WebBridge adapter is closed")
	}
	if !a.supervised {
		a.supervised = true
		go a.supervise()
	}
	return nil
}

// daemonProcess identifies one generation, even when consecutive processes use
// the same port. Its context is canceled on exit or adapter shutdown.
type daemonProcess struct {
	cmd  *exec.Cmd
	port int
	ctx  context.Context
}

func (p *daemonProcess) address() string {
	return "http://127.0.0.1:" + strconv.Itoa(p.port)
}

func (a *Adapter) startProcess() (*daemonProcess, <-chan string, error) {
	port := a.cfg.Profile.Port
	if port == 0 {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			return nil, nil, fmt.Errorf("allocate port: %w", err)
		}
		port = ln.Addr().(*net.TCPAddr).Port
		if err := ln.Close(); err != nil {
			return nil, nil, err
		}
	}
	home := a.homePath()
	if err := os.MkdirAll(home, 0o700); err != nil {
		return nil, nil, fmt.Errorf("create daemon home: %w", err)
	}
	args := make([]string, len(a.cfg.Profile.Args))
	for i, arg := range a.cfg.Profile.Args {
		args[i] = strings.ReplaceAll(arg, "{port}", strconv.Itoa(port))
	}
	r, w, err := os.Pipe()
	if err != nil {
		return nil, nil, err
	}
	ctx, cancel := context.WithCancel(a.stop)
	cmd := exec.CommandContext(ctx, a.cfg.Profile.Command, args...)
	cmd.Env = daemonEnv(os.Environ(), home, port, a.cfg.Profile.Name)
	cmd.Stderr = w // An *os.File prevents exec.Wait from waiting on a stderr copy goroutine.
	err = cmd.Start()
	_ = w.Close()
	if err != nil {
		cancel()
		_ = r.Close()
		return nil, nil, err
	}
	result := make(chan string, 1)
	go func() {
		var stderr daemonStderrTail
		drained := make(chan struct{})
		go func() {
			_, _ = io.Copy(&stderr, r)
			close(drained)
		}()
		_ = cmd.Wait()
		cancel()
		// A descendant may have inherited stderr. Drain queued bytes, but
		// never wait indefinitely for EOF from another process.
		timer := time.NewTimer(50 * time.Millisecond)
		defer timer.Stop()
		select {
		case <-drained:
		case <-timer.C:
		}
		_ = r.Close()
		<-drained
		signal := "none"
		if status, ok := cmd.ProcessState.Sys().(syscall.WaitStatus); ok && status.Signaled() {
			signal = status.Signal().String()
		}
		result <- fmt.Sprintf("reason=exit exit_code=%d signal=%q %s", cmd.ProcessState.ExitCode(), signal, stderr.summary())
	}()
	return &daemonProcess{cmd: cmd, port: port, ctx: ctx}, result, nil
}

// daemonStderrTail holds only the latest 4 KiB. Arbitrary child stderr may
// contain tool parameters, URLs or credentials: emit only fixed categories,
// never excerpts (even short excerpts or partial lines can disclose secrets).
type daemonStderrTail struct {
	buf   [4096]byte
	bytes int64
}

func (s *daemonStderrTail) Write(p []byte) (int, error) {
	n := len(p)
	if len(p) > len(s.buf) {
		p = p[len(p)-len(s.buf):]
	}
	s.bytes += int64(n - len(p))
	off := int(s.bytes % int64(len(s.buf)))
	copy(s.buf[:], p[copy(s.buf[off:], p):])
	s.bytes += int64(len(p))
	return n, nil
}

func (s *daemonStderrTail) summary() string {
	n := min(s.bytes, int64(len(s.buf)))
	off := int((s.bytes - n) % int64(len(s.buf)))
	end := min(off+int(n), len(s.buf))
	tail := strings.ToLower(string(s.buf[off:end]) + string(s.buf[:int(n)-(end-off)]))
	kind := "redacted"
	switch {
	case n == 0:
		kind = "empty"
	case strings.Contains(tail, "eaddrinuse"), strings.Contains(tail, "address already in use"):
		kind = "address_in_use"
	case strings.Contains(tail, "eacces"), strings.Contains(tail, "permission denied"):
		kind = "permission_denied"
	case strings.Contains(tail, "module_not_found"), strings.Contains(tail, "cannot find module"):
		kind = "module_not_found"
	}
	return fmt.Sprintf("stderr=%s stderr_bytes=%d stderr_truncated=%t", kind, n, s.bytes > n)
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

func daemonUnavailable() error {
	return proto.NewError(proto.TOOL_UNAVAILABLE, "WebBridge daemon unavailable")
}

// readyProcess does not start, probe or wait for a daemon.
func (a *Adapter) readyProcess() (*daemonProcess, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.ready || a.process.ctx.Err() != nil {
		return nil, daemonUnavailable()
	}
	return a.process, nil
}

// Only the administrator's clear path may wait for readiness. Its timeout does
// not kill the process: the supervisor continues to probe after clear returns.
func (a *Adapter) waitClearReady() error {
	timer := time.NewTimer(a.cfg.ReadyTimeout)
	defer timer.Stop()
	for {
		a.mu.Lock()
		ready := a.ready && a.process.ctx.Err() == nil
		changed, supervised := a.readyCh, a.supervised
		a.mu.Unlock()
		if ready {
			return nil
		}
		if !supervised {
			return daemonUnavailable()
		}
		select {
		case <-changed:
		case <-a.stop.Done():
			return daemonUnavailable()
		case <-timer.C:
			return proto.NewError(proto.TOOL_UNAVAILABLE, "WebBridge daemon health check timed out")
		}
	}
}

type sendState uint8

const (
	unsent sendState = iota
	sentCommand
	reclaimedUnsent
)

var errExtensionDisconnected = proto.NewError(proto.TOOL_UNAVAILABLE, "WebBridge extension is not connected")

// cleanupUnsentOffline skips upstream cleanup only for an explicit unsent proof.
func (a *Adapter) cleanupUnsentOffline(ctx context.Context, session string) (bool, error) {
	a.mu.Lock()
	state, known := a.sent[session]
	a.mu.Unlock()
	if !known || state != unsent {
		return false, nil
	}
	p, err := a.readyProcess()
	if err != nil {
		return false, err
	}
	_, err = a.probe(ctx, p, true)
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
	if !known || state != unsent || a.lost[session] || p.ctx.Err() != nil {
		return false, proto.NewError(proto.TOOL_UNAVAILABLE, errExtensionDisconnected.Message)
	}
	a.sent[session] = reclaimedUnsent
	delete(a.sessions, session)
	delete(a.tracks, session)
	delete(a.lost, session)
	return true, nil
}

func (p *daemonProcess) requestContext(parent context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(parent)
	stop := context.AfterFunc(p.ctx, cancel)
	if p.ctx.Err() != nil {
		cancel()
	}
	return ctx, func() { stop(); cancel() }
}

func (a *Adapter) probe(ctx context.Context, p *daemonProcess, requireExtension bool) (tabLifecycle bool, err error) {
	ctx, cancel := p.requestContext(ctx)
	defer cancel()
	ctx, timeout := context.WithTimeout(ctx, 2*time.Second)
	defer timeout()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.address()+a.cfg.Profile.HealthPath, nil)
	if err != nil {
		return false, err
	}
	resp, err := a.client.Do(req)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1025))
	if err != nil {
		return false, err
	}
	if resp.StatusCode != http.StatusOK || len(body) > 1024 {
		return false, fmt.Errorf("WebBridge health status %d", resp.StatusCode)
	}
	var health struct {
		Running            bool  `json:"running"`
		ExtensionConnected *bool `json:"extension_connected"`
		Capabilities       struct {
			TabLifecycle int `json:"tab_lifecycle"`
		} `json:"capabilities"`
	}
	if err := json.Unmarshal(body, &health); err != nil {
		return false, err
	}
	if p.ctx.Err() != nil {
		return false, daemonUnavailable()
	}
	if !health.Running {
		return false, fmt.Errorf("WebBridge daemon is not running")
	}
	if requireExtension {
		if health.ExtensionConnected == nil {
			return false, errors.New("WebBridge health omitted extension_connected")
		}
		if !*health.ExtensionConnected {
			return false, errExtensionDisconnected
		}
	}
	return health.Capabilities.TabLifecycle >= 1, nil
}

func (a *Adapter) supervise() {
	defer close(a.stopped)
	initialBackoff := min(a.cfg.CheckInterval, maxDaemonBackoff)
	backoff := initialBackoff
	for a.stop.Err() == nil {
		p, result, err := a.startProcess()
		var failure string
		if err != nil {
			reason := "spawn_failed"
			switch {
			case errors.Is(err, os.ErrNotExist), errors.Is(err, exec.ErrNotFound):
				reason = "spawn_not_found"
			case errors.Is(err, os.ErrPermission):
				reason = "spawn_permission_denied"
			}
			failure = "reason=" + reason
		} else {
			a.mu.Lock()
			a.process, a.ready = p, false
			a.mu.Unlock()
			if a.watchDaemon(p) {
				backoff = initialBackoff
			}
			failure = <-result // Wait and the bounded stderr drain complete before any new spawn.
			a.mu.Lock()
			wasReady := a.ready
			a.ready = false
			a.mu.Unlock()
			if wasReady && a.cfg.OnReadyChange != nil {
				a.cfg.OnReadyChange()
			}
			if a.stop.Err() != nil {
				return
			}
			a.markDaemonLost()
		}
		if a.stop.Err() != nil {
			return
		}
		proto.Log("-", "-", "-", fmt.Sprintf("webbridge-daemon-failed profile=%q %s retry_in=%s", a.cfg.Profile.Name, failure, backoff))
		timer := time.NewTimer(backoff)
		select {
		case <-a.stop.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		backoff = min(2*backoff, maxDaemonBackoff)
	}
}

func (a *Adapter) watchDaemon(p *daemonProcess) (stable bool) {
	fastUntil := time.Now().Add(a.cfg.ReadyTimeout)
	wasReady := false
	for p.ctx.Err() == nil {
		_, err := a.probe(p.ctx, p, false)
		ready := err == nil && p.ctx.Err() == nil
		stable = stable || (ready && wasReady)
		a.mu.Lock()
		a.ready = ready
		if ready && !wasReady {
			close(a.readyCh)
			a.readyCh = make(chan struct{})
		}
		a.mu.Unlock()
		if ready != wasReady && a.cfg.OnReadyChange != nil {
			a.cfg.OnReadyChange()
		}
		wasReady = ready
		delay := a.cfg.CheckInterval
		if !ready && time.Now().Before(fastUntil) {
			delay = a.cfg.ReadyPollEvery
		}
		timer := time.NewTimer(delay)
		select {
		case <-p.ctx.Done():
			timer.Stop()
			return stable
		case <-timer.C:
		}
	}
	return stable
}

func (a *Adapter) markDaemonLost() {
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
	a.mu.Unlock()
	if a.cfg.OnLost != nil {
		for _, item := range lost {
			a.cfg.OnLost(item.resource, item.leaseID)
		}
	}
}

func (a *Adapter) Close() error {
	a.mu.Lock()
	a.cancel()
	supervised := a.supervised
	a.mu.Unlock()
	if supervised {
		<-a.stopped
	}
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

// postCommand sends one POST to the same generation that passed the status probe.
// A transport error is local to the call, not shared daemon health (#465).
func (a *Adapter) postCommand(ctx context.Context, p *daemonProcess, tool string, args map[string]json.RawMessage, session string) ([]byte, error) {
	body, err := json.Marshal(struct {
		Action  string                     `json:"action"`
		Args    map[string]json.RawMessage `json:"args"`
		Session string                     `json:"session"`
	}{tool, args, session})
	if err != nil {
		return nil, err
	}
	ctx, cancel := p.requestContext(ctx)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.address()+"/command", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.GetBody = nil // No POST body replay on a transport retry or 307/308 redirect.
	a.mu.Lock()
	if a.sent[session] == reclaimedUnsent {
		a.mu.Unlock()
		return nil, proto.NewError(proto.LEASE_EXPIRED, "WebBridge session already reclaimed")
	}
	if ctx.Err() != nil {
		a.mu.Unlock()
		return nil, proto.NewError(proto.TOOL_UNAVAILABLE, "WebBridge command canceled")
	}
	a.sent[session] = sentCommand
	if tool != "close_session" {
		a.sessions[session] = struct{}{}
	}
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
	p, err := a.readyProcess()
	if err != nil {
		return err
	}
	if _, err := a.probe(context.Background(), p, true); err != nil {
		if err == errExtensionDisconnected {
			return err
		}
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
	if err := CheckLoopbackBinding(a.cfg.Profile.Args); err != nil {
		return nil, err
	}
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
	p, err := a.readyProcess()
	if err != nil {
		return nil, err
	}
	a.mu.Lock()
	if a.lost[session] {
		a.mu.Unlock()
		return nil, proto.NewError(proto.LEASE_EXPIRED, "WebBridge session lost with daemon")
	}
	a.mu.Unlock()
	tabLifecycle, err := a.probe(ctx, p, true)
	if err != nil {
		if err == errExtensionDisconnected {
			return nil, err
		}
		return nil, proto.NewError(proto.TOOL_UNAVAILABLE, err.Error())
	}
	if tool == "close_session" && tabLifecycle {
		// tab_lifecycle 能力下必须显式关闭：否则上游把聚焦窗口活跃标签页
		// 放入 releasedTabIds 放过，回收后标签页残留（#481）。
		values[closeSessionModeField] = json.RawMessage(`"explicit"`)
	}

	result, err := a.postCommand(ctx, p, tool, values, session)
	if err != nil {
		return nil, err
	}
	if tool == "close_session" {
		// 回收清理证明：只有确认关闭才抹会话登记与追踪记录（#481）；
		// 手动 close_session 未过证明同样如实失败并保留记录。
		return result, a.settleCloseSession(session, result)
	}
	a.trackSessionCall(session, tool, result)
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
			return proto.NewError(proto.INVALID_URL, "navigate rejects unspecified, loopback and link-local addresses")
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
			return proto.NewError(proto.INVALID_URL, "navigate rejects unspecified, loopback and link-local addresses")
		}
	}
	return nil
}

func forbiddenAddress(ip net.IP) bool {
	return ip.IsUnspecified() || ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast()
}
