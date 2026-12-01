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
	pid, err := readEgoPID(filepath.Join(neighbor, "fake.pid"))
	must(t, err)
	pidText := strconv.Itoa(pid)
	if fields := strings.Fields(record); len(fields) != 2 || fields[0] != pidText {
		t.Fatalf("producer did not record PID and start time: %q", record)
	}
	work := filepath.Join(dir, ProfilesDir, "work")
	must(t, os.MkdirAll(work, 0o700))
	stale := filepath.Join(work, "aru-ego.pid")
	must(t, os.WriteFile(stale, []byte(record), 0o600))
	if err := recoverOrphanProcess(work, Internal{}); err == nil || !strings.Contains(err.Error(), "profile directory") || strings.Contains(err.Error(), pidText) {
		t.Fatalf("want profile mismatch without a host PID, got %v", err)
	}
	if got := readTestFile(t, stale); got != record {
		t.Fatal("profile mismatch discarded the stale record")
	}

	// Now argv matches, but the record represents a previous use of this PID.
	must(t, os.WriteFile(neighborRecord, []byte(pidText+" 0\n"), 0o600))
	if err := recoverOrphanProcess(neighbor, Internal{}); err == nil || !strings.Contains(err.Error(), "start time does not match") || strings.Contains(err.Error(), pidText) {
		t.Fatalf("want start time mismatch without a host PID, got %v", err)
	}
	heartbeat := filepath.Join(neighbor, "heartbeat")
	before, err := os.Stat(heartbeat)
	must(t, err)
	waitForHeartbeatGrowth(t, heartbeat, before.Size())
}
