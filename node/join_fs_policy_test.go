package node

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestJoinRejectsLegacyFSRootsBeforeRedeem(t *testing.T) {
	for _, platform := range []string{"linux", "windows"} {
		for _, explicit := range []bool{false, true} {
			t.Run(platform+map[bool]string{false: "/implicit", true: "/explicit"}[explicit], func(t *testing.T) {
				hits := newHitCounter()
				url, pin := newApprovedJoinServer(t, hits)
				dir := t.TempDir()
				path := filepath.Join(dir, NodeConfigFilename)
				original := []byte(`{"fs_roots":["/restricted"]}`)
				if err := os.WriteFile(path, original, 0600); err != nil {
					t.Fatal(err)
				}
				lock := &joinLockFake{}
				_, err := Join(JoinOptions{Addrs: []string{url}, Pin: pin, PairingID: "p", Secret: "s", DeviceName: "device", Offered: []string{"echo"}, DataDir: dir, Platform: platform, AllowFS: true, EnvPathSet: explicit, EnvPath: "/bin", NoService: false, InstallService: func(ServiceInstallOptions) (*ServiceInstallResult, error) { return &ServiceInstallResult{}, nil }, PublishWindowsTask: func(ServiceInstallOptions, *WindowsTaskOwnership) (*ServiceInstallResult, bool, error) {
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
