package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/user"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/zlxlabs/agent-remote-use/client"
	"github.com/zlxlabs/agent-remote-use/internal/tlspin"
	"github.com/zlxlabs/agent-remote-use/lease"
	"github.com/zlxlabs/agent-remote-use/node"
	"github.com/zlxlabs/agent-remote-use/proto"
)

// 顶层 aru doctor（onboarding-ux B3-a）：按本机已有配置判角色，只读自检。
// 控制端检查网关服务、listen.json 地址、带 pin 的 /v1/status、设备摘要；
// 节点端检查节点服务、带 pin 可达性，macOS 另读 permissions.json 与 pmset
// 睡眠设置。不重试、不输出令牌与 pin 原文；--test 走 Agent 令牌申请
// desktop:agent-desktop 租约调一次 list-windows 后必归还。
const (
	doctorNodeServiceLabel = "com.zlxlabs.aru-node"
	doctorNodeServiceUnit  = "aru-node.service"
	doctorReachTimeout     = 10 * time.Second
)

type doctorCheck struct {
	Status string `json:"status"` // ok | warn | fail
	Name   string `json:"name"`
	Detail string `json:"detail"`
	Next   string `json:"next,omitempty"`
}

type doctorDevice struct {
	Name      string           `json:"name"`
	Status    string           `json:"status"`
	Resources []map[string]any `json:"resources"`
	Note      string           `json:"note,omitempty"`
}

type doctorTestResult struct {
	Device  string `json:"device"`
	LeaseID string `json:"lease_id,omitempty"`
	Stage   string `json:"stage"` // acquire | call | release | done
	OK      bool   `json:"ok"`
	Windows *int   `json:"windows,omitempty"`
	Detail  string `json:"detail"`
	Next    string `json:"next,omitempty"`
}

type doctorReport struct {
	Roles   []string          `json:"roles"`
	Checks  []doctorCheck     `json:"checks"`
	Devices []doctorDevice    `json:"devices,omitempty"`
	Test    *doctorTestResult `json:"test,omitempty"`
	Failed  int               `json:"failed_count"`
}

// errNoDoctorRole 是两种配置都不存在时的哨兵：打印「先 aru up 或 aru join」。
var errNoDoctorRole = errors.New("先 aru up 或 aru join：本机没有控制端 config.json，也没有节点 node.json")

// doctorTestHooks 是 --test 闭环的三个远端动作；注入后单测断言调用次序与
// 失败路径必归还，真实实现走 client 包的租约/调用 API。
type doctorTestHooks struct {
	acquire     func(gateway, pin, token, device string) (string, error)
	callWindows func(gateway, pin, token, leaseID string) (json.RawMessage, error)
	release     func(gateway, pin, token, leaseID string) error
}

// doctorDeps 收拢 doctor 的全部外部依赖：goos/uid/外部命令/网卡枚举与
// HTTP 动作都可注入，测试不碰真实 launchctl/systemctl/网络。
type doctorDeps struct {
	goos           string
	run            node.CommandRunner
	home           func() (string, error)
	uid            func() (string, error)
	candidateIPv4s func() ([]netip.Addr, error)
	gatewayStatus  func(gateway, pin, token string) (json.RawMessage, error)
	gatewayReach   func(gateway, pin string) error
	hooks          doctorTestHooks
}

func newDoctorDeps() doctorDeps {
	return doctorDeps{
		goos:           runtime.GOOS,
		run:            upExecCommandRunner{},
		home:           os.UserHomeDir,
		uid:            doctorCurrentUID,
		candidateIPv4s: controlCandidateIPv4s,
		gatewayStatus:  doctorFetchStatus,
		gatewayReach:   doctorReachGateway,
		hooks: doctorTestHooks{
			acquire:     doctorAcquireLease,
			callWindows: doctorCallListWindows,
			release:     doctorReleaseLease,
		},
	}
}

func doctorCurrentUID() (string, error) {
	u, err := user.Current()
	if err != nil {
		return "", err
	}
	return u.Uid, nil
}

func doctorClient(gateway, pin, token string) *client.Client {
	return &client.Client{Gateway: gateway, Token: token, Pin: pin}
}

func doctorFetchStatus(gateway, pin, token string) (json.RawMessage, error) {
	var out json.RawMessage
	err := doctorClient(gateway, pin, token).Do(http.MethodGet, "/v1/status", nil, &out)
	return out, err
}

// doctorReachGateway 只验证「带 pin 可达」：对网关根路径发一次 GET，任何
// HTTP 响应（含 401/404）都算可达；pin 不匹配在 TLS 握手层报 proto 错误。
func doctorReachGateway(gateway, pin string) error {
	hc, err := tlspin.PinnedHTTPClient(gateway, pin, doctorReachTimeout)
	if err != nil {
		return err
	}
	resp, err := hc.Get(strings.TrimRight(gateway, "/") + "/")
	if err != nil {
		return err
	}
	return resp.Body.Close()
}

func doctorAcquireLease(gateway, pin, token, device string) (string, error) {
	body := map[string]any{"device": device, "resources": []string{lease.ResourceDesktop}, "holder": "aru-doctor"}
	var out struct {
		Lease string `json:"lease"`
	}
	if err := doctorClient(gateway, pin, token).Do(http.MethodPost, "/v1/leases", body, &out); err != nil {
		return "", err
	}
	if out.Lease == "" {
		return "", proto.NewError(proto.INTERNAL, "acquire response missing lease handle")
	}
	return out.Lease, nil
}

func doctorCallListWindows(gateway, pin, token, leaseHandle string) (json.RawMessage, error) {
	callID, err := proto.NewID("c_")
	if err != nil {
		return nil, err
	}
	body := map[string]any{
		"call_id": callID, "lease_id": leaseHandle, "resource": lease.ResourceDesktop,
		"tool": "list-windows", "params": map[string]any{},
	}
	var out json.RawMessage
	err = doctorClient(gateway, pin, token).Do(http.MethodPost, "/v1/calls", body, &out)
	return out, err
}

func doctorReleaseLease(gateway, pin, token, leaseHandle string) error {
	body := map[string]any{"lease_id": leaseHandle}
	var out json.RawMessage
	return doctorClient(gateway, pin, token).Do(http.MethodPost, "/v1/leases/release", body, &out)
}

func runDoctor(args []string) int {
	fs := flag.NewFlagSet("doctor", flag.ContinueOnError)
	device := fs.String("device", "", "device name for --test (controller role)")
	config := fs.String("config", "", "explicit node.json path (default: installed node service, then default data dir)")
	runTest := fs.Bool("test", false, "one first closed loop: acquire desktop:agent-desktop, call list-windows, release")
	asJSON := fs.Bool("json", false, "print the structured report as JSON")
	if code := parseOrHelp(fs, "doctor", extraHelpOps()[len(extraHelpOps())-1].Summary, args); code >= 0 {
		return code
	}
	if *runTest && *device == "" {
		fmt.Fprintln(os.Stderr, "doctor --test requires --device <name>")
		return 2
	}
	rep, err := runDoctorReport(newDoctorDeps(), doctorOptions{device: *device, test: *runTest, nodeConfig: *config})
	if err != nil {
		fmt.Fprintln(os.Stderr, err.Error())
		return 1
	}
	if *asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetEscapeHTML(false)
		if err := enc.Encode(rep); err != nil {
			fmt.Fprintln(os.Stderr, err.Error())
			return 1
		}
	} else {
		fmt.Fprint(os.Stdout, renderDoctorText(rep))
	}
	if rep.Failed > 0 {
		fmt.Fprintf(os.Stderr, "doctor-check-failed count=%d\n", rep.Failed)
		return 1
	}
	return 0
}

type doctorOptions struct {
	device     string
	test       bool
	nodeConfig string
}

var errNoTestDevice = errors.New("doctor --test requires the controller config.json; run aru up first")

// doctorLocateNodeConfig 决定 doctor 检查哪个 node.json：显式 --config 优先
// （不可读直接报错）；否则从已安装节点服务定义解析（join 写入服务定义的
// 自定义 --config 由此对 doctor 可见）；两者皆无回落默认数据目录。服务定义
// 存在但解析不出 --config、或指向的文件不可读时 fail fast，错误文本由
// node.InstalledNodeConfigPath 带出定义路径，不静默回落。
func doctorLocateNodeConfig(deps doctorDeps, explicit string) (string, error) {
	if explicit != "" {
		absolute, err := filepath.Abs(explicit)
		if err != nil {
			return "", err
		}
		if _, err := os.ReadFile(absolute); err != nil {
			return "", fmt.Errorf("doctor --config %s 不可读：%w", absolute, err)
		}
		return absolute, nil
	}
	home, err := deps.home()
	if err != nil {
		return "", err
	}
	path, err := node.InstalledNodeConfigPath(node.ServiceLocator{
		Goos: deps.goos, HomeDir: home, Runner: deps.run,
	})
	if err == nil {
		return path, nil
	}
	if errors.Is(err, node.ErrNodeServiceNotFound) {
		return doctorDefaultNodeConfigPath()
	}
	return "", err
}

func doctorDefaultNodeConfigPath() (string, error) {
	dir, err := node.DefaultNodeDataDir()
	if err != nil {
		return "", err
	}
	path, err := filepath.Abs(filepath.Join(dir, node.NodeConfigFilename))
	if err != nil {
		return "", err
	}
	return path, nil
}

// runDoctorReport 按本机配置判角色并跑对应检查组；两者配置都在时两组都跑。
// 配置文件存在但损坏/权限错时整体报错（fail fast），不降级成检查项。
func runDoctorReport(deps doctorDeps, opts doctorOptions) (*doctorReport, error) {
	rep := &doctorReport{}
	controlPath, err := controlConfigPath()
	if err != nil {
		return nil, err
	}
	control, controlExists, err := readControlConfig(controlPath)
	if err != nil {
		return nil, err
	}
	if controlExists {
		rep.Roles = append(rep.Roles, "controller")
	}
	nodeCfgPath, err := doctorLocateNodeConfig(deps, opts.nodeConfig)
	if err != nil {
		return nil, err
	}
	nodeDataDir := filepath.Dir(nodeCfgPath)
	nodeCfg, nodeErr := node.ReadNodeConfig(nodeCfgPath)
	nodeExists := nodeErr == nil
	if nodeErr != nil && !errors.Is(nodeErr, fs.ErrNotExist) {
		return nil, nodeErr
	}
	if nodeExists {
		rep.Roles = append(rep.Roles, "node")
	}
	if !controlExists && !nodeExists {
		return nil, errNoDoctorRole
	}
	if opts.test && !controlExists {
		return nil, errNoTestDevice
	}
	if controlExists {
		runControllerChecks(deps, &control, controlPath, rep)
		if opts.test {
			rep.Test = runDoctorTest(deps, &control, controlPath, opts.device)
		}
	}
	if nodeExists {
		runNodeChecks(deps, nodeCfg, nodeDataDir, rep)
	}
	for _, c := range rep.Checks {
		if c.Status == "fail" {
			rep.Failed++
		}
	}
	if rep.Test != nil && !rep.Test.OK {
		rep.Failed++
	}
	return rep, nil
}

func runControllerChecks(deps doctorDeps, cfg *controlConfigFile, controlPath string, rep *doctorReport) {
	rep.Checks = append(rep.Checks, checkGatewayService(deps))
	rep.Checks = append(rep.Checks, checkListenAddrs(deps))
	status, devices := checkGatewayStatus(deps, cfg, controlPath)
	rep.Checks = append(rep.Checks, status)
	rep.Devices = devices
}

// doctorServiceNames 是同一常驻服务在三个平台的标识：darwin LaunchAgent
// label、linux systemd user unit、windows 计划任务名（网关无 windows 形态）。
type doctorServiceNames struct {
	label             string
	unit              string
	windowsConfigPath string
}

// checkGatewayService 判网关常驻服务是否加载；Windows 控制端没有服务模式。
func checkGatewayService(deps doctorDeps) doctorCheck {
	switch deps.goos {
	case "darwin", "linux":
		return doctorServiceCheck(deps, "gateway-service",
			doctorServiceNames{label: gatewayServiceLabel, unit: gatewayServiceName},
			"aru up --install", "网关可能在前台运行或未安装")
	default:
		return doctorCheck{Status: "warn", Name: "gateway-service",
			Detail: "本平台（" + deps.goos + "）不支持控制端常驻服务，跳过"}
	}
}

// doctorServiceCheck 按 goos 探测服务：darwin launchctl print gui/<uid>/<label>，
// linux systemctl --user is-active <unit>，windows PowerShell 读计划任务状态
// （只判存在与 Running，不解析触发器等 XML 细节）。探测本身失败记 fail。
func doctorServiceCheck(deps doctorDeps, name string, svc doctorServiceNames, next, missingNote string) doctorCheck {
	loaded, probeErr := doctorProbeService(deps, svc)
	if probeErr != nil {
		return doctorCheck{Status: "fail", Name: name, Detail: "服务状态探测失败：" + probeErr.Error()}
	}
	if !loaded {
		return doctorCheck{Status: "warn", Name: name, Detail: missingNote, Next: next}
	}
	return doctorCheck{Status: "ok", Name: name, Detail: "常驻服务已加载"}
}

func doctorProbeService(deps doctorDeps, svc doctorServiceNames) (bool, error) {
	switch deps.goos {
	case "darwin":
		uid, err := deps.uid()
		if err != nil {
			return false, err
		}
		_, err = deps.run.Run("launchctl", "print", "gui/"+uid+"/"+svc.label)
		return err == nil, nil
	case "linux":
		_, err := deps.run.Run("systemctl", "--user", "is-active", svc.unit)
		return err == nil, nil
	case "windows":
		taskName, err := node.WindowsNodeTaskName(svc.windowsConfigPath)
		if err != nil {
			return false, err
		}
		out, err := deps.run.Run("powershell", "-NoProfile", "-NonInteractive", "-Command",
			"(Get-ScheduledTask -TaskName '"+taskName+"').State")
		if err != nil {
			return false, nil
		}
		return strings.TrimSpace(string(out)) == "Running", nil
	default:
		return false, fmt.Errorf("unsupported platform %s", deps.goos)
	}
}

// checkListenAddrs 核对 listen.json 的每个地址仍在本机网卡上；复用 up.go 的
// 候选地址枚举（RFC1918 + Tailscale）。地址漂移记 warn：config.json 的主地址
// 若真失效，gateway-status 检查会报 fail。
func checkListenAddrs(deps doctorDeps) doctorCheck {
	dir, err := defaultGatewayDataDir()
	if err != nil {
		return doctorCheck{Status: "warn", Name: "listen-addrs", Detail: err.Error()}
	}
	lf, err := readControlListenFile(filepath.Join(dir, "listen.json"))
	if err != nil {
		return doctorCheck{Status: "warn", Name: "listen-addrs",
			Detail: "listen.json 读取失败（" + err.Error() + "）", Next: "aru up --install"}
	}
	cands, err := deps.candidateIPv4s()
	if err != nil {
		cands = nil
	}
	var gone []string
	for _, raw := range lf.Addrs {
		hostPart := strings.TrimPrefix(strings.TrimPrefix(raw, "https://"), "http://")
		host, _, splitErr := net.SplitHostPort(hostPart)
		if splitErr != nil {
			gone = append(gone, raw)
			continue
		}
		ip, parseErr := netip.ParseAddr(host)
		if parseErr != nil || !slices.Contains(cands, ip) {
			gone = append(gone, raw)
		}
	}
	if len(gone) > 0 {
		return doctorCheck{Status: "warn", Name: "listen-addrs",
			Detail: "以下监听地址已不在本机网卡上：" + strings.Join(gone, ", "), Next: "aru up --install"}
	}
	return doctorCheck{Status: "ok", Name: "listen-addrs",
		Detail: fmt.Sprintf("listen.json 的 %d 个监听地址都在本机网卡上", len(lf.Addrs))}
}

type doctorStatusBody struct {
	Devices []struct {
		Name            string           `json:"name"`
		Status          string           `json:"status"`
		ProtocolVersion string           `json:"protocol_version"`
		Resources       []map[string]any `json:"resources"`
	} `json:"devices"`
}

// checkGatewayStatus 用 config.json 的地址+pin 带 Agent 令牌请求 /v1/status，
// 区分 pin 不匹配、连不上、令牌被拒与设备协议版本不符；成功时同时产出设备摘要。
func checkGatewayStatus(deps doctorDeps, cfg *controlConfigFile, controlPath string) (doctorCheck, []doctorDevice) {
	token, err := readDoctorToken(resolvedTokenPath(controlPath, cfg.TokenFile))
	if err != nil {
		return doctorCheck{Status: "fail", Name: "gateway-status",
			Detail: "Agent 令牌文件读取失败：" + err.Error()}, nil
	}
	body, err := deps.gatewayStatus(cfg.Gateway, cfg.GatewayPin, token)
	if err != nil {
		return doctorCheck{Status: "fail", Name: "gateway-status", Detail: doctorDescribeErr(err),
			Next: doctorStatusNext(err)}, nil
	}
	var parsed doctorStatusBody
	if err := json.Unmarshal(body, &parsed); err != nil {
		return doctorCheck{Status: "fail", Name: "gateway-status",
			Detail: "/v1/status 响应不可解析：" + err.Error()}, nil
	}
	devices := make([]doctorDevice, 0, len(parsed.Devices))
	var versionBad []string
	var offline []string
	online := 0
	for _, d := range parsed.Devices {
		devices = append(devices, doctorDevice{Name: d.Name, Status: d.Status,
			Resources: d.Resources, Note: doctorDeviceNote(d.Resources)})
		if d.ProtocolVersion != "" && d.ProtocolVersion != proto.ProtocolVersion {
			versionBad = append(versionBad, d.Name+"="+d.ProtocolVersion)
		}
		if d.Status == proto.DeviceOnline {
			online++
		} else {
			offline = append(offline, d.Name+"("+d.Status+")")
		}
	}
	if len(versionBad) > 0 {
		return doctorCheck{Status: "fail", Name: "gateway-status",
			Detail: "以下设备协议版本与本机 aru（" + proto.ProtocolVersion + "）不符：" + strings.Join(versionBad, ", "),
			Next:   "aru version"}, devices
	}
	ck := doctorCheck{Status: "ok", Name: "gateway-status",
		Detail: fmt.Sprintf("网关 status 正常，%d 台设备（%d online）", len(parsed.Devices), online)}
	if len(offline) > 0 {
		ck.Status = "warn"
		ck.Detail = "status 正常，但不在线：" + strings.Join(offline, ", ")
		ck.Next = "aru status"
	}
	return ck, devices
}

// doctorDeviceNote 汇总资源层的非正常状态（隔离原因等），不展开任何屏幕内容。
func doctorDeviceNote(resources []map[string]any) string {
	var notes []string
	for _, r := range resources {
		state, _ := r["state"].(string)
		if state == "" || state == lease.StateAvailable || state == lease.StateLeased {
			continue
		}
		res, _ := r["resource"].(string)
		n := res + ":" + state
		if reason, ok := r["reason"].(string); ok && reason != "" {
			n += "(" + reason + ")"
		}
		notes = append(notes, n)
	}
	return strings.Join(notes, " ")
}

func runNodeChecks(deps doctorDeps, cfg *node.NodeConfigFile, dataDir string, rep *doctorReport) {
	cfgPath := filepath.Join(dataDir, node.NodeConfigFilename)
	if deps.goos == "windows" {
		// 旧版固定名任务在册 → 显式 fail：新版工具不再认识它，PR1 不迁移；
		// 探测故障也报 fail（守卫语义，不降级成 warn）。
		legacy, legacyErr := node.LegacyWindowsNodeTaskPresent(deps.run)
		switch {
		case legacyErr != nil:
			rep.Checks = append(rep.Checks, doctorCheck{Status: "fail", Name: "legacy-node-task",
				Detail: "旧版任务探测失败：" + legacyErr.Error()})
		case legacy:
			rep.Checks = append(rep.Checks, doctorCheck{Status: "fail", Name: "legacy-node-task",
				Detail: node.ErrLegacyWindowsNode.Error(),
				Next:   "按提示手工移除旧版安装后重跑 aru doctor"})
		}
	}
	names := doctorServiceNames{label: doctorNodeServiceLabel, unit: doctorNodeServiceUnit,
		windowsConfigPath: cfgPath}
	loaded := doctorServiceCheck(deps, "node-service", names,
		"aru node run --config "+cfgPath, "节点服务未加载（服务安装失败或被卸载）")
	rep.Checks = append(rep.Checks, loaded)
	rep.Checks = append(rep.Checks, checkNodeGateway(deps, cfg))
	if ck := checkNodeWebbridgeLoopback(dataDir); ck != nil {
		rep.Checks = append(rep.Checks, *ck)
	}
	if deps.goos == "darwin" {
		rep.Checks = append(rep.Checks, checkNodePermissions(deps, dataDir))
		rep.Checks = append(rep.Checks, checkNodeSleep(deps))
	}
}

// checkNodeGateway 用 node.json 的地址+pin 验证网关可达；任何 HTTP 响应都算
// 可达，pin 不匹配与连不上分开报。
func checkNodeGateway(deps doctorDeps, cfg *node.NodeConfigFile) doctorCheck {
	if err := deps.gatewayReach(cfg.Gateway, cfg.GatewayPin); err != nil {
		var pe *proto.Error
		if errors.As(err, &pe) && isDoctorPinCode(pe.Code) {
			return doctorCheck{Status: "fail", Name: "node-gateway",
				Detail: "pin 不匹配：" + pe.Error(), Next: "aru join（重新配对以更新 pin）"}
		}
		return doctorCheck{Status: "fail", Name: "node-gateway",
			Detail: "连不上网关：" + err.Error(), Next: "检查网关主机与网络后重跑 aru doctor"}
	}
	return doctorCheck{Status: "ok", Name: "node-gateway", Detail: "带 pin 可达网关"}
}

// checkNodePermissions 读节点数据目录 permissions.json（节点授权引导写出），
// 不在终端重新探测 TCC；文件不存在记 warn，未就绪记 fail（fail closed 与
// 节点写侧一致）。
func checkNodePermissions(deps doctorDeps, dataDir string) doctorCheck {
	f, err := node.ReadPermissionStateFile(dataDir)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return doctorCheck{Status: "warn", Name: "node-permissions",
				Detail: "permissions.json 不存在：节点还没跑过授权引导",
				Next:   "aru node request-permissions"}
		}
		return doctorCheck{Status: "fail", Name: "node-permissions",
			Detail: "permissions.json 读取失败：" + err.Error()}
	}
	items := make([]string, 0, len(f.Items))
	for k, v := range f.Items {
		items = append(items, k+"="+v)
	}
	slices.Sort(items)
	if f.Error != "" {
		detail := "桌面授权检测失败：" + f.Error
		if !f.Ready {
			detail += "；" + node.PermissionDeniedHint
		}
		return doctorCheck{Status: "fail", Name: "node-permissions", Detail: detail,
			Next: "aru node request-permissions"}
	}
	if !f.Ready {
		return doctorCheck{Status: "fail", Name: "node-permissions",
			Detail: "桌面授权未就绪：" + strings.Join(items, " ") + "；" + node.PermissionDeniedHint,
			Next:   "aru node request-permissions"}
	}
	return doctorCheck{Status: "ok", Name: "node-permissions",
		Detail: "桌面授权已就绪：" + strings.Join(items, " ")}
}

var doctorSleepRe = regexp.MustCompile(`(?m)^\s*sleep\s+(\d+)`)

// checkNodeSleep 读 pmset -g 的系统睡眠设置；非 0 只提示（休眠期间节点不可达）。
func checkNodeSleep(deps doctorDeps) doctorCheck {
	out, err := deps.run.Run("pmset", "-g")
	if err != nil {
		return doctorCheck{Status: "warn", Name: "node-sleep",
			Detail: "无法读取 pmset -g：" + err.Error()}
	}
	m := doctorSleepRe.FindStringSubmatch(string(out))
	if m == nil {
		return doctorCheck{Status: "warn", Name: "node-sleep",
			Detail: "pmset -g 未报告 sleep 配置，无法确认休眠策略"}
	}
	if m[1] != "0" {
		return doctorCheck{Status: "warn", Name: "node-sleep",
			Detail: "系统会休眠（sleep=" + m[1] + "），休眠期间节点不可用",
			Next:   "sudo pmset -a sleep 0"}
	}
	return doctorCheck{Status: "ok", Name: "node-sleep", Detail: "系统不休眠（sleep=0）"}
}

// runDoctorTest 走一次首次闭环：申请 desktop:agent-desktop 租约 → 调
// list-windows → 只取窗口数量 → 归还。申请成功后的任何失败路径都必须归还
// 租约；不重试、不重发。
func runDoctorTest(deps doctorDeps, cfg *controlConfigFile, controlPath, device string) *doctorTestResult {
	res := &doctorTestResult{Device: device, Stage: "acquire"}
	token, err := readDoctorToken(resolvedTokenPath(controlPath, cfg.TokenFile))
	if err != nil {
		res.Detail = "Agent 令牌文件读取失败：" + err.Error()
		return res
	}
	gw, pin := cfg.Gateway, cfg.GatewayPin
	leaseID, err := deps.hooks.acquire(gw, pin, token, device)
	if err != nil {
		res.Detail = doctorDescribeErr(err)
		res.Next = doctorTestNext(err, device)
		return res
	}
	res.LeaseID = leaseID
	result, callErr := deps.hooks.callWindows(gw, pin, token, leaseID)
	if callErr == nil {
		var count int
		count, callErr = doctorWindowCount(result)
		if callErr == nil {
			res.Windows = &count
		}
	}
	if callErr != nil {
		res.Stage = "call"
		res.Detail = doctorDescribeErr(callErr)
		res.Next = doctorTestNext(callErr, device)
		if relErr := deps.hooks.release(gw, pin, token, leaseID); relErr != nil {
			res.Stage = "release"
			res.Detail += "；归还租约失败：" + relErr.Error()
			res.Next = "aru lease release --lease " + leaseID
		} else {
			res.Detail += "；租约已归还"
		}
		return res
	}
	if err := deps.hooks.release(gw, pin, token, leaseID); err != nil {
		res.Stage = "release"
		res.Detail = "归还租约失败：" + err.Error()
		res.Next = "aru lease release --lease " + leaseID
		return res
	}
	res.Stage = "done"
	res.OK = true
	res.Detail = fmt.Sprintf("list-windows 返回 %d 个窗口；租约已归还", *res.Windows)
	return res
}

// doctorWindowCount 从调用响应取窗口数量：只认 SUCCEEDED，工具输出须为
// 上游 list-windows 形状（顶层带 data 数组，与 adapter/desktop 的录制一致），
// 不读任何标题。
func doctorWindowCount(result json.RawMessage) (int, error) {
	var body struct {
		Status string          `json:"status"`
		Error  string          `json:"error"`
		Result json.RawMessage `json:"result"`
	}
	if err := json.Unmarshal(result, &body); err != nil {
		return 0, fmt.Errorf("调用结果不是 JSON：%w", err)
	}
	if body.Status != proto.CallSucceeded {
		if body.Error != "" {
			return 0, fmt.Errorf("list-windows 失败（%s）", body.Error)
		}
		return 0, fmt.Errorf("list-windows 状态 %s，无结果", body.Status)
	}
	var tool struct {
		Data []json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(body.Result, &tool); err != nil {
		return 0, fmt.Errorf("list-windows 输出不是预期的 JSON 对象：%w", err)
	}
	return len(tool.Data), nil
}

// doctorDescribeErr 把错误翻成到达层级的说明；pin 族优先，协议错误取错误码，
// 其余按连接失败。
func doctorDescribeErr(err error) string {
	var pe *proto.Error
	if errors.As(err, &pe) {
		if isDoctorPinCode(pe.Code) {
			return "pin 不匹配：" + pe.Error()
		}
		switch pe.Code {
		case proto.BUSY:
			return "租约忙：" + pe.Error()
		case proto.PERMISSION_MISSING:
			return "权限缺失：" + pe.Error()
		case proto.TOOL_UNAVAILABLE:
			return "工具不可用：" + pe.Error()
		case proto.UNAUTHORIZED:
			return "令牌被拒：" + pe.Error()
		case proto.DEVICE_UNAVAILABLE:
			return "设备不可用：" + pe.Error()
		}
		return pe.Error()
	}
	return "连接失败：" + err.Error()
}

func doctorTestNext(err error, device string) string {
	var pe *proto.Error
	if errors.As(err, &pe) {
		switch pe.Code {
		case proto.BUSY:
			return "aru doctor --device " + device + " --test（稍后重试）"
		case proto.PERMISSION_MISSING:
			return "aru node request-permissions"
		case proto.TOOL_UNAVAILABLE:
			return "aru doctor（查看节点权限状态）"
		case proto.UNAUTHORIZED:
			return "aru admin token list（核对 Agent 令牌的设备资源白名单）"
		}
	}
	return ""
}

func doctorStatusNext(err error) string {
	var pe *proto.Error
	if errors.As(err, &pe) {
		if isDoctorPinCode(pe.Code) {
			return "aru gateway tls-pin（与本机 config.json 的 gateway_pin 对比）"
		}
		if pe.Code == proto.UNAUTHORIZED {
			return "aru up（重新生成 config.json 与令牌）"
		}
		return ""
	}
	return "aru up --install"
}

func isDoctorPinCode(code string) bool {
	return code == proto.GATEWAY_PIN_MISMATCH || code == proto.GATEWAY_PIN_INVALID ||
		code == proto.GATEWAY_PIN_REQUIRES_HTTPS
}

func readDoctorToken(path string) (string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	token := strings.TrimSpace(string(raw))
	if token == "" {
		return "", fmt.Errorf("token file %s is empty", path)
	}
	return token, nil
}

// renderDoctorText 渲染文本报告：每个检查一行 `<status> <name>: <detail>`，
// warn/fail 同行附下一步命令；设备摘要与 --test 结果各占一行。
func renderDoctorText(rep *doctorReport) string {
	var b strings.Builder
	for _, c := range rep.Checks {
		b.WriteString(c.Status + " " + c.Name + ": " + c.Detail)
		if c.Next != "" {
			b.WriteString("（下一步：" + c.Next + "）")
		}
		b.WriteString("\n")
	}
	for _, d := range rep.Devices {
		b.WriteString("device " + d.Name + ": " + d.Status + " resources=" + strconv.Itoa(len(d.Resources)))
		if d.Note != "" {
			b.WriteString("（" + d.Note + "）")
		}
		b.WriteString("\n")
	}
	if t := rep.Test; t != nil {
		status := "ok"
		if !t.OK {
			status = "fail"
		}
		b.WriteString(status + " doctor-test: device " + t.Device)
		if t.Windows != nil {
			b.WriteString(" windows=" + strconv.Itoa(*t.Windows))
		}
		b.WriteString(" " + t.Detail)
		if t.Next != "" {
			b.WriteString("（下一步：" + t.Next + "）")
		}
		b.WriteString("\n")
	}
	return b.String()
}
