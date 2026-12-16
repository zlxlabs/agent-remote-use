package node

import (
	"bytes"
	"context"
	"fmt"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zlxlabs/agent-remote-use/proto"
)

func TestRunPermissionGuideTracksRevocation(t *testing.T) {
	dir := t.TempDir()
	clock := newGuideTestClock()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	checks := 0
	granted := permissionRecording(t, "permissions_granted.out")
	denied := permissionRecording(t, "permissions_denied.out")
	if permissionGuideReadyPollInterval < 30*time.Second {
		t.Fatalf("ready poll interval = %s, want at least 30s", permissionGuideReadyPollInterval)
	}
	runPermissionGuide(ctx, permissionGuideDeps{
		dataDir: dir,
		run: func([]string) ([]byte, int, error) {
			checks++
			if checks == 1 {
				return granted, 0, nil
			}
			return denied, 0, nil
		},
		executable: func() (string, error) { return "/opt/aru/bin/aru", nil },
		now:        clock.nowFn,
		sleep: func(d time.Duration) {
			clock.sleepFn(d)
			if len(clock.sleeps) == 2 {
				cancel()
			}
		},
		log: func(string) {},
	})
	state, err := ReadPermissionStateFile(dir)
	if err != nil {
		t.Fatal(err)
	}
	if checks != 2 || state.Ready || permissionReady(state.Items) {
		t.Fatalf("checks=%d state=%+v, want revoked permissions to clear ready", checks, state)
	}
	if want := []time.Duration{30 * time.Second, 2 * time.Second}; !reflect.DeepEqual(clock.sleeps, want) {
		t.Fatalf("sleeps = %v, want ready 30s then unready 2s", clock.sleeps)
	}
}

func TestPermissionGuideAdvancesOnlyAfterObservedGrant(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake open uses a POSIX shell script")
	}
	dir := t.TempDir()
	denied := permissionRecording(t, "permissions_denied.out")
	accessibilityGranted := bytes.Replace(denied,
		[]byte(`"accessibility":{"state":"denied"`),
		[]byte(`"accessibility":{"state":"granted"`), 1)
	screenGrantedAccessibilityDenied := bytes.Replace(denied,
		[]byte(`"screen_recording":{"state":"denied"`),
		[]byte(`"screen_recording":{"state":"granted"`), 1)
	if bytes.Equal(accessibilityGranted, denied) || bytes.Equal(screenGrantedAccessibilityDenied, denied) {
		t.Fatal("partial-grant observations did not derive from the recorded denied shape")
	}
	clock := newGuideTestClock()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stateMu := &sync.Mutex{}
	progress := &permissionGuideProgress{}
	var calls [][]string
	observations := 0
	var opens [][]string
	openArgvPath := filepath.Join(dir, "open-argv.txt")
	fakeOpen := filepath.Join(dir, "open")
	if err := os.WriteFile(fakeOpen, []byte(fmt.Sprintf("#!/bin/sh\nprintf '%%s\\n' \"$@\" >> %q\n", openArgvPath)), 0o700); err != nil {
		t.Fatal(err)
	}
	deps := permissionGuideDeps{
		dataDir:     dir,
		stateMu:     stateMu,
		progress:    progress,
		executable:  func() (string, error) { return "/opt/aru/bin/aru", nil },
		fingerprint: func(string) (string, error) { return "size=10;mtime=20", nil },
		now:         clock.nowFn,
		log:         func(string) {},
		run: func(argv []string) ([]byte, int, error) {
			calls = append(calls, append([]string(nil), argv...))
			if len(argv) == 2 && argv[0] == "permissions" && argv[1] == "--request" {
				return nil, 0, nil
			}
			if len(argv) != 1 || argv[0] != "permissions" {
				t.Fatalf("unrecorded agent-desktop argv: %v", argv)
			}
			observations++
			switch observations {
			case 1, 2:
				return denied, 0, nil
			case 3:
				return accessibilityGranted, 0, nil
			case 4:
				return screenGrantedAccessibilityDenied, 0, nil
			default:
				t.Fatalf("unexpected permission observation %d", observations)
				return nil, 0, nil
			}
		},
		open: func(argv []string) (int, error) {
			opens = append(opens, append([]string(nil), argv...))
			if len(argv) != 2 || argv[0] != openSettingsBin {
				t.Fatalf("settings argv = %v, want open plus one settings URL", argv)
			}
			return execOpenCmd(ctx, []string{fakeOpen, argv[1]})
		},
	}
	runPermissionRequest(ctx, deps)
	if want := [][]string{{openSettingsBin, permissionSettingsURL["accessibility"]}}; !reflect.DeepEqual(opens, want) {
		t.Fatalf("initial opens = %v, want only accessibility before it is observed granted", opens)
	}
	var sleeps []time.Duration
	wantOpenArgvs := [][][]string{
		{{openSettingsBin, permissionSettingsURL["accessibility"]}},
		{{openSettingsBin, permissionSettingsURL["accessibility"]}, {openSettingsBin, permissionSettingsURL["screen_recording"]}},
		{{openSettingsBin, permissionSettingsURL["accessibility"]}, {openSettingsBin, permissionSettingsURL["screen_recording"]}},
	}
	wantChildArgvs := []string{
		"x-apple.systempreferences:com.apple.preference.security?Privacy_Accessibility\n",
		"x-apple.systempreferences:com.apple.preference.security?Privacy_Accessibility\n" +
			"x-apple.systempreferences:com.apple.preference.security?Privacy_ScreenCapture\n",
		"x-apple.systempreferences:com.apple.preference.security?Privacy_Accessibility\n" +
			"x-apple.systempreferences:com.apple.preference.security?Privacy_ScreenCapture\n",
	}
	wantStates := []map[string]string{
		{"accessibility": "denied", "automation": "unknown", "screen_recording": "denied"},
		{"accessibility": "granted", "automation": "unknown", "screen_recording": "denied"},
		{"accessibility": "denied", "automation": "unknown", "screen_recording": "granted"},
	}
	deps.sleep = func(d time.Duration) {
		sleeps = append(sleeps, d)
		clock.sleepFn(d)
		state, err := ReadPermissionStateFile(dir)
		if err != nil {
			t.Fatal(err)
		}
		step := len(sleeps) - 1
		if !reflect.DeepEqual(opens, wantOpenArgvs[step]) {
			t.Fatalf("settings argv after observation %d = %v, want %v", step+1, opens, wantOpenArgvs[step])
		}
		childArgv, err := os.ReadFile(openArgvPath)
		if err != nil || string(childArgv) != wantChildArgvs[step] {
			t.Fatalf("open child argv after observation %d = %q err=%v, want %q", step+1, childArgv, err, wantChildArgvs[step])
		}
		if !maps.Equal(state.Items, wantStates[step]) || state.Ready {
			t.Fatalf("permissions.json after observation %d = %+v, want %v and ready=false", step+1, state, wantStates[step])
		}
		if len(sleeps) == 3 {
			cancel()
		}
	}
	runPermissionGuide(ctx, deps)
	wantOpens := wantOpenArgvs[len(wantOpenArgvs)-1]
	if !reflect.DeepEqual(opens, wantOpens) {
		t.Fatalf("settings argv sequence = %v, want no backward reopen after the current page is observed granted", opens)
	}
	if want := [][]string{{"permissions"}, {"permissions", "--request"}, {"permissions"}, {"permissions"}, {"permissions"}}; !reflect.DeepEqual(calls, want) {
		t.Fatalf("agent-desktop argv sequence = %v, want recorded permissions checks and one request", calls)
	}
	if len(sleeps) != len(wantStates) {
		t.Fatalf("observation steps = %d, want one per state", len(sleeps))
	}
	final, err := os.ReadFile(filepath.Join(dir, permissionStateFilename))
	if err != nil {
		t.Fatal(err)
	}
	wantFinal := `{"items":{"accessibility":"denied","automation":"unknown","screen_recording":"granted"},"started_at":"0001-01-01T00:00:00Z","checked_at":"2026-11-16T12:00:04Z","requested":true,"guided":true,"grant_target":"/opt/aru/bin/aru","requested_for":[{"grant_target":"/opt/aru/bin/aru","fingerprint":"size=10;mtime=20"}],"ready":false}`
	if string(final) != wantFinal {
		t.Fatalf("final permissions.json bytes = %s, want %s", final, wantFinal)
	}
}

func TestPermissionRequestPersistsFingerprintBeforeRequest(t *testing.T) {
	dir := t.TempDir()
	var calls [][]string
	var fileBeforeRequest []byte
	opens := 0
	fingerprint := "size=10;mtime=20"
	deps := permissionGuideDeps{
		dataDir: dir,
		run: func(argv []string) ([]byte, int, error) {
			calls = append(calls, append([]string(nil), argv...))
			if len(argv) == 2 && argv[1] == "--request" {
				fileBeforeRequest, _ = os.ReadFile(filepath.Join(dir, permissionStateFilename))
			}
			return permissionRecording(t, "permissions_denied.out"), 0, nil
		},
		open:        func([]string) (int, error) { opens++; return 0, nil },
		executable:  func() (string, error) { return "/opt/aru/bin/aru", nil },
		fingerprint: func(string) (string, error) { return fingerprint, nil },
		now:         newGuideTestClock().nowFn,
		log:         func(string) {},
	}
	runPermissionRequest(context.Background(), deps)
	// A restarted process has no in-memory page cursor; the persisted mark must
	// suppress both another request and an automatic settings-page open.
	deps.progress = &permissionGuideProgress{}
	runPermissionRequest(context.Background(), deps)
	requests := 0
	for _, argv := range calls {
		if len(argv) == 2 && argv[1] == "--request" {
			requests++
		}
	}
	if requests != 1 || opens != 1 {
		t.Fatalf("calls=%v opens=%d, want one request and one initial settings page across same-fingerprint starts", calls, opens)
	}
	wantMarker := `"requested_for":[{"grant_target":"/opt/aru/bin/aru","fingerprint":"size=10;mtime=20"}]`
	if !strings.Contains(string(fileBeforeRequest), wantMarker) {
		t.Fatalf("permissions.json bytes before request = %s, want persistent marker %s", fileBeforeRequest, wantMarker)
	}
	written, err := os.ReadFile(filepath.Join(dir, permissionStateFilename))
	if err != nil || !strings.Contains(string(written), wantMarker) {
		t.Fatalf("permissions.json bytes = %s err=%v, want persistent marker", written, err)
	}
}

func TestPermissionRequestAllowsChangedFingerprint(t *testing.T) {
	dir := t.TempDir()
	fingerprint := "size=10;mtime=20"
	requests := 0
	deps := permissionGuideDeps{
		dataDir: dir,
		run: func(argv []string) ([]byte, int, error) {
			if len(argv) == 2 && argv[1] == "--request" {
				requests++
			}
			return permissionRecording(t, "permissions_denied.out"), 0, nil
		},
		open:        func([]string) (int, error) { return 0, nil },
		executable:  func() (string, error) { return "/opt/aru/bin/aru", nil },
		fingerprint: func(string) (string, error) { return fingerprint, nil },
		now:         newGuideTestClock().nowFn,
		log:         func(string) {},
	}
	runPermissionRequest(context.Background(), deps)
	fingerprint = "size=11;mtime=21"
	runPermissionRequest(context.Background(), deps)
	if requests != 2 {
		t.Fatalf("request count = %d, want another request after binary fingerprint changes", requests)
	}
}

func TestPermissionRequestWaitsForSuccessfulHandshake(t *testing.T) {
	urlStr, _ := newSelfSignedServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("pin mismatch must stop before HTTP request")
	}))
	dir := t.TempDir()
	n, err := New(Config{
		GatewayURL: urlStr, GatewayPin: "sha256:" + strings.Repeat("00", 32),
		Token: "token", Device: "mac", DataDir: dir,
	})
	if err != nil {
		t.Fatal(err)
	}
	var argv [][]string
	opens := 0
	n.permissionGuideStartRequest = func(ctx context.Context) {
		runPermissionRequest(ctx, permissionGuideDeps{
			dataDir: dir,
			run: func(args []string) ([]byte, int, error) {
				argv = append(argv, append([]string(nil), args...))
				return permissionRecording(t, "permissions_denied.out"), 0, nil
			},
			open:        func([]string) (int, error) { opens++; return 0, nil },
			executable:  func() (string, error) { return "/opt/aru/bin/aru", nil },
			fingerprint: func(string) (string, error) { return "size=1;mtime=1", nil },
			now:         time.Now,
			log:         func(string) {},
		})
	}
	err = n.Run(context.Background())
	if !proto.Is(err, proto.GATEWAY_PIN_MISMATCH) {
		t.Fatalf("Run error = %v, want GATEWAY_PIN_MISMATCH", err)
	}
	if len(argv) != 0 || opens != 0 {
		t.Fatalf("permission argv=%v opens=%d after failed handshake, want both zero", argv, opens)
	}
}

func TestWaitDesktopPermissionsErrorFailsImmediately(t *testing.T) {
	raw := []byte(`{"started_at":"2026-11-16T12:00:00Z","items":{"accessibility":"denied","screen_recording":"denied"},"ready":false,"error":"permissions exited with rc=7: exit status 7"}`)
	reads := 0
	var out strings.Builder
	waitDesktopPermissions(permissionWaitDeps{
		out: &out, dataDir: t.TempDir(), goos: "darwin", desktop: true,
		wait: testDurationPtr(10 * time.Minute), interval: time.Second,
		now:   newWaitTestClock().nowFn,
		sleep: func(time.Duration) { t.Fatal("error state must not wait for timeout") },
		read:  func(string) ([]byte, error) { reads++; return raw, nil },
	})
	if reads != 1 || !strings.Contains(out.String(), "桌面授权检测失败") || !strings.Contains(out.String(), PermissionDeniedHint) {
		t.Fatalf("reads=%d output=%q, want immediate error with shared refusal hint", reads, out.String())
	}
	if strings.Contains(out.String(), "等待截止") {
		t.Fatalf("error state waited until deadline: %s", out.String())
	}
}
