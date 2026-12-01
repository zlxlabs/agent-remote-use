//go:build !windows

package ego

import (
	"context"
	"encoding/json"
	"errors"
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

func TestFakeCLIRejectsUndeclaredOptions(t *testing.T) {
	a, _, _ := newFixtureAdapter(t, "")
	cmd := exec.Command(a.cfg.Profile.CLI, "--not-declared", "nodejs")
	if err := cmd.Run(); err == nil {
		t.Fatal("fake CLI accepted an undeclared option")
	}
}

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

func TestEnsureReadyHealthFailureDoesNotStartApp(t *testing.T) {
	a, dir, paths := newFixtureAdapter(t, "")
	a.cfg.Profile.CLI = filepath.Join(dir, "missing-cli")
	var now = time.Unix(300, 0)
	a.cfg.Now = func() time.Time { return now }
	a.cfg.ReadyTimeout = 100 * time.Millisecond
	a.cfg.Wait = func(_ context.Context, d time.Duration) error {
		waitForFileContent(t, paths.appArgv, "--user-data-dir=")
		now = now.Add(d)
		return nil
	}
	params, _ := json.Marshal(Params{Script: "must-not-start"})
	internal, _ := json.Marshal(Internal{Params: params, LeaseID: "L1", DispatchID: "D-health"})
	if _, err := a.Invoke("run_script", internal); err == nil || !proto.Is(err, proto.TOOL_UNAVAILABLE) {
		t.Fatalf("missing CLI health error=%v, want TOOL_UNAVAILABLE", err)
	}
	if _, err := os.Stat(paths.appArgv); !os.IsNotExist(err) {
		t.Fatalf("app started after Health failed: %v", err)
	}
}

func TestCleanupSuccessDependsOnProcessTreeNotBrowserCloseCLI(t *testing.T) {
	for _, tc := range []struct {
		name      string
		closeErr  error
		wantError bool
	}{
		{name: "CLI failed but tree exited"},
		{name: "tree exit unconfirmed", closeErr: errors.New("cannot confirm process tree exit"), wantError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			cli := filepath.Join(dir, "missing-ego-cli")
			a, err := New(Config{DataDir: dir, Profile: Profile{Name: "work", App: filepath.Join(dir, "app"), CLI: cli}})
			if err != nil {
				t.Fatal(err)
			}
			done := make(chan struct{})
			close(done)
			inst := &instance{dir: a.profileDir(), done: make(chan struct{})}
			inst.tree = &controlledProcessTree{done: done, closeErr: tc.closeErr, closeFn: func() { close(inst.done) }}
			a.current = inst
			err = a.CleanupSession("L1", "browser:ego:work")
			if tc.wantError && err == nil {
				t.Fatal("unconfirmed process tree returned success")
			}
			if !tc.wantError && err != nil {
				t.Fatalf("Browser.close CLI failure isolated a confirmed-exited instance: %v", err)
			}
		})
	}
}

func TestCloseFailureDoesNotWaitForInstanceDone(t *testing.T) {
	for _, tc := range []struct {
		name string
		run  func(*Adapter, *instance) error
	}{
		{name: "stopSpecific", run: func(a *Adapter, inst *instance) error { return a.stopSpecific(inst, Internal{}) }},
		{name: "CleanupSession", run: func(a *Adapter, _ *instance) error { return a.CleanupSession("L1", "browser:ego:work") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, _, _ := newFixtureAdapter(t, "")
			treeDone := make(chan struct{})
			close(treeDone)
			closeErr := errors.New("injected process tree close failure")
			inst := &instance{tree: &controlledProcessTree{done: treeDone, closeErr: closeErr}, dir: a.profileDir(), done: make(chan struct{})}
			a.current = inst
			returned := make(chan error, 1)
			go func() { returned <- tc.run(a, inst) }()
			select {
			case err := <-returned:
				if !errors.Is(err, closeErr) {
					t.Fatalf("cleanup error=%v, want injected close failure", err)
				}
				close(inst.done)
			case <-time.After(2 * time.Second):
				close(inst.done)
				err := <-returned
				t.Fatalf("cleanup blocked waiting for instance.done after Close error; returned %v", err)
			}
		})
	}
}

type controlledProcessTree struct {
	done     <-chan struct{}
	closeErr error
	closeFn  func()
}

func (p *controlledProcessTree) Close() error {
	if p.closeFn != nil {
		p.closeFn()
	}
	return p.closeErr
}
func (p *controlledProcessTree) Done() <-chan struct{} { return p.done }
func (p *controlledProcessTree) WaitErr() error        { <-p.done; return nil }

func TestCopyTemplateCopiesOnlyRegularFilesAndDirectories(t *testing.T) {
	for _, tc := range []struct {
		name      string
		setup     func(t *testing.T, src, outside string)
		wantFile  string
		wantBytes string
	}{
		{
			name: "regular file",
			setup: func(t *testing.T, src, _ string) {
				t.Helper()
				if err := os.WriteFile(filepath.Join(src, "ordinary"), []byte("template"), 0o600); err != nil {
					t.Fatal(err)
				}
			},
			wantFile: "ordinary", wantBytes: "template",
		},
		{
			name: "directory",
			setup: func(t *testing.T, src, _ string) {
				t.Helper()
				if err := os.MkdirAll(filepath.Join(src, "nested"), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(src, "nested", "state"), []byte("nested"), 0o600); err != nil {
					t.Fatal(err)
				}
			},
			wantFile: "nested/state", wantBytes: "nested",
		},
		{
			name: "broken symlink",
			setup: func(t *testing.T, src, _ string) {
				t.Helper()
				if err := os.Symlink(filepath.Join(src, "missing"), filepath.Join(src, "broken")); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "symlink to outside template",
			setup: func(t *testing.T, src, outside string) {
				t.Helper()
				if err := os.WriteFile(outside, []byte("outside"), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(outside, filepath.Join(src, "external")); err != nil {
					t.Fatal(err)
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			src, dst := filepath.Join(root, "template"), filepath.Join(root, "profile")
			if err := os.Mkdir(src, 0o700); err != nil {
				t.Fatal(err)
			}
			outside := filepath.Join(root, "outside")
			tc.setup(t, src, outside)
			if err := copyTemplate(src, dst); err != nil {
				t.Fatalf("copyTemplate() error = %v", err)
			}
			copied := filepath.Join(dst, tc.wantFile)
			if tc.wantFile == "" {
				if _, err := os.Lstat(filepath.Join(dst, "broken")); !os.IsNotExist(err) {
					t.Fatalf("broken symlink was copied: err=%v", err)
				}
				if _, err := os.Lstat(filepath.Join(dst, "external")); !os.IsNotExist(err) {
					t.Fatalf("external symlink was copied: err=%v", err)
				}
				return
			}
			if got, err := os.ReadFile(copied); err != nil || string(got) != tc.wantBytes {
				t.Fatalf("copied %q = %q, err=%v; want %q", tc.wantFile, got, err, tc.wantBytes)
			}
		})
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
	prefix := "const aru = Object.freeze({\"files\":[" + mustJSON(input) + "],\"output\":" + mustJSON(output) + ",\"space\":\"aru-L1\"});\n" + taskSpaceGuardJS
	if stdin != prefix+`console.log("hello")` {
		t.Fatalf("actual CLI stdin=%q, want %q", stdin, prefix+`console.log("hello")`)
	}
	if _, err := os.Stat(filepath.Join(profileDir, "nested", "state")); err != nil {
		t.Fatalf("complete template not copied: %v", err)
	}
	if _, err := os.Stat(filepath.Join(profileDir, "SingletonLock")); !os.IsNotExist(err) {
		t.Fatalf("Singleton* was copied: err=%v", err)
	}
	if err := a.CleanupSession("L1", "browser:ego:work"); err != nil {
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
	if err := a.CleanupSession("L1", "browser:ego:work"); err != nil {
		t.Fatal(err)
	}
}

func TestKillingOnlyCLILeavesAppHeartbeatRunning(t *testing.T) {
	a, dir, paths := newFixtureAdapter(t, "")
	if err := a.ensureReady(context.Background(), Internal{}); err != nil {
		t.Fatal(err)
	}
	heartbeat := filepath.Join(dir, ProfilesDir, "work", "heartbeat")
	waitForHeartbeatGrowth(t, heartbeat, 0)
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
	afterKill, err := os.Stat(heartbeat)
	must(t, err)
	waitForHeartbeatGrowth(t, heartbeat, afterKill.Size())
	if err := a.CleanupSession("L1", "browser:ego:work"); err != nil {
		t.Fatal(err)
	}
}

func TestTimeoutKillsAppProcessTree(t *testing.T) {
	a, _, paths := newFixtureAdapter(t, "")
	t.Cleanup(func() { _ = a.stopInstance() })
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

// deadlineSignalContext lets the test deliver a deadline only after the external
// CLI fixture confirms that its descendant has inherited stdout.
type deadlineSignalContext struct {
	context.Context
	expired <-chan struct{}
}

func (ctx deadlineSignalContext) Done() <-chan struct{} { return ctx.expired }

func (ctx deadlineSignalContext) Err() error {
	select {
	case <-ctx.expired:
		return context.DeadlineExceeded
	default:
		return nil
	}
}

func TestTimeoutBoundsCLIWithDescendantHoldingStdout(t *testing.T) {
	a, dir, paths := newFixtureAdapter(t, "")
	holdPIDPath := filepath.Join(dir, "hold.pid")
	t.Setenv("EGO_HOLD_PID", holdPIDPath)
	a.LeaseGranted("L1")
	params, _ := json.Marshal(Params{Script: "RUN_HOLD_STDOUT"})
	internal, _ := json.Marshal(Internal{Params: params, LeaseID: "L1", DispatchID: "D-hold-stdout"})
	type callResult struct {
		result []byte
		err    error
	}
	expired := make(chan struct{})
	ctx := deadlineSignalContext{Context: context.Background(), expired: expired}
	done := make(chan callResult, 1)
	go func() {
		result, err := a.InvokeContext(ctx, "run_script", internal)
		done <- callResult{result: result, err: err}
	}()
	t.Cleanup(func() {
		if ctx.Err() == nil {
			close(expired)
			<-done
		}
	})
	waitForFileContent(t, holdPIDPath, "\n")
	pid, err := strconv.Atoi(strings.TrimSpace(readTestFile(t, holdPIDPath)))
	if err != nil || pid <= 0 {
		t.Fatalf("invalid stdout holder PID: %d (%v)", pid, err)
	}
	holder, err := os.FindProcess(pid)
	must(t, err)
	defer func() {
		_ = holder.Kill()
		_ = holder.Release()
	}()
	if got := readTestFile(t, paths.cliStdin); !strings.HasSuffix(got, "RUN_HOLD_STDOUT") {
		t.Fatalf("unexpected CLI stdin: %q", got)
	}
	close(expired)
	completed := <-done
	must(t, completed.err)
	var result Result
	if err := json.Unmarshal(completed.result, &result); err != nil || !result.Timeout || result.Canceled {
		t.Fatalf("bounded timeout result=%+v err=%v", result, err)
	}
	// A missing WaitDelay also returns eventually, when the fixture's sleep
	// exits. That is not a return while the inherited stdout is still open.
	stat, err := exec.Command("ps", "-o", "stat=", "-p", strconv.Itoa(pid)).Output()
	if state := strings.TrimSpace(string(stat)); err != nil || state == "" || strings.HasPrefix(state, "Z") {
		t.Fatalf("call did not return while the stdout holder was alive: state=%q err=%v", stat, err)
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
	a.cfg.ReadyTimeout = time.Second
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
		if got != "browser:ego:work:L1" {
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
	a.cfg.DataDir = filepath.Join(dir, "space in path")
	must(t, os.MkdirAll(filepath.Join(a.cfg.DataDir, TemplateDir), 0o700))
	invokeScript(t, OpenSlots(a)[0], "L1", "D-orphan", "console.log('start orphan')")
	profileDir := a.profileDir()
	// Keep the live producer's monitor from removing its PID file while the
	// recovery consumer checks and terminates the process.
	a.mu.Lock()
	inst := a.current
	err := recoverOrphanProcess(profileDir, Internal{})
	a.mu.Unlock()
	must(t, err)
	select {
	case <-inst.tree.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("matching orphan process did not exit")
	}
	pidPath := filepath.Join(profileDir, "aru-ego.pid")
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
	if err := work.CleanupSession("L-work", "browser:ego:work"); err != nil {
		t.Fatal(err)
	}
	waitForHeartbeatGrowth(t, otherHeartbeat, before.Size())
	if other.current == nil {
		t.Fatal("cleaning work profile stopped other profile")
	}
	t.Setenv("EGO_FAKE_PROFILE_DIR", otherDir)
	if err := other.CleanupSession("L-other", "browser:ego:other"); err != nil {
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
	if err := a.CleanupSession("L1", "browser:ego:work"); err == nil {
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
	t.Cleanup(func() { _ = a.Close() })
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
