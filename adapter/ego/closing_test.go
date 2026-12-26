//go:build !windows

package ego

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/zlxlabs/agent-remote-use/proto"
)

func TestLastSlotCleanupDoesNotLendClosingInstanceToNewLease(t *testing.T) {
	a, dir, paths := newSlotsFixture(t, intp(2))
	lost := make(chan string, 4)
	a.cfg.OnLost = func(resource, leaseID string) { lost <- resource + ":" + leaseID }
	slots := OpenSlots(a)
	slots[0].LeaseGranted("L1")
	invokeScript(t, slots[0], "L1", "D-warmup", "console.log('warmup')")
	oldPID := fakeInstancePID(t, dir)

	// Pause the existing CLI resolution seam on Browser.close, after the
	// cleanup decision and after releasing the adapter lock.
	var lookups atomic.Int32
	entered, resume := make(chan struct{}), make(chan struct{})
	unpause := sync.OnceFunc(func() { close(resume) })
	a.cfg.GOOS = func() string {
		if lookups.Add(1) == 2 { // finishLeaseSpaces looks up the CLI first
			close(entered)
			<-resume
		}
		return runtime.GOOS
	}
	cleaned := make(chan struct{})
	var cleanupErr error
	go func() {
		cleanupErr = slots[0].CleanupSession("L1", slots[0].Resource())
		close(cleaned)
	}()
	defer func() { unpause(); <-cleaned }()
	select {
	case <-entered:
	case <-cleaned:
		t.Fatalf("cleanup returned before Browser.close: %v", cleanupErr)
	case <-time.After(5 * time.Second):
		t.Fatal("cleanup did not reach Browser.close")
	}

	slots[1].LeaseGranted("L2")
	params, err := json.Marshal(Params{Script: "MUST_NOT_RUN_ON_CLOSING_INSTANCE"})
	must(t, err)
	internal, err := json.Marshal(Internal{Params: params, LeaseID: "L2", DispatchID: "D-during-close"})
	must(t, err)
	type callOutcome struct {
		body []byte
		err  error
	}
	expired := make(chan struct{})
	ctx := deadlineSignalContext{Context: context.Background(), expired: expired}
	done := make(chan callOutcome, 1)
	go func() {
		body, err := slots[1].InvokeContext(ctx, "run_script", internal)
		done <- callOutcome{body: body, err: err}
	}()
	t.Cleanup(func() {
		if ctx.Err() == nil {
			close(expired)
			<-done
		}
	})
	deadline := time.Now().Add(5 * time.Second)
	for {
		a.mu.Lock()
		_, registered := a.calls["D-during-close"]
		a.mu.Unlock()
		if registered && !a.startMu.TryLock() {
			break
		}
		if registered {
			a.startMu.Unlock()
		}
		select {
		case got := <-done:
			t.Fatalf("call returned before deadline while instance was closing: body=%s err=%v", got.body, got.err)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("call did not reach ensureReady while instance was closing")
		}
		runtime.Gosched()
	}
	close(expired)
	completed := <-done
	must(t, completed.err)
	var result Result
	must(t, json.Unmarshal(completed.body, &result))
	if !result.Timeout || contains(readTestFile(t, paths.cliStdin), "MUST_NOT_RUN_ON_CLOSING_INSTANCE") {
		t.Fatalf("call did not time out without running a script on the closing instance: %+v", result)
	}
	if !processAlive(oldPID) {
		t.Fatal("original browser exited before the close barrier was released")
	}
	unpause()
	<-cleaned
	must(t, cleanupErr)
	if processAlive(oldPID) {
		t.Fatal("cleanup returned before the original browser exited")
	}
	invokeScript(t, slots[1], "L2", "D-after-close", "console.log('replacement')")
	newPID := fakeInstancePID(t, dir)
	if newPID == oldPID || !processAlive(newPID) {
		t.Fatalf("L2 did not get a live replacement browser: old=%d new=%d", oldPID, newPID)
	}
	select {
	case got := <-lost:
		t.Fatalf("planned close reported resource lost: %s", got)
	default:
	}

	must(t, syscall.Kill(newPID, syscall.SIGKILL))
	select {
	case got := <-lost:
		if got != "browser:ego:work#2:L2" {
			t.Fatalf("unexpected replacement exit notified %q, want slot 2 / L2", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("unexpected replacement exit did not report resource lost")
	}
}

func TestPIDFileRemovalFailureDoesNotStickToProfile(t *testing.T) {
	a, dir, _ := newFixtureAdapter(t, "")
	slot := OpenSlots(a)[0]
	slot.LeaseGranted("L1")
	invokeScript(t, slot, "L1", "D-old", "console.log('original')")
	oldPID := assertLivePIDRecord(t, dir, a.profileDir())
	pidPath := filepath.Join(a.profileDir(), orphanPIDFile)
	backup := filepath.Join(dir, "old.pid")
	// A non-empty directory makes remove fail even when running as root.
	must(t, os.Rename(pidPath, backup))
	must(t, os.Mkdir(pidPath, 0o700))
	obstruction := filepath.Join(pidPath, "entry")
	must(t, os.WriteFile(obstruction, []byte("obstruction"), 0o600))

	var logs bytes.Buffer
	previousLogOutput := log.Writer()
	log.SetOutput(&logs)
	err := slot.CleanupSession("L1", slot.Resource())
	log.SetOutput(previousLogOutput)
	var removeErr *os.PathError
	if !errors.As(err, &removeErr) || removeErr.Op != "remove" || removeErr.Path != pidPath {
		t.Fatalf("cleanup returned %v, want removal error for %s", err, pidPath)
	}
	if processAlive(oldPID) || !strings.Contains(logs.String(), "ego_pid_file_remove_failed profile=work") {
		t.Fatalf("expected exited process and visible PID removal failure; logs=%q", logs.String())
	}
	if err := a.Close(); err != nil {
		t.Errorf("later Close replayed the old removal error: %v", err)
	}

	slot.LeaseGranted("L2")
	params := json.RawMessage(`{"script":"console.log('retry')"}`)
	_, err = slot.Invoke("run_script", []byte(mustJSON(Internal{Params: params, LeaseID: "L2", DispatchID: "D-blocked"})))
	if !proto.Is(err, proto.TOOL_UNAVAILABLE) || !strings.Contains(err.Error(), "ego orphan PID recovery failed: read aru-ego.pid") || strings.Contains(err.Error(), pidPath) {
		t.Errorf("blocked startup returned %v, want a fresh PID-file read error", err)
	}

	// Restore the actual dead producer's record, not an absent-file shortcut.
	must(t, os.Remove(obstruction))
	must(t, os.Remove(pidPath))
	must(t, os.Rename(backup, pidPath))
	invokeScript(t, slot, "L2", "D-recovered", "console.log('replacement')")
	if newPID := assertLivePIDRecord(t, dir, a.profileDir()); newPID == oldPID {
		t.Fatalf("replacement reused the old PID record: %d", newPID)
	}
}

func TestEnsureReadyRefusesReplacementAfterUnconfirmedExit(t *testing.T) {
	a, dir, paths := newFixtureAdapter(t, "")
	leaderDone := make(chan struct{})
	close(leaderDone) // the leader has exited, but the rest of the tree is unconfirmed
	closeErr := errors.New("injected process tree exit confirmation failure")
	a.current = &instance{tree: &controlledProcessTree{done: leaderDone, closeErr: closeErr}, dir: a.profileDir()}
	if err := a.Close(); !errors.Is(err, closeErr) {
		t.Fatalf("closing returned %v, want tree exit confirmation failure", err)
	}

	a.LeaseGranted("L2")
	raw := []byte(mustJSON(Internal{Params: json.RawMessage(`{"script":"must not start a replacement"}`), LeaseID: "L2", DispatchID: "D-unconfirmed"}))
	_, err := a.Invoke("run_script", raw)
	if !proto.Is(err, proto.TOOL_UNAVAILABLE) || !strings.Contains(err.Error(), "ego instance termination could not be confirmed") {
		t.Errorf("new call returned %v, want TOOL_UNAVAILABLE for the unconfirmed exit", err)
	}
	// startInstance creates this directory before checking startup prerequisites.
	if _, err := os.Stat(filepath.Join(dir, ProfilesDir)); !os.IsNotExist(err) {
		t.Errorf("startup reached profile setup after unconfirmed exit: %v", err)
	}
	if _, err := os.Stat(paths.appArgv); !os.IsNotExist(err) {
		t.Errorf("replacement app started after unconfirmed exit: %v", err)
	}
}

func TestSingleSlotCancellationKeepsTerminationDiagnosticPrivate(t *testing.T) {
	const diagnostic = "cannot confirm process group 43821 exit: operation not permitted"
	for _, phase := range []string{"waiting for readiness", "entering CLI"} {
		t.Run(phase, func(t *testing.T) {
			var logs bytes.Buffer
			oldOutput := log.Writer()
			log.SetOutput(&logs)
			defer log.SetOutput(oldOutput)

			synctest.Test(t, func(t *testing.T) {
				a, _, _ := newFixtureAdapter(t, "")
				closeErr := errors.New(diagnostic)
				tree := &controlledProcessTree{done: make(chan struct{}), closeErr: closeErr}
				a.current = &instance{tree: tree, dir: a.profileDir(), done: make(chan struct{}), ready: true}
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				raw := []byte(`{"params":{"script":"must not run"},"call_id":"call-cancel","lease_id":"L1","device":"dev1","dispatch_id":"d_cancel"}`)
				invoke := func() error {
					_, err := OpenSlots(a)[0].InvokeContext(ctx, "run_script", raw)
					return err
				}
				var err error
				if phase == "waiting for readiness" {
					// Delay publication of the old tree's failure until the new
					// call is canceled while waiting for it in ensureReady.
					resume := make(chan struct{})
					unpause := sync.OnceFunc(func() { close(resume) })
					defer unpause()
					tree.closeFn = func() { <-resume }
					closed := make(chan error, 1)
					go func() { closed <- a.Close() }()
					synctest.Wait()
					returned := make(chan error, 1)
					go func() { returned <- invoke() }()
					synctest.Wait()
					select {
					case err := <-returned:
						t.Fatalf("call returned before cancellation and close confirmation: %v", err)
					default:
					}
					cancel()
					synctest.Wait()
					unpause()
					if err := <-closed; !errors.Is(err, closeErr) {
						t.Fatalf("old close returned %v, want injected process tree failure", err)
					}
					err = <-returned
				} else {
					// Resolve the CLI only after readiness is accepted. Cancel
					// before launching it, so no subprocess or sleep is needed.
					a.cfg.GOOS = func() string {
						cancel()
						return runtime.GOOS
					}
					err = invoke()
				}
				if want := "TOOL_UNAVAILABLE: ego instance termination failed"; err == nil || err.Error() != want {
					t.Errorf("caller error = %v, want %q", err, want)
				}
				wantLog := `call_id=call-cancel lease_id=L1 device=dev1 ego_instance_termination_failed dispatch_id="d_cancel" error="` + diagnostic + `"`
				if !strings.Contains(logs.String(), wantLog+"\n") {
					t.Errorf("missing private diagnostic %q in %q", wantLog, logs.String())
				}
			})
		})
	}
}

func TestSameCallWaitsForCloseAndRunsOnceOnReplacement(t *testing.T) {
	a, dir, _ := newSlotsFixture(t, intp(2))
	logPath := filepath.Join(dir, "stdin.log")
	t.Setenv("EGO_CLI_STDIN_LOG", logPath)
	slots := OpenSlots(a)
	slots[0].LeaseGranted("L1")
	invokeScript(t, slots[0], "L1", "D-old", "console.log('original')")
	oldPID := assertLivePIDRecord(t, dir, a.profileDir())

	synctest.Test(t, func(t *testing.T) {
		entered, resume := make(chan struct{}), make(chan struct{})
		unpause := sync.OnceFunc(func() { close(resume) })
		// Stop any replacement inside the bubble that owns its process waiter.
		defer func() { must(t, a.Close()) }()
		defer unpause()
		var lookups atomic.Int32
		a.cfg.GOOS = func() string {
			if lookups.Add(1) == 2 { // finishLeaseSpaces looks up the CLI first
				close(entered)
				<-resume
			}
			return runtime.GOOS
		}
		cleaned := make(chan error, 1)
		go func() { cleaned <- slots[0].CleanupSession("L1", slots[0].Resource()) }()
		select {
		case <-entered:
		case err := <-cleaned:
			t.Fatalf("cleanup did not reach Browser.close: %v", err)
		}
		if !processAlive(oldPID) {
			t.Fatal("old process exited before Browser.close")
		}

		oldTrace := readTestFile(t, logPath)
		slots[1].LeaseGranted("L2")
		const script = "console.log('same-dispatch-across-close')"
		raw := []byte(mustJSON(Internal{Params: json.RawMessage(mustJSON(Params{Script: script, TimeoutSeconds: 60})), LeaseID: "L2", DispatchID: "D-waiting"}))
		type outcome struct {
			body []byte
			err  error
		}
		result := make(chan outcome, 1)
		go func() {
			body, err := slots[1].Invoke("run_script", raw)
			result <- outcome{body, err}
		}()
		// All goroutines in the bubble are blocked: the invocation has reached
		// the barrier, not merely been queued by the test goroutine.
		synctest.Wait()
		select {
		case got := <-result:
			t.Fatalf("same call returned before close: %s, %v", got.body, got.err)
		default:
		}
		if got := readTestFile(t, logPath); got != oldTrace {
			t.Fatal("new call sent input to the CLI while close was paused")
		}
		if got := assertLivePIDRecord(t, dir, a.profileDir()); got != oldPID {
			t.Fatal("replacement PID record was published before closure was confirmed")
		}

		unpause()
		must(t, <-cleaned)
		got := <-result
		must(t, got.err)
		var res Result
		must(t, json.Unmarshal(got.body, &res))
		if res.Canceled || res.Timeout || res.ExitCode != 0 || res.Stdout != "fake stdout\n" {
			t.Fatalf("waiting call did not execute successfully: %+v", res)
		}
		newPID := assertLivePIDRecord(t, dir, a.profileDir())
		if newPID == oldPID || processAlive(oldPID) {
			t.Fatalf("waiting call did not use a replacement: old PID %d, new PID %d", oldPID, newPID)
		}
		trace := readTestFile(t, logPath)
		if strings.Count(trace, script) != 1 || !strings.Contains(trace, fmt.Sprintf("%s\n===PID=== %d\n", script, newPID)) {
			t.Fatalf("want exactly one script invocation on PID %d, trace: %q", newPID, trace)
		}
	})
}
