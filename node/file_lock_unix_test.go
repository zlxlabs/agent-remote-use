//go:build !windows

package node

import (
	"os"
	"os/exec"
	"testing"
	"time"
)

func TestInputFileHashDoesNotBlockOtherLease(t *testing.T) {
	fg := newFakeGateway(t)
	fg.setFile([]byte("original"), "input")
	n := newNodeForTest(t, fg.srv.URL, nil)
	grantLease(n, "L1")
	grantLease(n, "L2")
	path, err := n.fetchInputFile(&callEnv{n: n, LeaseID: "L1"}, "f_test")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if output, err := exec.Command("mkfifo", path).CombinedOutput(); err != nil {
		t.Fatalf("mkfifo: %s: %v", output, err)
	}
	first := make(chan error, 1)
	go func() { _, err := n.fetchInputFile(&callEnv{n: n, LeaseID: "L1"}, "f_test"); first <- err }()
	writer, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	second := make(chan error, 1)
	go func() { _, err := n.fetchInputFile(&callEnv{n: n, LeaseID: "L2"}, "f_test"); second <- err }()
	var timedOut bool
	select {
	case err := <-second:
		if err != nil {
			t.Errorf("other lease: %v", err)
		}
	case <-time.After(3 * time.Second):
		timedOut = true
	}
	if _, err := writer.Write([]byte("original")); err != nil {
		t.Error(err)
	}
	if err := writer.Close(); err != nil {
		t.Error(err)
	}
	if err := <-first; err != nil {
		t.Errorf("first lease: %v", err)
	}
	if timedOut {
		<-second
		t.Fatal("other lease blocked behind cache hash")
	}

	// A stale in-progress hash must not cause a second download after a
	// different caller has replaced the cache entry with a fresh download.
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if output, err := exec.Command("mkfifo", path).CombinedOutput(); err != nil {
		t.Fatalf("mkfifo: %s: %v", output, err)
	}
	go func() { _, err := n.fetchInputFile(&callEnv{n: n, LeaseID: "L1"}, "f_test"); first <- err }()
	writer, err = os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	freshPath, err := n.fetchInputFile(&callEnv{n: n, LeaseID: "L1"}, "f_test")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := writer.Write([]byte("outdated")); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	if err := <-first; err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(freshPath)
	if err != nil || string(b) != "original" {
		t.Fatalf("fresh content=%q err=%v", b, err)
	}
	if fg.fetchCount() != 3 {
		t.Fatalf("downloads=%d; want initial, other lease, and one refresh", fg.fetchCount())
	}
}
