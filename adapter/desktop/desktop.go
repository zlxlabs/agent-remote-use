package desktop

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"time"

	desktopdecl "github.com/zlxlabs/agent-remote-use/adapter/desktop/decl"
	"github.com/zlxlabs/agent-remote-use/proto"
)

const sessionKey = "_aru_session"

type toolSpec struct {
	flags       []string
	boolFlags   map[string]bool
	positionals []string
	defaults    map[string]string
	outputPos   bool
}

var tools = map[string]toolSpec{
	"list-windows":  {flags: []string{"app"}},
	"list-displays": {},
	"list-apps":     {},
	"snapshot": {
		flags:     []string{"window-id", "app", "max-depth", "i"},
		boolFlags: map[string]bool{"i": true},
		defaults:  map[string]string{"max-depth": "25"},
	},
	"screenshot": {flags: []string{"window-id", "app"}, outputPos: true},
	"set-value":  {flags: []string{"headed"}, boolFlags: map[string]bool{"headed": true}, positionals: []string{"ref", "value"}},
	"get":        {flags: []string{"property"}, positionals: []string{"ref"}},
	"press":      {flags: []string{"app", "window-id", "headed"}, boolFlags: map[string]bool{"headed": true}, positionals: []string{"keys"}},
	"type":       {flags: []string{"headed"}, boolFlags: map[string]bool{"headed": true}, positionals: []string{"ref", "text"}},
	"clear":      {positionals: []string{"ref"}},
	"click":      {flags: []string{"headed"}, boolFlags: map[string]bool{"headed": true}, positionals: []string{"ref"}},
}

func forbiddenParam(k string) string {
	switch k {
	case "session", "--session", sessionKey:
		return "is filled by the node with the lease id"
	case "trace", "--trace", "debug", "--debug", "screenshot", "--screenshot", "path", "--path":
		return "can write an arbitrary path and is not exposed"
	case "batch", "--batch":
		return "can wrap arbitrary actions and is not exposed"
	default:
		return ""
	}
}

func (s toolSpec) allows(k string) bool {
	for _, f := range s.flags {
		if f == k {
			return true
		}
	}
	for _, f := range s.positionals {
		if f == k {
			return true
		}
	}
	return false
}

type Config struct {
	Bin     string
	DataDir string
	// SessionInteractive 报告本进程所在桌面会话是否交互（窗口列表为空时 Health
	// 要结合它判定，不能把 Session 0 的空列表当正常）。nil 表示无法确认。
	SessionInteractive func() (bool, error)
}

type Adapter struct {
	Bin                string
	DataDir            string
	SessionInteractive func() (bool, error)
	lookBin            func() (string, error)
	execer             func(bin string, argv []string) ([]byte, error)
	goos               func() string
}

func New(cfg Config) *Adapter {
	return &Adapter{Bin: cfg.Bin, DataDir: cfg.DataDir, SessionInteractive: cfg.SessionInteractive, goos: func() string { return runtime.GOOS }}
}

func (*Adapter) Decl() proto.AdapterDecl { return desktopdecl.Declaration }

func (*Adapter) NoSessionCleanupReason() string {
	return "agent-desktop has no session cleanup; abnormal end quarantines desktop per design"
}

func BinaryName(goos string) string {
	if goos == "windows" {
		return "agent-desktop-win32-x64.exe"
	}
	return "agent-desktop"
}

func (a *Adapter) ResolveBin() (string, error) {
	if a.lookBin != nil {
		return a.lookBin()
	}
	if a.Bin != "" {
		abs, err := filepath.Abs(a.Bin)
		if err != nil {
			return "", err
		}
		st, err := os.Stat(abs)
		if err != nil || st.IsDir() {
			return abs, proto.NewError(proto.TOOL_UNAVAILABLE, "agent-desktop not found")
		}
		resolved, err := filepath.EvalSymlinks(abs)
		if err != nil {
			return "", err
		}
		return resolved, nil
	}
	name := BinaryName(runtime.GOOS)
	var cands []string
	if a.DataDir != "" {
		cands = append(cands, filepath.Join(a.DataDir, "bin", name))
	}
	if exe, err := os.Executable(); err == nil {
		cands = append(cands, filepath.Join(filepath.Dir(exe), "bin", name))
	}
	cands = append(cands, filepath.Join("bin", name))
	for _, c := range cands {
		st, err := os.Stat(c)
		if err != nil || st.IsDir() {
			continue
		}
		abs, err := filepath.Abs(c)
		if err != nil {
			return "", err
		}
		resolved, err := filepath.EvalSymlinks(abs)
		if err != nil {
			return "", err
		}
		return resolved, nil
	}
	return "", proto.NewError(proto.PERMISSION_MISSING, "agent-desktop binary not found")
}

func BindSession(params []byte, leaseID string) ([]byte, error) {
	if leaseID == "" {
		return nil, proto.NewError(proto.BAD_REQUEST, "lease id required for desktop session")
	}
	raw, err := parseObject(params)
	if err != nil {
		return nil, err
	}
	for _, k := range []string{"session", "--session", sessionKey} {
		if _, ok := raw[k]; ok {
			return nil, proto.NewError(proto.BAD_REQUEST, "parameter not allowed: "+k+" is filled by the node with the lease id; use device_tools to list allowed parameters")
		}
	}
	b, err := json.Marshal(leaseID)
	if err != nil {
		return nil, err
	}
	raw[sessionKey] = b
	return json.Marshal(raw)
}

func TakeSession(params []byte) (session string, rest []byte, err error) {
	raw, err := parseObject(params)
	if err != nil {
		return "", nil, err
	}
	if v, ok := raw[sessionKey]; ok {
		if err := json.Unmarshal(v, &session); err != nil {
			return "", nil, proto.NewError(proto.BAD_REQUEST, "invalid session")
		}
		delete(raw, sessionKey)
	}
	rest, err = json.Marshal(raw)
	return session, rest, err
}

func BuildArgv(tool string, params []byte, session, dataDir string) ([]string, error) {
	return buildArgv(runtime.GOOS, tool, params, session, dataDir)
}

func buildArgv(goos, tool string, params []byte, session, dataDir string) ([]string, error) {
	if tool == "batch" {
		return nil, proto.NewError(proto.BAD_REQUEST, "batch is not declared: batch can wrap arbitrary actions and is not exposed; use device_tools to list available actions and parameters")
	}
	spec, ok := tools[tool]
	if !ok {
		return nil, proto.NewError(proto.BAD_REQUEST, "unknown desktop tool")
	}
	if session == "" {
		return nil, proto.NewError(proto.BAD_REQUEST, "session required")
	}
	raw, err := parseObject(params)
	if err != nil {
		return nil, err
	}
	for k := range raw {
		if reason := forbiddenParam(k); reason != "" {
			return nil, proto.NewError(proto.BAD_REQUEST, "parameter not allowed: "+k+" "+reason+"; use device_tools to list allowed parameters")
		}
		if !spec.allows(k) {
			return nil, proto.NewError(proto.BAD_REQUEST, "parameter not allowed: "+k+" is not declared for action "+tool+"; use device_tools to list available actions and parameters")
		}
	}
	argv := []string{tool}
	for _, f := range spec.flags {
		v, ok := raw[f]
		if !ok {
			if def, ok := spec.defaults[f]; ok {
				argv = append(argv, "--"+f, def)
			}
			continue
		}
		if spec.boolFlags[f] {
			var b bool
			if err := json.Unmarshal(v, &b); err != nil {
				return nil, proto.NewError(proto.BAD_REQUEST, "invalid flag "+f)
			}
			if b {
				if len(f) == 1 {
					argv = append(argv, "-"+f)
				} else {
					argv = append(argv, "--"+f)
				}
			}
			continue
		}
		s, err := jsonToArg(v)
		if err != nil {
			return nil, err
		}
		argv = append(argv, "--"+f, s)
	}
	if goos == "darwin" {
		// 桌面资源按设备独占，不靠 session 隔离。launchd 真机对照中，带 --session 的 snapshot 被拒；
		// 不带 session 成功，zsh 包装也未通过，因此 macOS 不向 agent-desktop 传此参数。
	} else {
		argv = append(argv, "--session", session)
	}
	if len(spec.positionals) > 0 {
		argv = append(argv, "--")
		for _, p := range spec.positionals {
			v, ok := raw[p]
			if !ok {
				return nil, proto.NewError(proto.BAD_REQUEST, "missing positional parameter: "+p)
			}
			s, err := jsonToArg(v)
			if err != nil {
				return nil, err
			}
			argv = append(argv, s)
		}
	}
	if spec.outputPos {
		out, err := leaseScreenshotPath(dataDir, session)
		if err != nil {
			return nil, err
		}
		argv = append(argv, out)
	}
	return argv, nil
}

func leaseScreenshotPath(dataDir, session string) (string, error) {
	if dataDir == "" {
		dataDir = os.TempDir()
	}
	dir := filepath.Join(dataDir, "leases", session)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	// 同一租约的并发调用不能覆盖彼此还未上传的截图。
	return filepath.Join(dir, "screenshot-"+rand.Text()+".png"), nil
}

func (a *Adapter) Invoke(tool string, params []byte) ([]byte, error) {
	session, rest, err := TakeSession(params)
	if err != nil {
		return nil, err
	}
	argv, err := buildArgv(a.goos(), tool, rest, session, a.DataDir)
	if err != nil {
		return nil, err
	}
	bin, err := a.ResolveBin()
	if err != nil {
		return nil, err
	}
	return a.run(bin, argv)
}

func (a *Adapter) Health() error {
	_, out := a.health(false)
	return out.err
}

// DoctorHealth 深度探测窗口截图和快照；截图超时作为提示返回并继续探测快照。
func (a *Adapter) DoctorHealth() (string, error) {
	note, out := a.health(true)
	return note, out.err
}

func (a *Adapter) health(deepProbe bool) (string, probeOutcome) {
	bin, err := a.ResolveBin()
	if err != nil {
		if proto.Is(err, proto.TOOL_UNAVAILABLE) {
			return "", probeOutcome{err: err}
		}
		return "", probeOutcome{err: proto.NewError(proto.PERMISSION_MISSING, err.Error())}
	}
	out, err := a.run(bin, []string{"list-windows"})
	if probe := healthProbeFailure("list-windows", out, err); probe.err != nil {
		return "", probe
	}
	windows, err := parseWindows(out)
	if err != nil {
		return "", probeOutcome{err: proto.NewError(proto.PERMISSION_MISSING, "list-windows unexpected output: "+err.Error())}
	}
	if len(windows) == 0 {
		// Session 0 / SSH 假成功的特征是 ok 且列表为空；只有确认交互会话才允许空列表。
		return "", probeOutcome{err: a.emptyDesktopVerdict()}
	}
	var note string
	if deepProbe {
		var probeWindow *windowInfo
		for i := range windows {
			if windows[i].Accessible {
				probeWindow = &windows[i]
				break
			}
		}
		if probeWindow == nil {
			return "no accessible window to probe", probeOutcome{}
		}
		out, err = a.run(bin, []string{"screenshot", "--window-id", probeWindow.ID})
		if probe := healthProbeFailure("screenshot", out, err); probe.err != nil {
			if upstreamErrorCode(out) != "TIMEOUT" {
				return "", probe
			}
			note = "capture timeout: agent-desktop screenshot exceeded its upstream time limit"
		}
		out, err = a.run(bin, []string{"snapshot", "--window-id", probeWindow.ID})
		if probe := healthProbeFailure("snapshot", out, err); probe.err != nil {
			return note, probe
		}
	}
	return note, probeOutcome{}
}

// emptyDesktopVerdict：空窗口列表只有在确认交互会话时才判健康；
// 非交互或无法确认一律不可用（无法确认判不可用，不判可用）。
func (a *Adapter) emptyDesktopVerdict() error {
	reason := "empty window list, session interactivity unconfirmed"
	if a.SessionInteractive != nil {
		ok, err := a.SessionInteractive()
		if err != nil {
			reason += ": " + err.Error()
		} else if ok {
			return nil
		} else {
			reason = "empty window list in non-interactive session"
		}
	}
	return proto.NewError(proto.DEVICE_UNAVAILABLE, reason)
}

// healthProbeFailure 将普通权限拒绝映射为缺权限。
// surface_read 且 ax_error=-25211 是授权对不上当前程序，开关显示开着也可能无效；
// 它带 transient 标记，供 ProbeDebounce 去抖（#273），其他失败立即生效。
// 其他 surface_read 加 retry=safe 以及 TIMEOUT 映射为工具不可用。
func healthProbeFailure(tool string, out []byte, err error) probeOutcome {
	var response struct {
		Error struct {
			Code    string `json:"code"`
			Details struct {
				Kind    string `json:"kind"`
				AXError int    `json:"ax_error"`
			} `json:"details"`
			Disposition struct {
				Retry string `json:"retry"`
			} `json:"disposition"`
		} `json:"error"`
	}
	if json.Unmarshal(out, &response) == nil && response.Error.Code == "PERM_DENIED" {
		if response.Error.Details.Kind == "surface_read" && response.Error.Details.AXError == -25211 {
			return probeOutcome{err: proto.NewError(proto.PERMISSION_MISSING, tool+": authorization does not match the current program; the privacy toggle may show enabled while remaining ineffective, see docs/deploy.md"), transient: true}
		}
		if response.Error.Details.Kind == "surface_read" && response.Error.Disposition.Retry == "safe" {
			return probeOutcome{err: proto.NewError(proto.TOOL_UNAVAILABLE, tool+": upstream temporary accessibility surface read failure; safe to check again on the next health probe")}
		}
		return probeOutcome{err: proto.NewError(proto.PERMISSION_MISSING, tool+": "+excerpt(out))}
	}
	switch upstreamErrorCode(out) {
	case "PERM_DENIED":
		return probeOutcome{err: proto.NewError(proto.PERMISSION_MISSING, tool+": "+excerpt(out))}
	case "TIMEOUT":
		return probeOutcome{err: proto.NewError(proto.TOOL_UNAVAILABLE, tool+": upstream TIMEOUT")}
	}
	if bytes.Contains(out, []byte("PERM_DENIED")) {
		return probeOutcome{err: proto.NewError(proto.PERMISSION_MISSING, tool+": "+excerpt(out))}
	}
	if err != nil {
		return probeOutcome{err: healthProbeError(tool, err)}
	}
	return probeOutcome{}
}

func upstreamErrorCode(out []byte) string {
	var response struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if json.Unmarshal(out, &response) != nil {
		return ""
	}
	return response.Error.Code
}

// healthProbeError 保留非权限错误的既有分类和上游错误信息。
func healthProbeError(tool string, err error) error {
	var pe *proto.Error
	if errors.As(err, &pe) && pe.Message != "" {
		return proto.NewError(proto.PERMISSION_MISSING, tool+": "+pe.Message)
	}
	return proto.NewError(proto.PERMISSION_MISSING, tool+": "+err.Error())
}

func (a *Adapter) run(bin string, argv []string) ([]byte, error) {
	if a.execer != nil {
		return a.execer(bin, argv)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, argv...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	out := stdout.Bytes()
	if err != nil {
		// 上游非零退出：结构化错误带上 stderr/stdout 原文，只返回调用方，不进日志。
		msg := "agent-desktop " + err.Error()
		if len(stderr.Bytes()) > 0 {
			msg += "\nstderr: " + excerpt(stderr.Bytes())
		}
		if len(stdout.Bytes()) > 0 {
			msg += "\nstdout: " + excerpt(stdout.Bytes())
		}
		return out, proto.NewError(proto.INTERNAL, msg)
	}
	return out, nil
}

const errorExcerptMax = 4096

func excerpt(b []byte) string {
	b = bytes.TrimSpace(b)
	if len(b) > errorExcerptMax {
		return string(b[:errorExcerptMax]) + "\n...(truncated)"
	}
	return string(b)
}

func parseObject(params []byte) (map[string]json.RawMessage, error) {
	raw := map[string]json.RawMessage{}
	params = bytes.TrimSpace(params)
	if len(params) == 0 || bytes.Equal(params, []byte("null")) {
		return raw, nil
	}
	if err := json.Unmarshal(params, &raw); err != nil {
		return nil, proto.NewError(proto.BAD_REQUEST, "desktop params must be object")
	}
	return raw, nil
}

func jsonToArg(v json.RawMessage) (string, error) {
	v = bytes.TrimSpace(v)
	if len(v) == 0 {
		return "", proto.NewError(proto.BAD_REQUEST, "empty param")
	}
	if v[0] == '"' {
		var s string
		if err := json.Unmarshal(v, &s); err != nil {
			return "", proto.NewError(proto.BAD_REQUEST, err.Error())
		}
		return s, nil
	}
	if v[0] == 't' || v[0] == 'f' || v[0] == '[' || v[0] == '{' {
		return "", proto.NewError(proto.BAD_REQUEST, "unsupported param type")
	}
	return string(v), nil
}

// parseWindows 严格解析 list-windows 输出：顶层对象必须带 "data" 数组，
// 每个窗口对象必须带可用的 id。缺少 accessible 字段时按可探测处理。
func parseWindows(out []byte) ([]windowInfo, error) {
	var top map[string]json.RawMessage
	if err := json.Unmarshal(out, &top); err != nil {
		return nil, errors.New("output is not a JSON object")
	}
	raw, ok := top["data"]
	if !ok {
		return nil, errors.New(`no "data" field`)
	}
	var wins []json.RawMessage
	if err := json.Unmarshal(raw, &wins); err != nil {
		return nil, errors.New(`"data" is not an array`)
	}
	windows := make([]windowInfo, 0, len(wins))
	for _, w := range wins {
		var entry struct {
			ID         json.RawMessage `json:"id"`
			Accessible *bool           `json:"accessible"`
		}
		if json.Unmarshal(w, &entry) != nil {
			return nil, errors.New("window entry is not an object")
		}
		if len(entry.ID) == 0 || bytes.Equal(entry.ID, []byte("null")) {
			return nil, errors.New("window entry has no id")
		}
		s, err := jsonToArg(entry.ID)
		if err != nil {
			return nil, err
		}
		accessible := entry.Accessible == nil || *entry.Accessible
		windows = append(windows, windowInfo{ID: s, Accessible: accessible})
	}
	return windows, nil
}

type windowInfo struct {
	ID         string
	Accessible bool
}
