//go:build !windows

package ego

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/zlxlabs/agent-remote-use/proto"
)

func TestProfileConfigRejectsInvalidNamesAndRelativeBinaries(t *testing.T) {
	for _, name := range []string{"", "..", "with/slash", "café", strings.Repeat("x", 65)} {
		if validName(name) {
			t.Errorf("validName(%q)=true", name)
		}
	}
	if !validName("A-1_test.profile") {
		t.Fatal("ASCII name alphabet rejected a valid profile")
	}
	if _, err := New(Config{DataDir: t.TempDir(), Profile: Profile{Name: "work", App: "app", CLI: "/cli"}}); err == nil {
		t.Fatal("relative app path was accepted")
	}
}

func TestLoadProfilesMissingFileMeansNoRegistration(t *testing.T) {
	profiles, err := LoadProfiles(t.TempDir())
	if err != nil || len(profiles) != 0 {
		t.Fatalf("missing ego config: profiles=%v err=%v", profiles, err)
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, ConfigFile), []byte("null"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadProfiles(dir); err == nil {
		t.Fatal("null config was accepted instead of a profile array")
	}
}

func TestRunScriptUsesExactArgvStdinAndCopiesTemplate(t *testing.T) {
	a, dir, paths := newFixtureAdapter(t, "")
	profileDir := filepath.Join(dir, ProfilesDir, "work")
	if err := os.MkdirAll(filepath.Join(dir, TemplateDir, "nested"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, TemplateDir, "Preferences"), []byte("template-data"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, TemplateDir, "SingletonLock"), []byte("lock"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, TemplateDir, "nested", "state"), []byte("nested-data"), 0o600); err != nil {
		t.Fatal(err)
	}
	input := filepath.Join(dir, "upload.bin")
	if err := os.WriteFile(input, []byte("file"), 0o600); err != nil {
		t.Fatal(err)
	}
	output := filepath.Join(dir, "leases", "L1", "out", "result.bin")
	a.LeaseGranted("L1")
	params, _ := json.Marshal(Params{Script: `console.log("hello")`, Files: []string{input}, Output: output})
	internal, _ := json.Marshal(Internal{Params: params, LeaseID: "L1", DispatchID: "D1"})
	got, err := a.Invoke("run_script", internal)
	if err != nil {
		t.Fatal(err)
	}
	var result Result
	if err := json.Unmarshal(got, &result); err != nil {
		t.Fatal(err)
	}
	if result.ExitCode != 0 || result.Stdout != "fake stdout\n" || result.Output != output {
		t.Fatalf("result=%+v", result)
	}
	if !strings.Contains(result.Stderr, `console.log("hello")`) {
		t.Fatalf("script was not returned from stderr: %q", result.Stderr)
	}
	wantAppArgs := "--ego-server-name=aru-work\n--user-data-dir=" + profileDir + "\n"
	if got := readTestFile(t, paths.appArgv); got != wantAppArgs {
		t.Fatalf("app argv bytes=%q, want %q", got, wantAppArgs)
	}
	wantCLIArgs := "--ego-server-name=aru-work\nnodejs\n"
	if got := readTestFile(t, paths.cliArgv); got != wantCLIArgs {
		t.Fatalf("CLI argv bytes=%q, want %q", got, wantCLIArgs)
	}
	stdin := readTestFile(t, paths.cliStdin)
	prefix := "const aru = Object.freeze({\"files\":[" + mustJSON(input) + "],\"output\":" + mustJSON(output) + "});\n"
	if !strings.HasPrefix(stdin, prefix) || !strings.HasSuffix(stdin, `console.log("hello")`) {
		t.Fatalf("actual CLI stdin=%q, want prefix %q and script suffix", stdin, prefix)
	}
	if _, err := os.Stat(filepath.Join(profileDir, "nested", "state")); err != nil {
		t.Fatalf("complete template not copied: %v", err)
	}
	if _, err := os.Stat(filepath.Join(profileDir, "SingletonLock")); !os.IsNotExist(err) {
		t.Fatalf("Singleton* was copied: err=%v", err)
	}
	if err := a.CleanupSession("L1", "browser:work"); err != nil {
		t.Fatal(err)
	}
}

func TestReadinessWaitsForRandomTokenEvenWhenCLIExitsZero(t *testing.T) {
	a, _, paths := newFixtureAdapter(t, "guide")
	var now = time.Unix(100, 0)
	a.cfg.Now = func() time.Time { return now }
	a.cfg.ReadyTimeout = 3 * time.Second
	a.cfg.Wait = func(_ context.Context, d time.Duration) error {
		now = now.Add(d)
		return os.WriteFile(paths.readyMarker, []byte("ready"), 0o600)
	}
	a.LeaseGranted("L1")
	params, _ := json.Marshal(Params{Script: "console.log('ok')"})
	internal, _ := json.Marshal(Internal{Params: params, LeaseID: "L1", DispatchID: "D1"})
	if _, err := a.Invoke("run_script", internal); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(readTestFile(t, paths.cliStdin), "console.log('ok')") {
		t.Fatal("script call did not reach fake CLI after token readiness")
	}
	if err := a.CleanupSession("L1", "browser:work"); err != nil {
		t.Fatal(err)
	}
}

func TestKillingOnlyCLILeavesAppHeartbeatRunning(t *testing.T) {
	a, dir, paths := newFixtureAdapter(t, "")
	if err := a.ensureReady(context.Background()); err != nil {
		t.Fatal(err)
	}
	profileDir := filepath.Join(dir, ProfilesDir, "work")
	heartbeat := filepath.Join(profileDir, "heartbeat")
	before, err := os.Stat(heartbeat)
	if err != nil {
		t.Fatal(err)
	}
	cli := exec.Command(a.cfg.Profile.CLI, "--ego-server-name=aru-work", "nodejs")
	cli.Stdin = strings.NewReader("RUN_HANG")
	if err := cli.Start(); err != nil {
		t.Fatal(err)
	}
	waitForFileContent(t, paths.cliStdin, "RUN_HANG")
	if err := cli.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	if err := cli.Wait(); err == nil {
		t.Fatal("fake CLI kill returned success")
	}
	waitForHeartbeatGrowth(t, heartbeat, before.Size())
	if err := a.CleanupSession("L1", "browser:work"); err != nil {
		t.Fatal(err)
	}
}

func TestTimeoutKillsAppProcessTree(t *testing.T) {
	a, _, paths := newFixtureAdapter(t, "")
	a.LeaseGranted("L1")
	params, _ := json.Marshal(Params{Script: "RUN_HANG", TimeoutSeconds: 1})
	internal, _ := json.Marshal(Internal{Params: params, LeaseID: "L1", DispatchID: "D-timeout"})
	got, err := a.Invoke("run_script", internal)
	if err != nil {
		t.Fatal(err)
	}
	var result Result
	if err := json.Unmarshal(got, &result); err != nil {
		t.Fatal(err)
	}
	if !result.Timeout {
		t.Fatalf("timeout result=%+v", result)
	}
	if _, err := os.Stat(paths.appArgv); err != nil {
		t.Fatalf("fake app was not started: %v", err)
	}
	if a.current != nil {
		t.Fatal("timed-out call left ego instance alive")
	}
}

func TestCancelCallKillsAppProcessTree(t *testing.T) {
	a, _, paths := newFixtureAdapter(t, "")
	a.LeaseGranted("L1")
	params, _ := json.Marshal(Params{Script: "RUN_HANG", TimeoutSeconds: 60})
	internal, _ := json.Marshal(Internal{Params: params, LeaseID: "L1", DispatchID: "D-cancel"})
	resultCh := make(chan []byte, 1)
	errCh := make(chan error, 1)
	go func() {
		result, err := a.Invoke("run_script", internal)
		resultCh <- result
		errCh <- err
	}()
	waitForFileContent(t, paths.cliStdin, "RUN_HANG")
	if !a.CancelCall("D-cancel") {
		t.Fatal("CancelCall did not find the running CLI")
	}
	got := <-resultCh
	if err := <-errCh; err != nil {
		t.Fatal(err)
	}
	var result Result
	if err := json.Unmarshal(got, &result); err != nil {
		t.Fatal(err)
	}
	if !result.Canceled || a.current != nil {
		t.Fatalf("cancel result=%+v, current=%v", result, a.current)
	}
}

func TestCancelDuringReadinessKillsAppProcessTree(t *testing.T) {
	a, _, paths := newFixtureAdapter(t, "guide")
	a.cfg.Wait = func(ctx context.Context, _ time.Duration) error {
		<-ctx.Done()
		return ctx.Err()
	}
	params, _ := json.Marshal(Params{Script: "not-started", TimeoutSeconds: 60})
	internal, _ := json.Marshal(Internal{Params: params, LeaseID: "L1", DispatchID: "D-ready-cancel"})
	resultCh := make(chan []byte, 1)
	errCh := make(chan error, 1)
	go func() {
		result, err := a.Invoke("run_script", internal)
		resultCh <- result
		errCh <- err
	}()
	waitForFileContent(t, paths.cliStdin, "console.log(")
	if !a.CancelCall("D-ready-cancel") {
		t.Fatal("CancelCall did not find readiness call")
	}
	got := <-resultCh
	if err := <-errCh; err != nil {
		t.Fatal(err)
	}
	var result Result
	if err := json.Unmarshal(got, &result); err != nil || !result.Canceled {
		t.Fatalf("readiness cancellation result=%+v err=%v", result, err)
	}
	if a.current != nil {
		t.Fatal("canceled readiness left its app instance alive")
	}
}

func TestReadinessFailureReturnsToolUnavailableAndStopsApp(t *testing.T) {
	a, _, _ := newFixtureAdapter(t, "guide")
	var now = time.Unix(200, 0)
	a.cfg.Now = func() time.Time { return now }
	a.cfg.ReadyTimeout = 150 * time.Millisecond
	a.cfg.ReadyPollEvery = 100 * time.Millisecond
	a.cfg.Wait = func(_ context.Context, d time.Duration) error {
		now = now.Add(d)
		return nil
	}
	params, _ := json.Marshal(Params{Script: "never-ready"})
	internal, _ := json.Marshal(Internal{Params: params, LeaseID: "L1", DispatchID: "D-no-ready"})
	if _, err := a.Invoke("run_script", internal); err == nil || !proto.Is(err, proto.TOOL_UNAVAILABLE) {
		t.Fatalf("readiness failure=%v, want TOOL_UNAVAILABLE", err)
	}
	if a.current != nil {
		t.Fatal("unready instance remained registered")
	}
}

func TestUnexpectedAppExitReportsResourceLost(t *testing.T) {
	lost := make(chan string, 1)
	a, dir, _ := newFixtureAdapter(t, "")
	a.cfg.OnLost = func(resource, leaseID string) { lost <- resource + ":" + leaseID }
	a.LeaseGranted("L1")
	params, _ := json.Marshal(Params{Script: "return 1"})
	internal, _ := json.Marshal(Internal{Params: params, LeaseID: "L1", DispatchID: "D-lost"})
	if _, err := a.Invoke("run_script", internal); err != nil {
		t.Fatal(err)
	}
	pidBytes, err := os.ReadFile(filepath.Join(dir, ProfilesDir, "work", "fake.pid"))
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(string(pidBytes))
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Kill(pid, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-lost:
		if got != "browser:work:L1" {
			t.Fatalf("lost callback=%q", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("unexpected app exit was not reported")
	}
	if a.current != nil {
		t.Fatal("unexpectedly exited instance was not removed")
	}
}

func TestUnixRestartKillsOnlyAnOrphanWhoseCommandLineOwnsProfile(t *testing.T) {
	a, dir, _ := newFixtureAdapter(t, "")
	profileDir := filepath.Join(dir, ProfilesDir, "work")
	if err := os.MkdirAll(profileDir, 0o700); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(a.cfg.Profile.App, "--ego-server-name=aru-work", "--user-data-dir="+profileDir)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	waited := false
	defer func() {
		if !waited {
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			_ = cmd.Wait()
		}
	}()
	pidPath := filepath.Join(profileDir, "aru-ego.pid")
	if err := os.WriteFile(pidPath, []byte(strconv.Itoa(cmd.Process.Pid)), 0o600); err != nil {
		t.Fatal(err)
	}
	waitForFileContent(t, filepath.Join(profileDir, "fake.pid"), strconv.Itoa(cmd.Process.Pid))
	if err := recoverOrphanProcess(profileDir); err != nil {
		t.Fatal(err)
	}
	waitErr := cmd.Wait()
	waited = true
	if waitErr == nil {
		t.Fatal("orphan process unexpectedly exited successfully")
	}
	if _, err := os.Stat(pidPath); !os.IsNotExist(err) {
		t.Fatalf("orphan PID record remains: %v", err)
	}
}

func TestProfilesHaveIndependentInstanceProcessTrees(t *testing.T) {
	work, dir, _ := newFixtureAdapter(t, "")
	other, err := New(Config{DataDir: dir, Profile: Profile{Name: "other", App: work.cfg.Profile.App, CLI: work.cfg.Profile.CLI}})
	if err != nil {
		t.Fatal(err)
	}
	work.LeaseGranted("L-work")
	other.LeaseGranted("L-other")
	invoke := func(a *Adapter, leaseID, dispatchID string) {
		t.Helper()
		params, _ := json.Marshal(Params{Script: "console.log('profile')"})
		internal, _ := json.Marshal(Internal{Params: params, LeaseID: leaseID, DispatchID: dispatchID})
		if _, err := a.Invoke("run_script", internal); err != nil {
			t.Fatal(err)
		}
	}
	invoke(work, "L-work", "D-work")
	invoke(other, "L-other", "D-other")
	workDir := filepath.Join(dir, ProfilesDir, "work")
	otherDir := filepath.Join(dir, ProfilesDir, "other")
	workPID := readTestFile(t, filepath.Join(workDir, "fake.pid"))
	otherPID := readTestFile(t, filepath.Join(otherDir, "fake.pid"))
	if workPID == otherPID {
		t.Fatalf("profiles share an app process: pid=%s", workPID)
	}
	otherHeartbeat := filepath.Join(otherDir, "heartbeat")
	before, err := os.Stat(otherHeartbeat)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("EGO_FAKE_PROFILE_DIR", workDir)
	if err := work.CleanupSession("L-work", "browser:work"); err != nil {
		t.Fatal(err)
	}
	waitForHeartbeatGrowth(t, otherHeartbeat, before.Size())
	if other.current == nil {
		t.Fatal("cleaning work profile stopped other profile")
	}
	t.Setenv("EGO_FAKE_PROFILE_DIR", otherDir)
	if err := other.CleanupSession("L-other", "browser:other"); err != nil {
		t.Fatal(err)
	}
}

func TestMissingTemplateReturnsToolUnavailable(t *testing.T) {
	dir := t.TempDir()
	app, _ := filepath.Abs("testdata/fake_app.sh")
	cli, _ := filepath.Abs("testdata/fake_cli.sh")
	a, err := New(Config{DataDir: dir, Profile: Profile{Name: "work", App: app, CLI: cli}})
	if err != nil {
		t.Fatal(err)
	}
	params, _ := json.Marshal(Params{Script: "not-started"})
	internal, _ := json.Marshal(Internal{Params: params, LeaseID: "L1", DispatchID: "D-template"})
	if _, err := a.Invoke("run_script", internal); err == nil || !proto.Is(err, proto.TOOL_UNAVAILABLE) {
		t.Fatalf("missing template error=%v, want TOOL_UNAVAILABLE", err)
	}
	if a.current != nil {
		t.Fatal("missing template started an app")
	}
}

func TestCleanupCannotConfirmProcessTreeReturnsErrorAndRetainsPID(t *testing.T) {
	a, dir, _ := newFixtureAdapter(t, "")
	params, _ := json.Marshal(Params{Script: "start"})
	internal, _ := json.Marshal(Internal{Params: params, LeaseID: "L1", DispatchID: "D-cleanup-failure"})
	if _, err := a.Invoke("run_script", internal); err != nil {
		t.Fatal(err)
	}
	helperDir := t.TempDir()
	if err := os.Symlink("/bin/cat", filepath.Join(helperDir, "cat")); err != nil {
		t.Fatal(err)
	}
	oldPath := os.Getenv("PATH")
	if err := os.Setenv("PATH", helperDir); err != nil {
		t.Fatal(err)
	}
	defer os.Setenv("PATH", oldPath)
	if err := a.CleanupSession("L1", "browser:work"); err == nil {
		t.Fatal("process tree inspection failure was reported as successful cleanup")
	}
	if a.current == nil {
		t.Fatal("failed cleanup discarded the instance identity")
	}
	if _, err := os.Stat(filepath.Join(dir, ProfilesDir, "work", "aru-ego.pid")); err != nil {
		t.Fatalf("failed cleanup removed orphan identity: %v", err)
	}
}

func TestHealthDoesNotStartBrowserInstance(t *testing.T) {
	a, dir, _ := newFixtureAdapter(t, "")
	if err := a.Health(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, ProfilesDir)); !os.IsNotExist(err) {
		t.Fatalf("Health started an instance: %v", err)
	}
}

type fixturePaths struct{ appArgv, cliArgv, cliStdin, readyMarker string }

func newFixtureAdapter(t *testing.T, cliMode string) (*Adapter, string, fixturePaths) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("shell fake upstream is used for Unix process-group tests")
	}
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, TemplateDir), 0o700); err != nil {
		t.Fatal(err)
	}
	app, _ := filepath.Abs("testdata/fake_app.sh")
	cli, _ := filepath.Abs("testdata/fake_cli.sh")
	for _, path := range []string{app, cli} {
		if err := os.Chmod(path, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	paths := fixturePaths{
		appArgv: filepath.Join(dir, "app.argv"), cliArgv: filepath.Join(dir, "cli.argv"),
		cliStdin: filepath.Join(dir, "cli.stdin"), readyMarker: filepath.Join(dir, "ready.marker"),
	}
	profileDir := filepath.Join(dir, ProfilesDir, "work")
	t.Setenv("EGO_APP_ARGV", paths.appArgv)
	t.Setenv("EGO_CLI_ARGV", paths.cliArgv)
	t.Setenv("EGO_CLI_STDIN", paths.cliStdin)
	t.Setenv("EGO_READY_MARKER", paths.readyMarker)
	t.Setenv("EGO_FAKE_PROFILE_DIR", profileDir)
	t.Setenv("EGO_CLI_MODE", cliMode)
	a, err := New(Config{DataDir: dir, Profile: Profile{Name: "work", App: app, CLI: cli}})
	if err != nil {
		t.Fatal(err)
	}
	return a, dir, paths
}

func readTestFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func mustJSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return string(b)
}

func waitForFileContent(t *testing.T, path, content string) {
	t.Helper()
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	for {
		if b, err := os.ReadFile(path); err == nil && strings.Contains(string(b), content) {
			return
		}
		select {
		case <-ticker.C:
		case <-timer.C:
			t.Fatalf("timed out waiting for %s", content)
		}
	}
}

func waitForHeartbeatGrowth(t *testing.T, path string, initial int64) {
	t.Helper()
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	timer := time.NewTimer(3 * time.Second)
	defer timer.Stop()
	for {
		info, err := os.Stat(path)
		if err == nil && info.Size() > initial {
			return
		}
		select {
		case <-ticker.C:
		case <-timer.C:
			t.Fatal("sibling profile heartbeat stopped")
		}
	}
}
