package node

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/zlxlabs/agent-remote-use/adapter/agentdevice"
	"github.com/zlxlabs/agent-remote-use/adapter/agentdevice/decl"
)

// TestJoinDarwinPreflightPreservesCredentialsAndInviteLocks replacement join's
// GUI-session check before redeem: an SSH-like manager result must not change old
// credentials or reach the gateway. Removing/moving the check makes this red.
func TestJoinDarwinPreflightPreservesCredentialsAndInvite(t *testing.T) {
	hits := newHitCounter()
	urlStr, pin := newApprovedJoinServer(t, hits)
	dir := t.TempDir()
	oldConfig := []byte("{ \"path\": \"/old/bin\", \"gateway\": \"https://old.invalid\" }\n")
	oldToken := []byte("old-token-bytes\n")
	for name, body := range map[string][]byte{NodeConfigFilename: oldConfig, NodeTokenFilename: oldToken} {
		if err := os.WriteFile(filepath.Join(dir, name), body, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	_, err := Join(JoinOptions{
		Addrs: []string{urlStr}, Pin: pin, PairingID: "p-preflight-gui", Secret: "secret",
		DeviceName: "gui-preflight", Platform: "darwin", Offered: []string{"echo"}, DataDir: dir,
		PollInterval: time.Millisecond, PollDeadline: time.Second,
		SelfCheckDeps: &joinSelfCheckDeps{
			goos: "linux", goarch: "amd64",
			darwinManagerName: func() ([]byte, error) { return []byte("Background\n"), nil },
		},
		InstallService: func(ServiceInstallOptions) (*ServiceInstallResult, error) {
			return &ServiceInstallResult{Status: ServiceInstalled}, nil
		},
	})
	if err == nil || !strings.HasPrefix(err.Error(), "service-install-requires-gui-session") {
		t.Fatalf("err = %v, want service-install-requires-gui-session", err)
	}
	if hits.count("/v1/pair/redeem") != 0 || hits.count("/v1/pair/collect") != 0 {
		t.Fatalf("redeem=%d collect=%d, want no consumed invite", hits.count("/v1/pair/redeem"), hits.count("/v1/pair/collect"))
	}
	for name, want := range map[string][]byte{NodeConfigFilename: oldConfig, NodeTokenFilename: oldToken} {
		got, readErr := os.ReadFile(filepath.Join(dir, name))
		if readErr != nil || string(got) != string(want) {
			t.Fatalf("%s bytes = %q err=%v, want unchanged %q", name, got, readErr, want)
		}
	}
}

// TestJoinNoServiceSkipsDarwinSessionPreflight locks --no-service as the
// explicit escape hatch: its injected launchctl probe must remain unused.
func TestJoinNoServiceSkipsDarwinSessionPreflight(t *testing.T) {
	hits := newHitCounter()
	urlStr, pin := newApprovedJoinServer(t, hits)
	_, err := Join(JoinOptions{
		Addrs: []string{urlStr}, Pin: pin, PairingID: "p-preflight-nosvc", Secret: "secret",
		DeviceName: "nosvc-preflight", Platform: "darwin", Offered: []string{"echo"}, DataDir: t.TempDir(),
		PollInterval: time.Millisecond, PollDeadline: time.Second, NoService: true,
		SelfCheckDeps: &joinSelfCheckDeps{
			goos: "linux", goarch: "amd64",
			darwinManagerName: func() ([]byte, error) {
				t.Fatal("launchctl manager probe called with --no-service")
				return nil, nil
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if hits.count("/v1/pair/redeem") != 1 {
		t.Fatalf("redeem count = %d, want join to continue", hits.count("/v1/pair/redeem"))
	}
}

// TestJoinAgentdevicePreflightUsesEffectivePathBeforeRedeem crosses the actual
// exec/shebang boundary: /usr/bin/env resolves fakeinterp from the process PATH
// applied from node.json policy, then Start enforces the adapter's pinned version.
func TestJoinAgentdevicePreflightUsesEffectivePathBeforeRedeem(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("/usr/bin/env shebang lookup is unavailable on Windows")
	}
	for _, tc := range []struct {
		name          string
		version       string
		includeBinDir bool
		wantError     string
	}{
		{name: "missing interpreter in effective PATH", version: agentdevice.PinnedVersion, wantError: "rc=127"},
		{name: "pinned version passes", version: agentdevice.PinnedVersion, includeBinDir: true},
		{name: "version mismatch", version: "0.0.0", includeBinDir: true, wantError: "want 0.21.37 got 0.0.0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			interpreterDir := t.TempDir()
			interpreter := filepath.Join(interpreterDir, "fakeinterp")
			if err := os.WriteFile(interpreter, []byte("#!/bin/sh\nprintf '%s\\n' '"+tc.version+"'\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			bin := filepath.Join(t.TempDir(), "agent-device")
			if err := os.WriteFile(bin, []byte("#!/usr/bin/env fakeinterp\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			dir := t.TempDir()
			cfg, err := json.Marshal(map[string]any{
				"bin": bin, "state_dir": filepath.Join(dir, "state"), "claims_dir": filepath.Join(dir, "claims"),
				"targets": []map[string]string{{"resource": decl.ResourceIOSSim, "platform": "ios", "udid": "preflight-device"}},
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, agentdevice.ConfigFile), cfg, 0o600); err != nil {
				t.Fatal(err)
			}
			callerPath := t.TempDir()
			t.Setenv("PATH", callerPath)
			effectivePath := t.TempDir()
			if tc.includeBinDir {
				effectivePath = interpreterDir
			}
			hits := newHitCounter()
			urlStr, pin := newApprovedJoinServer(t, hits)
			_, joinErr := Join(JoinOptions{
				Addrs: []string{urlStr}, Pin: pin, PairingID: "p-preflight-agent", Secret: "secret",
				DeviceName: "agent-preflight", Platform: runtime.GOOS, Offered: []string{"echo"}, DataDir: dir,
				PollInterval: time.Millisecond, PollDeadline: time.Second, NoService: true,
				EnvPath: effectivePath, EnvPathSet: true,
			})
			if tc.wantError != "" {
				if joinErr == nil || !strings.HasPrefix(joinErr.Error(), "join-preflight-failed:") ||
					!strings.Contains(joinErr.Error(), "agentdevice") || !strings.Contains(joinErr.Error(), bin) ||
					!strings.Contains(joinErr.Error(), tc.wantError) {
					t.Fatalf("err = %v, want preflight error containing agentdevice, bin, and %q", joinErr, tc.wantError)
				}
				if hits.count("/v1/pair/redeem") != 0 || hits.count("/v1/pair/collect") != 0 {
					t.Fatalf("redeem=%d collect=%d, preflight failure consumed invite", hits.count("/v1/pair/redeem"), hits.count("/v1/pair/collect"))
				}
				return
			}
			if joinErr != nil {
				t.Fatal(joinErr)
			}
			if hits.count("/v1/pair/redeem") != 1 {
				t.Fatalf("redeem count = %d, want preflight pass to continue", hits.count("/v1/pair/redeem"))
			}
		})
	}
}
