package main

import (
	"context"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zlxlabs/agent-remote-use/node"
)

func TestLegacyFSPolicyDoctorAndRunNotice(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	cfg := node.NodeConfigFile{Gateway: "http://127.0.0.1:1", GatewayPin: "pin", Device: "device", AllowFS: true, FSRoots: []string{t.TempDir()}}
	if err := node.WriteNodeConfig(dir, cfg, "token"); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, node.NodeConfigFilename)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	doctor, _ := exec.CommandContext(ctx, aruBin, "doctor", "--config", path).CombinedOutput()
	if ctx.Err() != nil {
		t.Fatal(ctx.Err())
	}
	if !strings.Contains(string(doctor), "node-gateway:") {
		t.Fatalf("doctor did not report node role: %s", doctor)
	}
	if strings.Contains(string(doctor), "fs_roots is deprecated") {
		t.Fatalf("doctor emitted migration notice: %s", doctor)
	}
	ctx2, cancel2 := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel2()
	run, _ := exec.CommandContext(ctx2, aruBin, "node", "run", "--config", path).CombinedOutput()
	if count := strings.Count(string(run), "fs_roots is deprecated"); count != 1 {
		t.Fatalf("run notices=%d output=%s", count, run)
	}
}
