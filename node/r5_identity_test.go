package node

// R5 审查（commit c0935c0）的 node 层新反例：
//   R5-1 Windows Join 解析出的规范 config 必须精确名为 node.json（区分大小写），
//        否则在 redeem/锁/任务命令前拒绝，不得与 WriteNodeConfig 分裂。
//   R5-2 resolveParentForMissing 在盘符根返回规范化的 C:\node.json（不带双斜杠），
//        满足 RequireWindowsIdentityFixedPoint；UNC 共享根同步对照。
//   R5-4 XML 处理指令仅允许根前唯一声明，根内 xml 声明与非 xml PI 均拒绝。
//   R5-5 删除 pathIsAbs 对非 Windows 宿主的 POSIX 放宽，WindowsTaskXML 拒绝 POSIX 路径。

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestR5JoinRejectsNonStandardResolvedConfigName(t *testing.T) {
	for _, tc := range []struct {
		name       string
		targetFile string
	}{
		{name: "custom basename", targetFile: "custom.json"},
		{name: "case mismatch Node.json", targetFile: "Node.json"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			realDir := filepath.Join(root, "real")
			aliasDir := filepath.Join(root, "alias")
			for _, dir := range []string{realDir, aliasDir} {
				if err := os.MkdirAll(dir, 0o700); err != nil {
					t.Fatal(err)
				}
			}
			targetPath := filepath.Join(realDir, tc.targetFile)
			wantBytes := []byte("keep-original-target-bytes")
			if err := os.WriteFile(targetPath, wantBytes, 0o600); err != nil {
				t.Fatal(err)
			}
			aliasConfig := filepath.Join(aliasDir, NodeConfigFilename)
			if err := os.Symlink(targetPath, aliasConfig); err != nil {
				t.Fatal(err)
			}
			restore := withIdentityResolver(t, func(p string) (string, error) {
				if p == aliasConfig || p == targetPath {
					return targetPath, nil
				}
				return p, nil
			})
			defer restore()

			hits := newHitCounter()
			urlStr, pin := newApprovedJoinServer(t, hits)
			runner := &windowsXMLRunner{}
			lock := &joinLockFake{}
			_, err := Join(JoinOptions{
				Addrs: []string{urlStr}, Pin: pin, PairingID: "p_r5_name", Secret: "s_r5_name",
				DeviceName: "r5-dev", Offered: []string{"echo"}, DataDir: aliasDir,
				Platform: "windows", PollInterval: time.Millisecond, PollDeadline: time.Second,
				Runner: runner, LockAcquire: lock.acquire, SystemDir: `C:\Windows\System32`,
			})
			if err == nil || !strings.Contains(err.Error(), "windows-install-identity-invalid") {
				t.Fatalf("err = %v, want windows-install-identity-invalid", err)
			}
			assertNoJoinHTTP(t, hits)
			if lock.acquireCalls != 0 {
				t.Fatalf("lock acquired %d times, want 0", lock.acquireCalls)
			}
			if len(runner.recorded()) != 0 {
				t.Fatalf("runner commands = %v, want 0", runner.recorded())
			}
			gotBytes, readErr := os.ReadFile(targetPath)
			if readErr != nil || !bytes.Equal(gotBytes, wantBytes) {
				t.Fatalf("target config modified: bytes=%q err=%v", gotBytes, readErr)
			}
			if _, statErr := os.Stat(filepath.Join(realDir, NodeConfigFilename)); !os.IsNotExist(statErr) {
				t.Fatalf("unexpected real/node.json created or stat error: %v", statErr)
			}
		})
	}
}

func TestR5ResolveParentForMissingNormalizesDriveRoot(t *testing.T) {
	restore := withIdentityResolver(t, func(p string) (string, error) {
		switch p {
		case "C:", `C:\`:
			return `C:\`, nil
		case `C:\node.json`:
			return `C:\node.json`, nil
		case `\\srv\share`:
			return `\\srv\share`, nil
		case `\\srv\share\node.json`:
			return `\\srv\share\node.json`, nil
		default:
			return normalizeWindowsConfigPath(p)
		}
	})
	defer restore()

	gotDrive, err := resolveParentForMissing("C:/node.json")
	if err != nil {
		t.Fatalf("resolveParentForMissing(C:/node.json) err = %v", err)
	}
	if gotDrive != `C:\node.json` {
		t.Fatalf("resolveParentForMissing(C:/node.json) = %q, want %q", gotDrive, `C:\node.json`)
	}
	if fixed, err := RequireWindowsIdentityFixedPoint(gotDrive); err != nil || fixed != `C:\node.json` {
		t.Fatalf("RequireWindowsIdentityFixedPoint(%q) = %q, %v", gotDrive, fixed, err)
	}

	gotUNC, err := resolveParentForMissing(`\\srv\share/node.json`)
	if err != nil {
		t.Fatalf("resolveParentForMissing(UNC) err = %v", err)
	}
	if gotUNC != `\\srv\share\node.json` {
		t.Fatalf("resolveParentForMissing(UNC) = %q, want %q", gotUNC, `\\srv\share\node.json`)
	}
	if fixed, err := RequireWindowsIdentityFixedPoint(gotUNC); err != nil || fixed != `\\srv\share\node.json` {
		t.Fatalf("RequireWindowsIdentityFixedPoint(%q) = %q, %v", gotUNC, fixed, err)
	}
}

func TestR5WindowsTaskXMLRejectsNestedProcInst(t *testing.T) {
	def, err := WindowsTaskXML(goldenWindowsSpec)
	if err != nil {
		t.Fatal(err)
	}
	taskName, err := WindowsNodeTaskName(goldenWindowsSpec.ConfigPath)
	if err != nil {
		t.Fatal(err)
	}
	text, err := decodeWindowsTaskXMLText(def)
	if err != nil {
		t.Fatal(err)
	}
	base := string(text)

	cases := []struct {
		name   string
		anchor string
		inject string
	}{
		{
			name:   "xml declaration inside Task root",
			anchor: "<RegistrationInfo>",
			inject: `<?xml version="1.0"?>` + "\n  ",
		},
		{
			name:   "non-xml procinst inside Exec",
			anchor: "<Command>",
			inject: `<?foo bar?>` + "\n      ",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if !strings.Contains(base, tc.anchor) {
				t.Fatalf("missing anchor %q", tc.anchor)
			}
			mutated := strings.Replace(base, tc.anchor, tc.inject+tc.anchor, 1)
			runner := &windowsXMLRunner{tasks: map[string][]byte{taskName: encodeWindowsTaskText(mutated)}}
			if _, err := queryWindowsTaskDefinition(runner, taskName); err == nil ||
				!strings.Contains(err.Error(), "task-query-failed") {
				t.Fatalf("err = %v, want task-query-failed", err)
			}
		})
	}

	t.Run("generator and real fixture accepted", func(t *testing.T) {
		runner := &windowsXMLRunner{tasks: map[string][]byte{taskName: def}}
		if _, err := queryWindowsTaskDefinition(runner, taskName); err != nil {
			t.Fatalf("generator output rejected: %v", err)
		}
		fixture, err := os.ReadFile(filepath.Join("testdata", "schtasks-query-xml-ascii-utf16decl.bin"))
		if err != nil {
			t.Fatal(err)
		}
		runner.tasks[taskName] = fixture
		if _, err := queryWindowsTaskDefinition(runner, taskName); err != nil {
			t.Fatalf("real schtasks fixture rejected: %v", err)
		}
	})
}

func TestR5WindowsTaskXMLRejectsPOSIXPaths(t *testing.T) {
	dir := t.TempDir()
	for _, tc := range []struct {
		name    string
		spec    ServiceSpec
		wantErr string
	}{
		{
			name: "posix aru path rejected",
			spec: ServiceSpec{
				ArUPath:    "/usr/local/bin/aru",
				ConfigPath: `C:\Users\alice\AppData\Local\aru\node\node.json`,
				DataDir:    dir,
				User:       `ARUNET\alice`,
			},
			wantErr: "absolute aru path",
		},
		{
			name: "posix config path rejected",
			spec: ServiceSpec{
				ArUPath:    `C:\Program Files\aru\aru.exe`,
				ConfigPath: "/tmp/aru/node.json",
				DataDir:    dir,
				User:       `ARUNET\alice`,
			},
			wantErr: "absolute config path",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := WindowsTaskXML(tc.spec); err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("WindowsTaskXML err = %v, want %q", err, tc.wantErr)
			}
		})
	}

	for _, tc := range []struct {
		name string
		spec ServiceSpec
	}{
		{
			name: "drive letter paths accepted",
			spec: ServiceSpec{
				ArUPath:    `C:\Program Files\aru\aru.exe`,
				ConfigPath: `C:\Users\alice\AppData\Local\aru\node\node.json`,
				DataDir:    dir,
				User:       `ARUNET\alice`,
			},
		},
		{
			name: "UNC paths accepted",
			spec: ServiceSpec{
				ArUPath:    `\\fileserver\tools\aru.exe`,
				ConfigPath: `\\fileserver\aru\node\node.json`,
				DataDir:    dir,
				User:       `ARUNET\alice`,
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := WindowsTaskXML(tc.spec); err != nil {
				t.Fatalf("WindowsTaskXML(%s) err = %v", tc.name, err)
			}
		})
	}
}
