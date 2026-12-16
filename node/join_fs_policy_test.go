package node

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/zlxlabs/agent-remote-use/lease"
	"github.com/zlxlabs/agent-remote-use/proto"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestJoinRejectsLegacyFSRootsBeforeRedeem(t *testing.T) {
	for _, platform := range []string{"linux", "windows"} {
		for _, tc := range []struct {
			key   string
			allow bool
		}{{"fs_roots", true}, {"fs_roots", false}, {"FS_ROOTS", true}, {"FS_ROOTS", false}, {"Fs_Roots", true}, {"Fs_Roots", false}} {
			for _, explicit := range []bool{false, true} {
				t.Run(platform+"/"+tc.key+map[bool]string{false: "/disabled", true: "/enabled"}[tc.allow]+map[bool]string{false: "/implicit", true: "/explicit"}[explicit], func(t *testing.T) {
					hits := newHitCounter()
					url, pin := newApprovedJoinServer(t, hits)
					dir := t.TempDir()
					path := filepath.Join(dir, NodeConfigFilename)
					original, err := json.Marshal(map[string]any{tc.key: []string{t.TempDir()}})
					if err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(path, original, 0600); err != nil {
						t.Fatal(err)
					}
					lock := &joinLockFake{}
					_, err = Join(JoinOptions{Addrs: []string{url}, Pin: pin, PairingID: "p", Secret: "s", DeviceName: "device", Offered: []string{"echo"}, DataDir: dir, Platform: platform, AllowFS: tc.allow, EnvPathSet: explicit, EnvPath: "/bin", NoService: false, InstallService: func(ServiceInstallOptions) (*ServiceInstallResult, error) { return &ServiceInstallResult{}, nil }, PublishWindowsTask: func(ServiceInstallOptions, *WindowsTaskOwnership) (*ServiceInstallResult, bool, error) {
						return &ServiceInstallResult{}, true, nil
					}, Runner: registeredJoinRunner(t, path), LockAcquire: lock.acquire, PollInterval: time.Millisecond, PollDeadline: time.Second})
					if err == nil || !strings.Contains(err.Error(), "fs-roots-legacy-location") || !strings.Contains(err.Error(), filepath.Join(dir, "fs.json")) {
						t.Errorf("error = %v; want migration error and target", err)
					}
					assertNoJoinHTTP(t, hits)
					got, readErr := os.ReadFile(path)
					if readErr != nil || !bytes.Equal(got, original) {
						t.Fatalf("old config changed: %v", readErr)
					}
				})
			}
		}
	}
}

func TestJoinFSPolicyPreflightAndPreservation(t *testing.T) {
	checkWindows := func() {
		for _, stage := range []string{"stop", "publish", "second stop", "write", "run", "release"} {
			t.Run(stage, func(t *testing.T) {
				hits := newHitCounter()
				url, pin := newApprovedJoinServer(t, hits)
				dir := t.TempDir()
				configPath, _, _ := writeOldJoinMaterials(t, dir)
				path := filepath.Join(dir, "fs.json")
				data, _ := json.Marshal(map[string]any{"roots": []string{t.TempDir()}})
				if err := os.WriteFile(path, data, 0600); err != nil {
					t.Fatal(err)
				}
				verb, nth := "/never", 1
				switch stage {
				case "stop":
					verb = "/End"
				case "second stop":
					verb, nth = "/End", 2
				case "run":
					verb = "/Run"
				}
				runner := newVerbFailRunner(t, configPath, verb, nth, errors.New("injected failure"))
				lock := &joinLockFake{}
				if stage == "release" {
					lock.releaseErr = errors.New("injected release failure")
				}
				publish := func(ServiceInstallOptions, *WindowsTaskOwnership) (*ServiceInstallResult, bool, error) {
					if stage == "publish" {
						return nil, false, errors.New("injected publish failure")
					}
					if stage == "write" {
						if err := os.Mkdir(filepath.Join(dir, NodeTokenFilename), 0700); err != nil {
							t.Fatal(err)
						}
					}
					return &ServiceInstallResult{}, true, nil
				}
				_, err := Join(JoinOptions{Addrs: []string{url}, Pin: pin, PairingID: "p", Secret: "s", DeviceName: "device", Offered: []string{"echo"}, DataDir: dir, Platform: "windows", AllowFS: true, Runner: runner, LockAcquire: lock.acquire, PublishWindowsTask: publish, PollInterval: time.Millisecond, PollDeadline: time.Second})
				if err == nil {
					t.Fatal("expected injected failure")
				}
				got, readErr := os.ReadFile(path)
				if readErr != nil || !bytes.Equal(got, data) {
					t.Fatalf("policy changed: %v", readErr)
				}
			})
		}

	}
	t.Run("disabled fs malformed old config explicit env path", func(t *testing.T) {
		hits := newHitCounter()
		url, pin := newApprovedJoinServer(t, hits)
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, NodeConfigFilename), []byte("{"), 0600); err != nil {
			t.Fatal(err)
		}
		_, err := Join(JoinOptions{Addrs: []string{url}, Pin: pin, PairingID: "p", Secret: "s", DeviceName: "device", Offered: []string{"echo"}, DataDir: dir, Platform: "linux", AllowFS: false, EnvPathSet: true, EnvPath: "/bin", NoService: true, PollInterval: time.Millisecond, PollDeadline: time.Second})
		if err != nil || hits.count("/v1/pair/redeem") != 1 {
			t.Fatalf("err=%v redeem=%d", err, hits.count("/v1/pair/redeem"))
		}
	})
	for _, raw := range []string{`{"fs_roots":`, `{"FS_ROOTS":`, `{"Fs_Roots":`} {
		t.Run("malformed legacy "+raw, func(t *testing.T) {
			hits := newHitCounter()
			url, pin := newApprovedJoinServer(t, hits)
			dir := t.TempDir()
			path := filepath.Join(dir, NodeConfigFilename)
			if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
				t.Fatal(err)
			}
			_, err := Join(JoinOptions{Addrs: []string{url}, Pin: pin, PairingID: "p", Secret: "s", DeviceName: "device", Offered: []string{"echo"}, DataDir: dir, Platform: "linux", EnvPathSet: true, EnvPath: "/bin", NoService: true, PollInterval: time.Millisecond, PollDeadline: time.Second})
			if err == nil || !strings.Contains(err.Error(), "fs-roots-legacy-location") || !strings.Contains(err.Error(), filepath.Join(dir, "fs.json")) {
				t.Errorf("error = %v", err)
			}
			assertNoJoinHTTP(t, hits)
			got, readErr := os.ReadFile(path)
			if readErr != nil || string(got) != raw {
				t.Fatalf("old config changed: %v", readErr)
			}
		})
	}
	for _, tc := range []struct{ name, raw string }{
		{"escaped malformed", `{"fs\u005froots":`},
		{"escaped valid", `{"fs\u005froots":[]}`},
		{"after corruption", `{"broken":, "FS_ROOTS":[]}`},
		{"escaped after corruption", `{"broken":, "fs\u005froots":[]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hits := newHitCounter()
			url, pin := newApprovedJoinServer(t, hits)
			dir := t.TempDir()
			path := filepath.Join(dir, NodeConfigFilename)
			if err := os.WriteFile(path, []byte(tc.raw), 0600); err != nil {
				t.Fatal(err)
			}
			_, err := Join(JoinOptions{Addrs: []string{url}, Pin: pin, PairingID: "p", Secret: "s", DeviceName: "device", Offered: []string{"echo"}, DataDir: dir, Platform: "linux", EnvPathSet: true, EnvPath: "/bin", NoService: true, PollInterval: time.Millisecond, PollDeadline: time.Second})
			if err == nil || !strings.Contains(err.Error(), "fs-roots-legacy-location") || !strings.Contains(err.Error(), filepath.Join(dir, "fs.json")) {
				t.Errorf("error = %v", err)
			}
			assertNoJoinHTTP(t, hits)
			got, readErr := os.ReadFile(path)
			if readErr != nil || string(got) != tc.raw {
				t.Fatalf("old config changed: %v", readErr)
			}
		})
	}
	for _, raw := range []string{`{"other":"fs_roots"}`, `{"other":"fs\u005froots"}`, `{"nested":{"fs_roots":[]}}`} {
		t.Run("valid non-key "+raw, func(t *testing.T) {
			hits := newHitCounter()
			url, pin := newApprovedJoinServer(t, hits)
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, NodeConfigFilename), []byte(raw), 0600); err != nil {
				t.Fatal(err)
			}
			_, err := Join(JoinOptions{Addrs: []string{url}, Pin: pin, PairingID: "p", Secret: "s", DeviceName: "device", Offered: []string{"echo"}, DataDir: dir, Platform: "linux", EnvPathSet: true, EnvPath: "/bin", NoService: true, PollInterval: time.Millisecond, PollDeadline: time.Second})
			if err != nil || hits.count("/v1/pair/redeem") != 1 {
				t.Fatalf("err=%v redeem=%d", err, hits.count("/v1/pair/redeem"))
			}
		})
	}
	for _, tc := range []struct{ name, policy string }{
		{"duplicate roots", `{"roots":["/restricted"],"roots":["/wider"]}`},
		{"duplicate case variant", `{"roots":["/restricted"],"Roots":["/wider"]}`},
		{"case variant", `{"Roots":["/restricted"]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hits := newHitCounter()
			url, pin := newApprovedJoinServer(t, hits)
			dir := t.TempDir()
			path := filepath.Join(dir, "fs.json")
			rootDir := t.TempDir()
			root, err := json.Marshal(rootDir)
			if err != nil {
				t.Fatal(err)
			}
			wider, err := json.Marshal(filepath.VolumeName(rootDir) + string(filepath.Separator))
			if err != nil {
				t.Fatal(err)
			}
			data := []byte(strings.ReplaceAll(strings.ReplaceAll(tc.policy, `"/restricted"`, string(root)), `"/wider"`, string(wider)))
			if err := os.WriteFile(path, data, 0600); err != nil {
				t.Fatal(err)
			}
			_, err = Join(JoinOptions{Addrs: []string{url}, Pin: pin, PairingID: "p", Secret: "s", DeviceName: "device", Offered: []string{"echo"}, DataDir: dir, Platform: "linux", AllowFS: true, EnvPathSet: true, EnvPath: "/bin", NoService: true, PollInterval: time.Millisecond, PollDeadline: time.Second})
			if err == nil {
				t.Error("invalid policy accepted")
			}
			assertNoJoinHTTP(t, hits)
			got, readErr := os.ReadFile(path)
			if readErr != nil || !bytes.Equal(got, data) {
				t.Fatalf("policy changed: %v", readErr)
			}
		})
	}
	for _, allow := range []bool{false, true} {
		t.Run(fmt.Sprintf("old config directory allow=%t", allow), func(t *testing.T) {
			hits := newHitCounter()
			url, pin := newApprovedJoinServer(t, hits)
			dir := t.TempDir()
			path := filepath.Join(dir, NodeConfigFilename)
			if err := os.Mkdir(path, 0700); err != nil {
				t.Fatal(err)
			}
			_, err := Join(JoinOptions{Addrs: []string{url}, Pin: pin, PairingID: "p", Secret: "s", DeviceName: "device", Offered: []string{"echo"}, DataDir: dir, Platform: "linux", AllowFS: allow, EnvPathSet: true, EnvPath: "/bin", NoService: true})
			if err == nil || !strings.Contains(err.Error(), "read existing node config") {
				t.Fatalf("error = %v", err)
			}
			assertNoJoinHTTP(t, hits)
			if info, err := os.Stat(path); err != nil || !info.IsDir() {
				t.Fatalf("old config directory changed: %v", err)
			}
		})
	}
	checkWindows()
	for _, tc := range []struct {
		name, old, policy string
		wantErr           bool
	}{
		{"malformed policy", `{}`, `{"roots":[]}`, true},
		{"unreadable old config", `{`, `{"roots":["/restricted"]}`, true},
		{"policy retained", `{}`, " { \"roots\": [\"/restricted\"] }\n", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hits := newHitCounter()
			url, pin := newApprovedJoinServer(t, hits)
			dir := t.TempDir()
			path := filepath.Join(dir, "fs.json")
			rootJSON, err := json.Marshal(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			data := []byte(strings.ReplaceAll(tc.policy, `"/restricted"`, string(rootJSON)))
			if err := os.WriteFile(path, data, 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, NodeConfigFilename), []byte(tc.old), 0600); err != nil {
				t.Fatal(err)
			}
			_, err = Join(JoinOptions{Addrs: []string{url}, Pin: pin, PairingID: "p", Secret: "s", DeviceName: "device", Offered: []string{"echo"}, DataDir: dir, Platform: "linux", AllowFS: true, EnvPathSet: true, EnvPath: "/bin", NoService: true, PollInterval: time.Millisecond, PollDeadline: time.Second})
			if (err != nil) != tc.wantErr {
				t.Fatalf("err=%v", err)
			}
			if tc.wantErr {
				assertNoJoinHTTP(t, hits)
			} else if hits.count("/v1/pair/redeem") != 1 {
				t.Fatal("missing redeem")
			}
			got, err := os.ReadFile(path)
			if err != nil || !bytes.Equal(got, data) {
				t.Fatalf("policy changed: %v", err)
			}
			if !tc.wantErr {
				cfg, err := ReadNodeConfig(filepath.Join(dir, NodeConfigFilename))
				if err != nil {
					t.Fatal(err)
				}
				merged, err := MergeNodeConfig(cfg, NodeRunFlags{})
				if err != nil {
					t.Fatal(err)
				}
				n, err := New(Config{GatewayURL: url, Token: merged.Token, Device: "mac1", DataDir: dir, AllowFS: merged.AllowFS, FSRoots: merged.FSRoots})
				if err != nil {
					t.Fatal(err)
				}
				grantFSLease(n, "L", lease.ResourceFS)
				outside := filepath.Join(t.TempDir(), "outside")
				if err := os.WriteFile(outside, []byte("x"), 0600); err != nil {
					t.Fatal(err)
				}
				params, _ := json.Marshal(map[string]string{"path": outside})
				resp := n.handleCall(proto.WSMessage{CallID: "c", DispatchID: "d", LeaseID: "L", Resource: lease.ResourceFS, Tool: "stat", Params: params})
				if resp.Status != proto.CallFailed || !strings.Contains(resp.Error, "outside allowed roots") {
					t.Fatalf("policy not enforced: %+v", resp)
				}
			}
		})
	}
}
