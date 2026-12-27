package cua

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zlxlabs/agent-remote-use/proto"
)

func TestHealthPermissions(t *testing.T) {
	help, err := os.ReadFile("testdata/macos-0.41.2/permissions_status_help.out")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(help, []byte("Usage: cua-driver permissions status [OPTIONS]")) || bytes.Contains(help, []byte("--socket")) {
		t.Fatalf("permissions status help no longer proves the default-socket limitation: %s", help)
	}
	denied, err := os.ReadFile("testdata/macos-0.41.2/permissions_status_denied.out")
	if err != nil {
		t.Fatal(err)
	}
	screenRecordingDenied := bytes.Replace(denied,
		[]byte("Accessibility:    ❌ not granted"),
		[]byte("Accessibility:    ✅ granted"), 1)
	screenRecordingDenied = bytes.Replace(screenRecordingDenied,
		[]byte("Screen Recording: ✅ granted"),
		[]byte("Screen Recording: ❌ not granted"), 1)
	if bytes.Equal(screenRecordingDenied, denied) || bytes.Contains(screenRecordingDenied, []byte("Accessibility:    ❌")) {
		t.Fatal("denied recording could not be transformed into Accessibility granted / Screen Recording denied")
	}

	cases := []struct {
		name            string
		recording       string
		status          []byte
		goos            string
		socket          string
		wantCode        string
		wantDetail      string
		wantNil         bool
		wantVersionOnly bool
	}{
		{name: "daemon absent", recording: "permissions_status_nodaemon", wantCode: proto.TOOL_UNAVAILABLE, wantDetail: "upstream_code=daemon_not_running"},
		{name: "accessibility denied despite screen recording granted", recording: "permissions_status_denied", wantCode: proto.TOOL_UNAVAILABLE, wantDetail: "upstream_code=accessibility_not_granted"},
		{name: "permissions granted", recording: "permissions_status_granted", wantNil: true},
		{name: "screen recording denied is ignored", recording: "permissions_status_denied", status: screenRecordingDenied, wantNil: true},
		{name: "windows only checks version", recording: "permissions_status_nodaemon", goos: "windows", wantNil: true, wantVersionOnly: true},
		{name: "custom socket skips default-socket permission probe", recording: "permissions_status_nodaemon", socket: "/tmp/custom-cua.sock", wantNil: true, wantVersionOnly: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a, argvPath := newHealthReplayAdapter(t, tc.recording, tc.status, tc.socket)
			if tc.goos != "" {
				a.goos = tc.goos
			}
			err := a.Health()
			if tc.wantNil {
				if err != nil {
					t.Fatalf("Health() error=%v", err)
				}
			} else {
				if !proto.Is(err, tc.wantCode) || !strings.Contains(err.Error(), tc.wantDetail) {
					t.Fatalf("Health() error=%v want %s containing %q", err, tc.wantCode, tc.wantDetail)
				}
			}
			if err != nil {
				for _, forbidden := range []string{"No CuaDriver daemon is running", "<home>", "Screen Recording:"} {
					if strings.Contains(err.Error(), forbidden) {
						t.Fatalf("error leaked probe output %q: %v", forbidden, err)
					}
				}
			}
			argv, readErr := os.ReadFile(argvPath)
			if readErr != nil {
				t.Fatal(readErr)
			}
			wantArgv := []byte("--version\x00permissions\x00status\x00")
			if tc.wantVersionOnly {
				wantArgv = []byte("--version\x00")
			}
			if !bytes.Equal(argv, wantArgv) {
				t.Fatalf("actual subprocess argv bytes=%q want %q", argv, wantArgv)
			}
		})
	}
	t.Run("version mismatch still fails before permissions probe", func(t *testing.T) {
		a := newAdapter(t, Config{Version: "0.42.0"}, func([]string) ([]byte, error) {
			return []byte("cua-driver 0.41.2\\n"), nil
		})
		if err := a.Health(); !proto.Is(err, proto.TOOL_UNAVAILABLE) || !strings.Contains(err.Error(), "version mismatch") {
			t.Fatalf("Health() error=%v want version mismatch", err)
		}
	})
}

func TestStartAndClose(t *testing.T) {
	const versionArgv = "--version\x00"
	const permissionsArgv = versionArgv + "permissions\x00status\x00"
	for _, tc := range []struct {
		name, recording, version, wantDetail, wantArgv string
	}{
		{"healthy", "permissions_status_granted", "0.41.2", "", permissionsArgv},
		{"daemon absent", "permissions_status_nodaemon", "0.41.2", "upstream_code=daemon_not_running", permissionsArgv},
		{"version mismatch", "permissions_status_granted", "0.42.0", "version mismatch", versionArgv},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, argvPath := newHealthReplayAdapter(t, tc.recording, nil, "")
			a.cfg.Version = tc.version
			err := a.Start()
			if tc.wantDetail == "" {
				if err != nil {
					t.Fatalf("Start() error=%v", err)
				}
			} else if !proto.Is(err, proto.TOOL_UNAVAILABLE) || !strings.Contains(err.Error(), tc.wantDetail) {
				t.Fatalf("Start() error=%v want TOOL_UNAVAILABLE containing %q", err, tc.wantDetail)
			}
			argv, err := os.ReadFile(argvPath)
			if err != nil || string(argv) != tc.wantArgv {
				t.Fatalf("Start() argv=%q err=%v want %q", argv, err, tc.wantArgv)
			}
			if err := a.Close(); err != nil {
				t.Fatalf("Close() error=%v", err)
			}
			if after, err := os.ReadFile(argvPath); err != nil || !bytes.Equal(after, argv) {
				t.Fatalf("Close() changed CLI capture: before=%q after=%q err=%v", argv, after, err)
			}
		})
	}
}

func TestHealthTimeoutDoesNotLimitInvoke(t *testing.T) {
	for _, hang := range []string{"--version", "permissions"} {
		t.Run(hang, func(t *testing.T) {
			t.Parallel()
			bin := writeScript(t, `
if [ "$1" = `+shellQuote(hang)+` ]; then exec sleep 4; fi
case "$1" in
  --version) echo 'cua-driver 0.41.2';;
  call) sleep 1; echo '{"apps":[]}';;
  *) exit 64;;
esac
`)
			a, err := New(Config{Bin: bin, Version: "0.41.2"}, t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			a.goos = "darwin"
			if a.healthTimeout != 5*time.Second || binTimeout != 60*time.Second {
				t.Fatalf("budgets: Health=%s Invoke=%s", a.healthTimeout, binTimeout)
			}
			a.healthTimeout = 250 * time.Millisecond
			start := time.Now()
			if err := a.Health(); !proto.Is(err, proto.TOOL_UNAVAILABLE) || time.Since(start) > 2*time.Second {
				t.Fatalf("hung %s: Health() error=%v after %s", hang, err, time.Since(start))
			}
			if _, err := a.Invoke("list_apps", withSession("aru-l1", nil)); err != nil {
				t.Fatalf("Invoke() inherited the health deadline: %v", err)
			}
		})
	}
}

func newHealthReplayAdapter(t *testing.T, recording string, statusOverride []byte, socket string) (*Adapter, string) {
	t.Helper()
	dir := "testdata/macos-0.41.2"
	versionPath := filepath.Join(dir, "version.out")
	statusPath := filepath.Join(dir, recording+".out")
	if statusOverride != nil {
		statusPath = filepath.Join(t.TempDir(), "permissions-status.out")
		if err := os.WriteFile(statusPath, statusOverride, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	stderrPath := filepath.Join(dir, recording+".err")
	rcPath := filepath.Join(dir, recording+".rc")
	argvPath := filepath.Join(t.TempDir(), "argv.bin")
	script := "printf '%s\\0' \"$@\" >> " + shellQuote(argvPath) + "\n" +
		"if [ \"$1\" = '--version' ]; then cat " + shellQuote(versionPath) + "; exit 0; fi\n" +
		"if [ \"$1\" = 'permissions' ] && [ \"$2\" = 'status' ]; then\n" +
		"  cat " + shellQuote(statusPath) + "\n" +
		"  cat " + shellQuote(stderrPath) + " >&2\n" +
		"  exit \"$(cat " + shellQuote(rcPath) + ")\"\n" +
		"fi\nexit 64\n"
	bin := writeScript(t, script)
	a, err := New(Config{Bin: bin, Socket: socket, Version: "0.41.2"}, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	a.goos = "darwin"
	return a, argvPath
}

func shellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "'\\''") + "'"
}

func TestCleanupSessionDaemonNotRunningRecording(t *testing.T) {
	bin := writeScript(t, replayScript(t, "end_session_denied"))
	a, err := New(Config{Bin: bin, Version: "0.41.2"}, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := a.CleanupSession("l1", "desktop:cua"); err != nil {
		t.Fatalf("daemon absence proves its in-memory session is gone; CleanupSession() error=%v", err)
	}

	_, invokeErr := a.Invoke("list_apps", withSession("aru-l1", nil))
	if !proto.Is(invokeErr, proto.TOOL_UNAVAILABLE) || !errors.Is(invokeErr, errDaemonNotRunning) ||
		!strings.Contains(invokeErr.Error(), "upstream_code=daemon_not_running") {
		t.Fatalf("invoke error=%v", invokeErr)
	}
	for _, forbidden := range []string{"<home>", "Cua Driver daemon is not running on", "Start it first with:"} {
		if strings.Contains(invokeErr.Error(), forbidden) {
			t.Fatalf("stderr leaked via invoke error (%q): %v", forbidden, invokeErr)
		}
	}
}
