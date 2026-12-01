//go:build linux || darwin

package ego

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestUnixRestartRejectsNeighborProfileAndReusedPID(t *testing.T) {
	a, dir, _ := newFixtureAdapter(t, "")
	a.cfg.Profile.Name = "work2"
	a.LeaseGranted("neighbor")
	invokeScript(t, OpenSlots(a)[0], "neighbor", "D-neighbor", "console.log('neighbor')")
	neighbor := filepath.Join(dir, ProfilesDir, "work2")
	neighborRecord := filepath.Join(neighbor, "aru-ego.pid")
	// Copy the live producer's exact PID record; argv is the only difference.
	record := readTestFile(t, neighborRecord)
	work := filepath.Join(dir, ProfilesDir, "work")
	must(t, os.MkdirAll(work, 0o700))
	stale := filepath.Join(work, "aru-ego.pid")
	must(t, os.WriteFile(stale, []byte(record), 0o600))
	if err := recoverOrphanProcess(work, Internal{}); err == nil || !strings.Contains(err.Error(), "profile directory") {
		t.Fatalf("neighbor PID record was not rejected for profile mismatch: %v", err)
	}
	if got := readTestFile(t, stale); got != record {
		t.Fatal("profile mismatch discarded the stale record")
	}

	pid, err := readEgoPID(filepath.Join(neighbor, "fake.pid"))
	must(t, err)
	if fields := strings.Fields(record); len(fields) != 2 || fields[0] != strconv.Itoa(pid) {
		t.Fatalf("producer did not record PID and start time: %q", record)
	}
	// Now argv matches, but the record represents a previous use of this PID.
	must(t, os.WriteFile(neighborRecord, []byte(strconv.Itoa(pid)+" 0\n"), 0o600))
	if err := recoverOrphanProcess(neighbor, Internal{}); err == nil || !strings.Contains(err.Error(), "start time does not match") {
		t.Fatalf("reused PID was not rejected for start time mismatch: %v", err)
	}
	heartbeat := filepath.Join(neighbor, "heartbeat")
	before, err := os.Stat(heartbeat)
	must(t, err)
	waitForHeartbeatGrowth(t, heartbeat, before.Size())
}
