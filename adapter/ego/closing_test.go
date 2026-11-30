//go:build !windows

package ego

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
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
	params, err := json.Marshal(Params{Script: "MUST_NOT_RUN_ON_CLOSING_INSTANCE", TimeoutSeconds: 1})
	must(t, err)
	internal, err := json.Marshal(Internal{Params: params, LeaseID: "L2", DispatchID: "D-during-close"})
	must(t, err)
	got, err := slots[1].Invoke("run_script", internal)
	must(t, err)
	var result Result
	must(t, json.Unmarshal(got, &result))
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
	// Remove the fake app's exit marker; a real app does not persist this signal.
	must(t, os.Remove(filepath.Join(a.profileDir(), "aru-close.request")))
	must(t, os.Remove(filepath.Join(a.profileDir(), "fake.pid")))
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
