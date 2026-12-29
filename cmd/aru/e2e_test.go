package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/zlxlabs/agent-remote-use/client"
	"github.com/zlxlabs/agent-remote-use/internal/testfake"
)

var aruBin string

// fakeDesktopBin 写一个只应答 list-windows 的假 agent-desktop（响应形状
// 与真实上游一致）：节点 --desktop-bin 挂上后 hello 才声明 desktop:agent-desktop，
// 授予谓词才放行该资源（#17）。不被真实调用，仅做互斥锁。
func fakeDesktopBin(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "agent-desktop")
	script := "#!/bin/sh\n" +
		"if [ \"$1\" = \"list-windows\" ]; then echo '{\"command\":\"list-windows\",\"data\":[{\"id\":\"1\",\"title\":\"Synthetic title\",\"app_name\":\"Synthetic app\",\"pid\":1,\"bounds\":{},\"is_focused\":false,\"visible\":true,\"accessible\":true,\"process_instance\":\"synthetic-process\"}],\"ok\":true,\"version\":\"1.0.2\"}'; exit 0; fi\n" +
		"exit 1\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin
}

func writeFakeWebBridge(t *testing.T, dest string) {
	t.Helper()
	if err := testfake.WriteCommand(dest, testfake.KindWebBridge); err != nil {
		t.Fatalf("write fake WebBridge: %v", err)
	}
}

// writeWebbridgeProfiles 写 webbridge.json（上游为测试二进制自执行的假 WebBridge），
// 让节点 hello 声明 browser:webbridge:<name> 资源（#17 授予谓词消费真实声明）。
func writeWebbridgeProfiles(t *testing.T, nodeDir string, names ...string) {
	t.Helper()
	fake := filepath.Join(t.TempDir(), "fake-webbridge")
	writeFakeWebBridge(t, fake)
	type profile struct {
		Name    string   `json:"name"`
		Command string   `json:"command"`
		Args    []string `json:"args,omitempty"`
	}
	profiles := make([]profile, 0, len(names))
	for _, n := range names {
		profiles = append(profiles, profile{Name: n, Command: fake,
			Args: []string{"--addr", "127.0.0.1:{port}", "--capture", filepath.Join(t.TempDir(), n+".jsonl")}})
	}
	config, err := json.Marshal(struct {
		Profiles any `json:"profiles"`
	}{Profiles: profiles})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(nodeDir, "webbridge.json"), config, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestMain(m *testing.M) {
	client.InviteRelease = version
	os.Exit(testMain(m))
}

func testMain(m *testing.M) int {
	testfake.ExecHelper()
	if os.Getenv("ARU_TEST_UNIX_LOCK_HOLDER") == "1" && len(os.Args) == 4 && os.Args[1] == "-test.run=^TestUnixLifecycleLockAcrossProcesses$" && os.Args[2] == "--" {
		return m.Run()
	}
	dir, err := os.MkdirTemp("", "aru-bin-")
	if err != nil {
		panic(err)
	}
	defer os.RemoveAll(dir)
	aruBin = filepath.Join(dir, "aru")
	cmd := exec.Command("go", "build", "-o", aruBin, "github.com/zlxlabs/agent-remote-use/cmd/aru")
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0", "GOFLAGS=-buildvcs=false")
	if out, err := cmd.CombinedOutput(); err != nil {
		panic(string(out) + err.Error())
	}
	return m.Run()
}

func TestE2EAcquireCallRelease(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	admin := strings.TrimSpace(string(runCLI(t, aruBin, "gateway", "init", "--data-dir", dir)))
	if admin == "" {
		t.Fatal("empty admin token")
	}

	gw := exec.Command(aruBin, "gateway", "run", "--listen", "127.0.0.1:0", "--data-dir", dir)
	addr := startAndWait(t, gw, "listening on ")
	gwURL := "http://" + addr

	agentRaw := runCLI(t, aruBin, "admin", "token", "create", "--kind", "agent", "--user", "u1", "--resources", "mac1:echo", "--gateway", gwURL, "--token", admin)
	var agentOut struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(agentRaw, &agentOut); err != nil {
		t.Fatal(err, string(agentRaw))
	}
	devRaw := runCLI(t, aruBin, "admin", "device", "add", "--name", "mac1", "--gateway", gwURL, "--token", admin)
	var devOut struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(devRaw, &devOut); err != nil {
		t.Fatal(err, string(devRaw))
	}

	nodeDir := t.TempDir()
	nd := exec.Command(aruBin, "node", "run",
		"--gateway", gwURL, "--token", devOut.Token, "--device", "mac1",
		"--data-dir", nodeDir, "--enable-echo")
	startAndWait(t, nd, "connected boot_id=")
	waitCLIStatus(t, gwURL, admin, "mac1", "online")

	outside, outsideErr := exec.Command(aruBin, "lease", "acquire", "--holder", "aru-test", "--device", "mac1", "--resource", "desktop:agent-desktop", "--gateway", gwURL, "--token", agentOut.Token).CombinedOutput()
	if outsideErr == nil || !bytes.Contains(outside, []byte("UNAUTHORIZED")) {
		t.Fatalf("outside-whitelist acquire err=%v output=%s", outsideErr, outside)
	}

	params := `{"message":"hello-aru"}`
	leaseRaw := runCLI(t, aruBin, "lease", "acquire", "--holder", "aru-test", "--device", "mac1", "--resource", "echo", "--gateway", gwURL, "--token", agentOut.Token)
	var leaseOut struct {
		LeaseID string `json:"lease"`
	}
	if err := json.Unmarshal(leaseRaw, &leaseOut); err != nil {
		t.Fatal(err, string(leaseRaw))
	}

	callRaw := runCLI(t, aruBin, "call",
		"--lease", leaseOut.LeaseID, "--resource", "echo", "--tool", "echo",
		"--params", params, "--call-id", "c_e2e_1",
		"--gateway", gwURL, "--token", agentOut.Token)
	var callOut struct {
		Status string          `json:"status"`
		Result json.RawMessage `json:"result"`
	}
	if err := json.Unmarshal(callRaw, &callOut); err != nil {
		t.Fatal(err, string(callRaw))
	}
	if callOut.Status != "SUCCEEDED" {
		t.Fatalf("status=%s body=%s", callOut.Status, callRaw)
	}
	var echoed struct {
		Tool   string          `json:"tool"`
		Params json.RawMessage `json:"params"`
	}
	if err := json.Unmarshal(callOut.Result, &echoed); err != nil {
		t.Fatal(err, string(callOut.Result))
	}
	if echoed.Tool != "echo" {
		t.Fatalf("tool=%s", echoed.Tool)
	}
	if !bytes.Equal(echoed.Params, []byte(params)) {
		t.Fatalf("params bytes want %s got %s", params, echoed.Params)
	}

	logb, err := os.ReadFile(filepath.Join(nodeDir, "echo-invocations.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(logb, []byte(`"tool":"echo"`)) || !bytes.Contains(logb, []byte(params)) {
		t.Fatalf("invocation log=%s", logb)
	}

	_ = runCLI(t, aruBin, "lease", "release", "--lease", leaseOut.LeaseID, "--gateway", gwURL, "--token", agentOut.Token)
	// 归还走回收序列，draining 视为暂时被占：--wait 排队，回收完成后授予。
	again := runCLI(t, aruBin, "lease", "acquire", "--holder", "aru-test", "--device", "mac1", "--resource", "echo",
		"--wait", "30s", "--gateway", gwURL, "--token", agentOut.Token)
	var againOut struct {
		LeaseID string `json:"lease"`
	}
	if err := json.Unmarshal(again, &againOut); err != nil {
		t.Fatal(err, string(again))
	}
	if againOut.LeaseID == "" || againOut.LeaseID == leaseOut.LeaseID {
		t.Fatalf("expected new lease, got %s", againOut.LeaseID)
	}
}

func TestE2EEvidenceMissingArtifact(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	admin := strings.TrimSpace(string(runCLI(t, aruBin, "gateway", "init", "--data-dir", dir)))
	gwURL := startGatewayProc(t, dir)
	agent := mustAgentToken(t, gwURL, admin, "u1", "mac1:echo", "")
	stop, _ := startNodeProc(t, gwURL, mustDeviceToken(t, gwURL, admin, "mac1"), "mac1", t.TempDir())
	defer stop()
	waitCLIStatus(t, gwURL, admin, "mac1", "online")
	var lease struct {
		LeaseID string `json:"lease"`
	}
	if err := json.Unmarshal(runCLI(t, aruBin, "lease", "acquire", "--holder", "aru-test", "--device", "mac1", "--resource", "echo", "--gateway", gwURL, "--token", agent), &lease); err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(t.TempDir(), "note.txt")
	if err := os.WriteFile(src, []byte("e2e-evidence-bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	var put struct {
		FileID string `json:"file_id"`
	}
	if err := json.Unmarshal(runCLI(t, aruBin, "file", "put", src, "--lease", lease.LeaseID, "--resource", "echo", "--gateway", gwURL, "--token", agent), &put); err != nil || put.FileID == "" {
		t.Fatal(err, put.FileID)
	}
	outDir := filepath.Join(t.TempDir(), "evidence")
	runCLI(t, aruBin, "evidence", lease.LeaseID, "--out", outDir, "--gateway", gwURL, "--token", agent)
	if _, err := os.Stat(filepath.Join(outDir, "files", put.FileID, "note.txt")); err != nil {
		t.Fatalf("positive export missing member: %v", err)
	}
	if err := os.Remove(filepath.Join(dir, "files", put.FileID)); err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest(http.MethodGet, gwURL+"/v1/leases/"+strings.SplitN(lease.LeaseID, ".", 2)[0]+"/evidence", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+agent)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode == http.StatusOK || !bytes.Contains(raw, []byte("EVIDENCE_INCOMPLETE")) {
		t.Fatalf("missing artifact status=%d body=%s", resp.StatusCode, raw)
	}
	failed := runExpectFail(t, aruBin, "evidence", lease.LeaseID, "--out", filepath.Join(t.TempDir(), "miss"), "--gateway", gwURL, "--token", agent)
	if !bytes.Contains(failed, []byte("EVIDENCE_INCOMPLETE")) {
		t.Fatalf("aru evidence want EVIDENCE_INCOMPLETE, got %s", failed)
	}
}

func TestGatewayRunMissingFlagsBinary(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	out, err := exec.Command(aruBin, "gateway", "run", "--data-dir", dir).CombinedOutput()
	if err == nil {
		t.Fatalf("expected failure, got %s", out)
	}
	if !bytes.Contains(out, []byte("listen")) {
		t.Fatalf("output=%s", out)
	}
	out, err = exec.Command(aruBin, "gateway", "run", "--listen", "127.0.0.1:0").CombinedOutput()
	if err == nil {
		t.Fatalf("expected failure, got %s", out)
	}
	if !bytes.Contains(out, []byte("data-dir")) {
		t.Fatalf("output=%s", out)
	}
}

func runCLI(t *testing.T, bin string, args ...string) []byte {
	t.Helper()
	cmd := exec.Command(bin, args...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%s %s: %v\n%s", bin, strings.Join(args, " "), err, out)
	}
	return out
}

func startAndWait(t *testing.T, cmd *exec.Cmd, needle string) string {
	t.Helper()
	r, w := io.Pipe()
	cmd.Stdout = w
	cmd.Stderr = w
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	found := make(chan string, 1)
	go func() {
		sc := bufio.NewScanner(r)
		sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
		for sc.Scan() {
			line := sc.Text()
			if i := strings.Index(line, needle); i >= 0 {
				select {
				case found <- strings.TrimSpace(line[i+len(needle):]):
				default:
				}
			}
		}
	}()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if cmd.Process != nil {
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			_, _ = cmd.Process.Wait()
		}
		_ = w.Close()
	})
	select {
	case v := <-found:
		return v
	case <-time.After(15 * time.Second):
		t.Fatalf("timeout waiting for %q", needle)
		return ""
	}
}

// aruProcess keeps a single owner of Wait. The exit broadcast is sent only
// after os/exec has drained both output streams (#181).
type aruProcess struct {
	cmd     *exec.Cmd
	mu      sync.Mutex
	out     bytes.Buffer
	exited  chan struct{}
	exitErr error
}

type processOutput struct{ p *aruProcess }

func (w processOutput) Write(b []byte) (int, error) {
	w.p.mu.Lock()
	defer w.p.mu.Unlock()
	return w.p.out.Write(b)
}

func startCapturedARU(t *testing.T, cmd *exec.Cmd) *aruProcess {
	t.Helper()
	p := &aruProcess{cmd: cmd, exited: make(chan struct{})}
	w := processOutput{p: p}
	cmd.Stdout, cmd.Stderr = w, w
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() {
		p.exitErr = cmd.Wait()
		close(p.exited)
	}()
	t.Cleanup(p.stop)
	return p
}

func (p *aruProcess) stop() {
	select {
	case <-p.exited:
		return
	default:
	}
	_ = syscall.Kill(-p.cmd.Process.Pid, syscall.SIGKILL)
	<-p.exited
}

func (p *aruProcess) output() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.out.String()
}

// waitLine returns the suffix of the complete line containing needle.
func (p *aruProcess) waitLine(t *testing.T, needle string, timeout time.Duration) string {
	t.Helper()
	return p.waitLines(t, timeout, needle)[0]
}

// waitLines matches complete output lines in producer order.
func (p *aruProcess) waitLines(t *testing.T, timeout time.Duration, needles ...string) []string {
	t.Helper()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	readLines := func() []string {
		rest := p.output()
		lines := make([]string, 0, len(needles))
		for _, needle := range needles {
			_, tail, found := strings.Cut(rest, needle)
			line, remaining, complete := strings.Cut(tail, "\n")
			if !found || !complete {
				return nil
			}
			lines = append(lines, strings.TrimSpace(line))
			rest = remaining
		}
		return lines
	}
	for {
		if lines := readLines(); lines != nil {
			return lines
		}
		select {
		case <-p.exited:
			if lines := readLines(); lines != nil {
				return lines
			}
			t.Fatalf("%s exited before printing %q (err=%v):\n%s", p.cmd.Args[1], needles, p.exitErr, p.output())
		case <-timer.C:
			t.Fatalf("%s output missing %q within %s:\n%s", p.cmd.Args[1], needles, timeout, p.output())
		case <-ticker.C:
		}
	}
}

func (p *aruProcess) waitExit(t *testing.T, timeout time.Duration) error {
	t.Helper()
	select {
	case <-p.exited:
		return p.exitErr
	case <-time.After(timeout):
		t.Fatalf("%s did not exit within %s:\n%s", p.cmd.Args[1], timeout, p.output())
		return nil
	}
}

func startGatewayTLS(t *testing.T, dir string) (gwURL, pin string, proc *aruProcess) {
	t.Helper()
	proc = startCapturedARU(t, exec.Command(aruBin, "gateway", "run", "--tls", "--listen", "127.0.0.1:0", "--data-dir", dir))
	lines := proc.waitLines(t, 15*time.Second, "tls pin=", "listening on ")
	addr, _, _ := strings.Cut(lines[1], " ")
	return "https://" + addr, lines[0], proc
}

func waitCLIStatus(t *testing.T, gw, token, name, status string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			t.Fatalf("device %s never %s", name, status)
		case <-tick.C:
			cmd := exec.Command(aruBin, "status", "--gateway", gw, "--token", token)
			out, err := cmd.CombinedOutput()
			if err != nil {
				continue
			}
			var parsed struct {
				Devices []struct {
					Name   string `json:"name"`
					Status string `json:"status"`
				} `json:"devices"`
			}
			if json.Unmarshal(out, &parsed) != nil {
				continue
			}
			for _, d := range parsed.Devices {
				if d.Name == name && d.Status == status {
					return
				}
			}
		}
	}
}
