package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

var aruBin string

func TestMain(m *testing.M) {
	os.Exit(testMain(m))
}

func testMain(m *testing.M) int {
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

	outside, outsideErr := exec.Command(aruBin, "lease", "acquire", "--device", "mac1", "--resource", "desktop", "--gateway", gwURL, "--token", agentOut.Token).CombinedOutput()
	if outsideErr == nil || !bytes.Contains(outside, []byte("UNAUTHORIZED")) {
		t.Fatalf("outside-whitelist acquire err=%v output=%s", outsideErr, outside)
	}

	params := `{"message":"hello-aru"}`
	leaseRaw := runCLI(t, aruBin, "lease", "acquire", "--device", "mac1", "--resource", "echo", "--gateway", gwURL, "--token", agentOut.Token)
	var leaseOut struct {
		LeaseID string `json:"lease_id"`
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
	// 归还走回收序列，回收完成后资源才重新可授；轮询等待恢复。
	var again []byte
	deadline := time.Now().Add(30 * time.Second)
	for {
		out, err := exec.Command(aruBin, "lease", "acquire", "--device", "mac1", "--resource", "echo",
			"--gateway", gwURL, "--token", agentOut.Token).CombinedOutput()
		if err == nil {
			again = out
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("resource never became available again: %v\n%s", err, out)
		}
		time.Sleep(200 * time.Millisecond)
	}
	var againOut struct {
		LeaseID string `json:"lease_id"`
	}
	if err := json.Unmarshal(again, &againOut); err != nil {
		t.Fatal(err, string(again))
	}
	if againOut.LeaseID == "" || againOut.LeaseID == leaseOut.LeaseID {
		t.Fatalf("expected new lease, got %s", againOut.LeaseID)
	}
}

func TestGatewayRunMissingFlagsBinary(t *testing.T) {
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
