// Package ego adapts ego lite's isolated browser instances to aru's browser resources.
package ego

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	egodecl "github.com/zlxlabs/agent-remote-use/adapter/ego/decl"
	execdecl "github.com/zlxlabs/agent-remote-use/adapter/exec/decl"
	"github.com/zlxlabs/agent-remote-use/internal/outputcapture"
	"github.com/zlxlabs/agent-remote-use/internal/proctree"
	"github.com/zlxlabs/agent-remote-use/proto"
)

const (
	ConfigFile       = "ego-profiles.json"
	TemplateDir      = "ego/template"
	ProfilesDir      = "ego/profiles"
	defaultReadyTime = 15 * time.Second
	defaultPollEvery = 50 * time.Millisecond
	closeTimeout     = 5 * time.Second
	cliWaitDelay     = 250 * time.Millisecond
	resourcePrefix   = "browser:ego:"
	cleanupStderrMax = 512
)

type Profile struct {
	Name  string `json:"name"`
	App   string `json:"app"`
	CLI   string `json:"cli"`
	Slots *int   `json:"slots,omitempty"`
}

type Config struct {
	DataDir        string
	Profile        Profile
	OnLost         func(resource, leaseID string)
	ReadyTimeout   time.Duration
	ReadyPollEvery time.Duration
	Now            func() time.Time
	Wait           func(context.Context, time.Duration) error
	GOOS           func() string
	FileVersion    func(string) (string, error)
}

type Adapter struct {
	cfg Config

	startMu sync.Mutex
	mu      sync.Mutex
	current *instance
	calls   map[string]context.CancelFunc
	slots   []slotState
}

// slotState serializes calls on one slot and tracks its holder lease.
type slotState struct {
	callMu  sync.Mutex
	leaseID string
}

type processTree interface {
	Close() error
	Done() <-chan struct{}
	WaitErr() error
}

type instance struct {
	tree     processTree
	dir      string
	done     chan struct{}
	closing  chan struct{} // non-nil once the instance is no longer available; closed on cleanup result
	closeErr error         // published by closing the channel
	ready    bool
}

type Params struct {
	Script         string   `json:"script"`
	Files          []string `json:"files,omitempty"`
	Output         string   `json:"output,omitempty"`
	TimeoutSeconds int64    `json:"timeout_seconds,omitempty"`
}

type Internal struct {
	Params     json.RawMessage `json:"params"`
	CallID     string          `json:"call_id"`
	Device     string          `json:"device"`
	LeaseID    string          `json:"lease_id"`
	DispatchID string          `json:"dispatch_id"`
}

type Result struct {
	Stdout         string `json:"stdout,omitempty"`
	Stderr         string `json:"stderr,omitempty"`
	ExitCode       int    `json:"exit_code"`
	StdoutBytes    int64  `json:"stdout_bytes,omitempty"`
	StderrBytes    int64  `json:"stderr_bytes,omitempty"`
	StdoutOverflow string `json:"stdout_overflow,omitempty"`
	StderrOverflow string `json:"stderr_overflow,omitempty"`
	StdoutFile     string `json:"stdout_file,omitempty"`
	StderrFile     string `json:"stderr_file,omitempty"`
	Output         string `json:"output,omitempty"`
	Timeout        bool   `json:"timeout,omitempty"`
	Canceled       bool   `json:"canceled,omitempty"`
}

func New(cfg Config) (*Adapter, error) {
	if cfg.DataDir == "" {
		return nil, proto.NewError(proto.BAD_REQUEST, "ego data-dir required")
	}
	if cfg.GOOS == nil {
		cfg.GOOS = func() string { return runtime.GOOS }
	}
	if cfg.FileVersion == nil {
		cfg.FileVersion = readFileVersion
	}
	if err := validateProfileForOS(cfg.Profile, cfg.GOOS()); err != nil {
		return nil, err
	}
	if cfg.ReadyTimeout == 0 {
		cfg.ReadyTimeout = defaultReadyTime
	}
	if cfg.ReadyTimeout < 0 || cfg.ReadyTimeout > defaultReadyTime {
		return nil, proto.NewError(proto.BAD_REQUEST, "ego readiness timeout must be at most 15 seconds")
	}
	if cfg.ReadyPollEvery == 0 {
		cfg.ReadyPollEvery = defaultPollEvery
	}
	if cfg.ReadyPollEvery < 0 {
		return nil, proto.NewError(proto.BAD_REQUEST, "ego readiness poll interval must be positive")
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Wait == nil {
		cfg.Wait = waitContext
	}
	return &Adapter{cfg: cfg, calls: make(map[string]context.CancelFunc), slots: make([]slotState, SlotCount(cfg.Profile))}, nil
}

func LoadProfiles(dataDir string) ([]Profile, error) {
	path := filepath.Join(dataDir, ConfigFile)
	b, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("read ego config: %w", err)
	}
	trimmed := bytes.TrimSpace(b)
	if len(trimmed) == 0 || trimmed[0] != '[' {
		return nil, proto.NewError(proto.BAD_REQUEST, "ego config must be a JSON array")
	}
	var profiles []Profile
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&profiles); err != nil {
		return nil, fmt.Errorf("decode ego config: %w", err)
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return nil, proto.NewError(proto.BAD_REQUEST, "ego config has trailing JSON")
	}
	seen := make(map[string]bool, len(profiles))
	for _, p := range profiles {
		if err := validateProfile(p); err != nil {
			return nil, err
		}
		if seen[p.Name] {
			return nil, proto.NewError(proto.BAD_REQUEST, "duplicate ego profile "+p.Name)
		}
		seen[p.Name] = true
	}
	return profiles, nil
}

func validName(name string) bool {
	if name == "" || len(name) > 64 || name == "." || name == ".." {
		return false
	}
	for _, c := range []byte(name) {
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_' || c == '.') {
			return false
		}
	}
	return true
}

func (a *Adapter) resourceName(i int) string {
	if SlotCount(a.cfg.Profile) == 1 {
		return resourcePrefix + a.cfg.Profile.Name
	}
	return resourcePrefix + a.cfg.Profile.Name + "#" + strconv.Itoa(i+1)
}

// grantLease and releaseLease track the holder lease of one slot.
func (a *Adapter) grantLease(i int, leaseID string) {
	a.mu.Lock()
	a.slots[i].leaseID = leaseID
	a.mu.Unlock()
}

func (a *Adapter) releaseLease(i int, leaseID string) {
	a.mu.Lock()
	if a.slots[i].leaseID == leaseID {
		a.slots[i].leaseID = ""
	}
	a.mu.Unlock()
}

func (a *Adapter) Invoke(tool string, raw []byte) ([]byte, error) {
	return a.InvokeContext(context.Background(), tool, raw)
}

func (a *Adapter) invokeSlot(parent context.Context, i int, tool string, raw []byte) ([]byte, error) {
	if tool != "run_script" {
		return nil, proto.NewError(proto.BAD_REQUEST, "ego action is not declared")
	}
	var in Internal
	if err := json.Unmarshal(raw, &in); err != nil || in.LeaseID == "" || in.DispatchID == "" {
		return nil, proto.NewError(proto.BAD_REQUEST, "ego call context is invalid")
	}
	var p Params
	if err := json.Unmarshal(in.Params, &p); err != nil || p.Script == "" {
		return nil, proto.NewError(proto.BAD_REQUEST, "ego run_script requires script")
	}
	timeout := proto.ExecCallTimeout
	if p.TimeoutSeconds > int64(proto.MaxCallTimeout/time.Second) {
		return nil, proto.NewError(proto.BAD_REQUEST, "ego timeout exceeds the 30 minute limit")
	}
	if p.TimeoutSeconds > 0 {
		timeout = time.Duration(p.TimeoutSeconds) * time.Second
	}
	ctx, cancel := context.WithTimeout(parent, timeout)
	a.mu.Lock()
	a.calls[in.DispatchID] = cancel
	a.mu.Unlock()
	defer func() { cancel(); a.mu.Lock(); delete(a.calls, in.DispatchID); a.mu.Unlock() }()
	slot := &a.slots[i]
	slot.callMu.Lock()
	defer slot.callMu.Unlock()
	if ctx.Err() != nil {
		return marshalContextResult(ctx.Err())
	}
	if err := a.ensureReady(ctx, in); err != nil {
		if ctx.Err() != nil {
			if a.slotCount() == 1 { // slots=1 保持原行为；多槽共享实例不因单次取消终止。
				if stopErr := a.stopCanceledInstance(in); stopErr != nil {
					return nil, stopErr
				}
			}
			return marshalContextResult(ctx.Err())
		}
		return nil, err
	}
	result, runErr := a.runCLI(ctx, in, p)
	ctxErr := ctx.Err()
	if ctxErr != nil {
		if a.slotCount() == 1 { // slots=1 旧行为；多槽超时只杀本次 CLI，空间归还时清。
			if err := a.stopCanceledInstance(in); err != nil {
				return nil, err
			}
		}
		result.Timeout = errors.Is(ctxErr, context.DeadlineExceeded)
		result.Canceled = errors.Is(ctxErr, context.Canceled) && !result.Timeout
	}
	if runErr != nil && ctxErr == nil {
		if proto.Is(runErr, proto.TOOL_UNAVAILABLE) {
			return nil, runErr
		}
		return nil, proto.NewError(proto.TOOL_UNAVAILABLE, "ego CLI invocation failed")
	}
	b, err := json.Marshal(result)
	return b, err
}

func (a *Adapter) slotCount() int { return SlotCount(a.cfg.Profile) }

func (a *Adapter) Decl() proto.AdapterDecl {
	decl := egodecl.Declaration
	decl.Resource = a.resourceName(0)
	decl.Actions = append([]proto.ActionDecl(nil), decl.Actions...)
	return decl
}

func (a *Adapter) Start() error { return nil }
func (a *Adapter) Close() error { return a.stopInstance() }

// Health probes configured binaries without starting a browser instance.
func (a *Adapter) Health() error {
	cli, err := a.cliPath()
	if err != nil {
		return err
	}
	for _, path := range []string{a.cfg.Profile.App, cli} {
		info, err := os.Stat(path)
		if err != nil || info.IsDir() {
			return proto.NewError(proto.TOOL_UNAVAILABLE, "ego executable is unavailable")
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), closeTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, cli, "--version")
	cmd.WaitDelay = cliWaitDelay
	if err := cmd.Run(); err != nil {
		return proto.NewError(proto.TOOL_UNAVAILABLE, "ego CLI version probe failed")
	}
	return nil
}

// LeaseGranted and LeaseReleased address slot 0; other slots are granted
// through their Slot objects.
func (a *Adapter) LeaseGranted(leaseID string) { a.grantLease(0, leaseID) }

func (a *Adapter) LeaseReleased(leaseID string) { a.releaseLease(0, leaseID) }

func (a *Adapter) CancelCall(dispatchID string) bool {
	a.mu.Lock()
	cancel, ok := a.calls[dispatchID]
	a.mu.Unlock()
	if ok {
		cancel()
	}
	return ok
}

func (a *Adapter) runCLI(ctx context.Context, in Internal, p Params) (Result, error) {
	files := p.Files
	if files == nil {
		files = []string{}
	}
	wrapper, err := json.Marshal(struct {
		Files  []string `json:"files"`
		Output string   `json:"output"`
		Space  string   `json:"space"`
	}{files, p.Output, "aru-" + in.LeaseID})
	if err != nil {
		return Result{}, err
	}
	script := wrapRunScript(string(wrapper), p.Script)
	cli, err := a.cliPath()
	if err != nil {
		return Result{}, err
	}
	cmd := exec.CommandContext(ctx, cli, "--ego-server-name=aru-"+a.cfg.Profile.Name, "nodejs")
	cmd.WaitDelay = cliWaitDelay
	cmd.Stdin = strings.NewReader(script)
	res := Result{ExitCode: -1}
	outDir := filepath.Join(a.cfg.DataDir, "leases", in.LeaseID, "out", in.DispatchID)
	stdout := outputcapture.New(filepath.Join(outDir, "ego_stdout_overflow"), filepath.Join(outDir, "ego_stdout_file"), execdecl.StreamCap)
	stderr := outputcapture.New(filepath.Join(outDir, "ego_stderr_overflow"), filepath.Join(outDir, "ego_stderr_file"), execdecl.StreamCap)
	cmd.Stdout, cmd.Stderr = stdout, stderr
	err = cmd.Run()
	closeErr := errors.Join(stdout.Close(), stderr.Close())
	var exitErr *exec.ExitError
	if err != nil && !errors.As(err, &exitErr) {
		return res, errors.Join(err, closeErr)
	}
	if cmd.ProcessState != nil {
		res.ExitCode = cmd.ProcessState.ExitCode()
	}
	res.Stdout, res.Stderr = stdout.InlineText(), stderr.InlineText()
	res.StdoutBytes, res.StderrBytes = stdout.TotalBytes(), stderr.TotalBytes()
	res.StdoutOverflow, res.StderrOverflow = stdout.OverflowPath(), stderr.OverflowPath()
	res.StdoutFile, res.StderrFile = stdout.CompleteFilePath(), stderr.CompleteFilePath()
	if fi, e := os.Stat(p.Output); e == nil && fi.Mode().IsRegular() {
		res.Output = p.Output
	}
	return res, closeErr
}

func marshalContextResult(ctxErr error) ([]byte, error) {
	result := Result{ExitCode: -1, Timeout: errors.Is(ctxErr, context.DeadlineExceeded), Canceled: errors.Is(ctxErr, context.Canceled)}
	return json.Marshal(result)
}

func (a *Adapter) ensureReady(ctx context.Context, in Internal) error {
	a.startMu.Lock()
	defer a.startMu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	a.mu.Lock()
	inst := a.current
	if inst != nil && inst.closing != nil {
		a.mu.Unlock()
		select {
		case <-inst.closing:
			a.mu.Lock()
			stillCurrent := a.current == inst
			a.mu.Unlock()
			if stillCurrent {
				return proto.NewError(proto.TOOL_UNAVAILABLE, "ego instance termination could not be confirmed")
			}
		case <-ctx.Done():
			return ctx.Err()
		}
	} else if inst != nil {
		defer a.mu.Unlock()
		if !inst.ready {
			return proto.NewError(proto.TOOL_UNAVAILABLE, "ego instance is not ready")
		}
		select {
		case <-inst.tree.Done():
			return proto.NewError(proto.TOOL_UNAVAILABLE, "ego instance exited unexpectedly")
		default:
			return nil
		}
	} else {
		a.mu.Unlock()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return a.startInstance(ctx, in)
}

// startInstance is called under startMu, after the previous instance (if any) is retired.
func (a *Adapter) startInstance(ctx context.Context, in Internal) error {
	dir := a.profileDir()
	if err := os.MkdirAll(filepath.Dir(dir), 0o700); err != nil {
		return proto.NewError(proto.TOOL_UNAVAILABLE, "ego profile directory unavailable")
	}
	// Both orphan helpers emit private diagnostics at the source and return
	// only caller-safe reasons (including labels for actual PID-file I/O).
	if err := recoverOrphanProcess(dir, in); err != nil {
		return proto.NewError(proto.TOOL_UNAVAILABLE, "ego orphan PID recovery failed: "+err.Error())
	}
	if err := a.Health(); err != nil {
		return err
	}
	if _, err := os.Stat(dir); os.IsNotExist(err) {
		if err := copyTemplate(filepath.Join(a.cfg.DataDir, TemplateDir), dir); err != nil {
			_ = os.RemoveAll(dir)
			return proto.NewError(proto.TOOL_UNAVAILABLE, "ego template unavailable")
		}
	} else if err != nil {
		return proto.NewError(proto.TOOL_UNAVAILABLE, "ego profile directory unavailable")
	}
	args := []string{"--ego-server-name=aru-" + a.cfg.Profile.Name, "--user-data-dir=" + dir}
	cmd := exec.Command(a.cfg.Profile.App, args...)
	tree, err := proctree.StartProcessTree(cmd)
	if err != nil {
		return proto.NewError(proto.TOOL_UNAVAILABLE, "ego app failed to start")
	}
	if err := recordOrphanIdentity(dir, cmd.Process.Pid, in); err != nil {
		_ = tree.Close()
		return proto.NewError(proto.TOOL_UNAVAILABLE, "ego instance identity could not be recorded: "+err.Error())
	}
	inst := &instance{tree: tree, dir: dir, done: make(chan struct{})}
	a.mu.Lock()
	a.current = inst
	a.mu.Unlock()
	go a.monitor(inst)
	if err := a.waitReady(ctx, inst); err != nil {
		if stopErr := a.stopSpecific(inst, in); stopErr != nil {
			return proto.NewError(proto.TOOL_UNAVAILABLE, "ego browser did not become ready; instance termination failed")
		}
		if proto.Is(err, proto.TOOL_UNAVAILABLE) {
			return err
		}
		return proto.NewError(proto.TOOL_UNAVAILABLE, "ego browser did not become ready")
	}
	a.mu.Lock()
	if a.current == inst {
		inst.ready = true
	}
	a.mu.Unlock()
	return nil
}

func (a *Adapter) waitReady(parent context.Context, inst *instance) error {
	tokenBytes := make([]byte, 24)
	if _, err := rand.Read(tokenBytes); err != nil {
		return err
	}
	token := hex.EncodeToString(tokenBytes)
	deadline := a.cfg.Now().Add(a.cfg.ReadyTimeout)
	for {
		remaining := deadline.Sub(a.cfg.Now())
		commandTimeout := remaining - cliWaitDelay
		if commandTimeout <= 0 {
			return errors.New("ego readiness deadline exceeded")
		}
		if commandTimeout > 5*time.Second {
			commandTimeout = 5 * time.Second
		}
		cli, err := a.cliPath()
		if err != nil {
			return err
		}
		ctx, cancel := context.WithTimeout(parent, commandTimeout)
		cmd := exec.CommandContext(ctx, cli, "--ego-server-name=aru-"+a.cfg.Profile.Name, "nodejs")
		cmd.WaitDelay = cliWaitDelay
		cmd.Stdin = strings.NewReader("console.log(" + strconvQuote(token) + ");\n")
		var stdout, stderr boundedBuffer
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		_ = cmd.Run()
		cancel()
		if strings.Contains(stdout.String(), token) || strings.Contains(stderr.String(), token) {
			return nil
		}
		if parent.Err() != nil {
			return parent.Err()
		}
		if err := a.cfg.Wait(parent, a.cfg.ReadyPollEvery); err != nil {
			return err
		}
		select {
		case <-inst.tree.Done():
			return errors.New("ego app exited before readiness")
		default:
		}
	}
}

func strconvQuote(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

type boundedBuffer struct{ bytes.Buffer }

func (b *boundedBuffer) Write(p []byte) (int, error) {
	const limit = 64 << 10
	n := len(p)
	if b.Len() < limit {
		keep := limit - b.Len()
		if keep > len(p) {
			keep = len(p)
		}
		_, _ = b.Buffer.Write(p[:keep])
	}
	return n, nil
}

func (a *Adapter) monitor(inst *instance) {
	_ = inst.tree.WaitErr()
	a.mu.Lock()
	unexpected := inst.closing == nil && a.current == inst
	var lost []struct{ resource, leaseID string }
	if unexpected {
		inst.closing = make(chan struct{})
		for i := range a.slots {
			if a.slots[i].leaseID != "" {
				lost = append(lost, struct{ resource, leaseID string }{a.resourceName(i), a.slots[i].leaseID})
			}
		}
	}
	close(inst.done)
	a.mu.Unlock()
	if unexpected {
		_ = a.completeClose(inst, a.closeTree(inst), Internal{})
		if a.cfg.OnLost != nil {
			for _, l := range lost {
				a.cfg.OnLost(l.resource, l.leaseID)
			}
		}
	}
}

func (a *Adapter) stopInstance() error { return a.stopInstanceFor(Internal{}) }

func (a *Adapter) stopSpecific(inst *instance, in Internal) error {
	a.mu.Lock()
	if a.current != inst {
		a.mu.Unlock()
		return nil
	}
	if inst.closing != nil {
		a.mu.Unlock()
		<-inst.closing
		return inst.closeErr
	}
	if a.slotCount() > 1 {
		select {
		case <-inst.tree.Done():
			a.mu.Unlock()
			return inst.awaitMonitoredClose()
		default:
		}
	}
	inst.closing = make(chan struct{})
	a.mu.Unlock()
	return a.completeClose(inst, a.closeTree(inst), in)
}

func (a *Adapter) CleanupSession(leaseID, resource string) error {
	for i := 0; i < a.slotCount(); i++ {
		if resource == a.resourceName(i) {
			return a.cleanupSlot(i, leaseID)
		}
	}
	return proto.NewError(proto.BAD_REQUEST, "ego cleanup resource does not match profile")
}

// finishLeaseSpaces closes hosted pages of every task space named aru-<leaseID>,
// then finish({keep:[]}), and fails unless the name is gone from the list.
func (a *Adapter) finishLeaseSpaces(leaseID string) error {
	script := "const prefix = " + strconvQuote("aru-"+leaseID) + ";\n" +
		"for (const s of await listTaskSpaces()) {\n" +
		"  const n = (s && typeof s === 'object') ? s.name : s;\n" +
		"  if (typeof n === 'string' && n.startsWith(prefix)) {\n" +
		"    const space = await taskSpace(n);\n" +
		"    for (const p of await space.pages()) { await p.close(); }\n" +
		"    await space.finish({ keep: [] });\n" +
		"  }\n" +
		"}\n" +
		"for (const s of await listTaskSpaces()) {\n" +
		"  const n = (s && typeof s === 'object') ? s.name : s;\n" +
		"  if (typeof n === 'string' && n.startsWith(prefix)) {\n" +
		"    throw new Error('task space ' + n + ' still exists');\n" +
		"  }\n" +
		"}\n"
	cli, err := a.cliPath()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), closeTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, cli, "--ego-server-name=aru-"+a.cfg.Profile.Name, "nodejs")
	cmd.WaitDelay = cliWaitDelay
	cmd.Stdin = strings.NewReader(script)
	var stdout, stderr boundedBuffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return proto.NewError(proto.TOOL_UNAVAILABLE, cleanupFailedMessage(stderr.String()))
	}
	return nil
}

func cleanupFailedMessage(stderr string) string {
	msg := "ego task space cleanup failed"
	s := strings.TrimSpace(stderr)
	if s == "" {
		return msg
	}
	if len(s) > cleanupStderrMax {
		s = s[:cleanupStderrMax]
		for len(s) > 0 && !utf8.ValidString(s) {
			s = s[:len(s)-1]
		}
	}
	return msg + ": " + s
}

func (a *Adapter) cleanupSlot(i int, leaseID string) error {
	a.mu.Lock()
	inst := a.current
	if inst == nil {
		a.mu.Unlock()
		return nil
	}
	if holder := a.slots[i].leaseID; holder != "" && holder != leaseID {
		a.mu.Unlock()
		return proto.NewError(proto.LEASE_EXPIRED, "ego instance belongs to another lease")
	}
	if inst.closing != nil {
		a.mu.Unlock()
		<-inst.closing
		return inst.closeErr
	}
	if a.slotCount() > 1 {
		a.mu.Unlock()
		select {
		case <-inst.tree.Done():
		default:
			if err := a.finishLeaseSpaces(leaseID); err != nil {
				return err
			}
		}
		a.mu.Lock()
		if inst.closing != nil {
			a.mu.Unlock()
			<-inst.closing
			return inst.closeErr
		}
		if holder := a.slots[i].leaseID; holder != "" && holder != leaseID {
			a.mu.Unlock()
			return proto.NewError(proto.LEASE_EXPIRED, "ego instance belongs to another lease")
		}
		select {
		case <-inst.tree.Done():
			a.mu.Unlock()
			return inst.awaitMonitoredClose()
		default:
		}
		a.slots[i].leaseID = ""
		for j := range a.slots {
			if a.slots[j].leaseID != "" {
				a.mu.Unlock()
				return nil
			}
		}
	}
	// The last-holder check and retirement are atomic with respect to grants.
	inst.closing = make(chan struct{})
	a.mu.Unlock()
	return a.completeClose(inst, a.closeBrowser(inst, i, leaseID), Internal{LeaseID: leaseID})
}

func (a *Adapter) profileDir() string {
	return filepath.Join(a.cfg.DataDir, ProfilesDir, a.cfg.Profile.Name)
}

func waitContext(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func copyTemplate(src, dst string) error {
	info, err := os.Stat(src)
	if err != nil || !info.IsDir() {
		return errors.New("ego template directory missing")
	}
	return filepath.WalkDir(src, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if path == src {
			return os.MkdirAll(dst, 0o700)
		}
		if strings.HasPrefix(entry.Name(), "Singleton") {
			if entry.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if entry.IsDir() {
			return os.MkdirAll(target, info.Mode().Perm())
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		in, err := os.Open(path)
		if err != nil {
			return err
		}
		defer in.Close()
		out, err := os.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, info.Mode().Perm())
		if err != nil {
			return err
		}
		_, copyErr := io.Copy(out, in)
		closeErr := out.Close()
		return errors.Join(copyErr, closeErr)
	})
}
