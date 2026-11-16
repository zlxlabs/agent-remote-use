package agentdevice

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/zlxlabs/agent-remote-use/adapter/agentdevice/agentdevicefake"
	"github.com/zlxlabs/agent-remote-use/adapter/agentdevice/decl"
	"github.com/zlxlabs/agent-remote-use/proto"
)

func TestAndroidCleanupSessionUsesSerial(t *testing.T) {
	a := startAndroid(t, decl.ResourceAndroidEmu, androidEmuTestdata, fakeSerial, nil, []fakeStep{
		{Dir: "35-close-success", Map: map[string]string{"aru-probe-1": leaseSess}},
		{Dir: "37-device-status-post-close"},
		{Dir: "33-device-status-stale"},
	})
	if err := a.CleanupSession(leaseID, decl.ResourceAndroidEmu); err != nil {
		t.Fatalf("CleanupSession: %v", err)
	}
	caps := readCapture(t, a)
	if len(caps) != 3 {
		t.Fatalf("invocations=%d want 3", len(caps))
	}
	closeWant := []string{"close", "--session", leaseSess, "--serial", fakeSerial, "--platform", "android",
		"--json", "--daemon-transport", "socket", "--state-dir", a.cfg.StateDir}
	if !slices.Equal(caps[0].Argv, closeWant) {
		t.Fatalf("close argv=%q want %q", caps[0].Argv, closeWant)
	}
	if slices.Contains(caps[0].Argv, "--udid") {
		t.Fatalf("android close must not pass --udid: %q", caps[0].Argv)
	}
	statusWant := []string{"device", "status", "--serial", fakeSerial, "--json"}
	if !slices.Equal(caps[1].Argv, statusWant) {
		t.Fatalf("status argv=%q want %q", caps[1].Argv, statusWant)
	}
	staleWant := []string{"device", "status", "--stale", "--serial", fakeSerial, "--json"}
	if !slices.Equal(caps[2].Argv, staleWant) {
		t.Fatalf("stale argv=%q want %q", caps[2].Argv, staleWant)
	}
	for _, c := range caps[1:] {
		if slices.Contains(c.Argv, "--state-dir") || slices.Contains(c.Argv, "--daemon-transport") {
			t.Fatalf("device status must not pass --state-dir/--daemon-transport: %q", c.Argv)
		}
	}
}

func TestAndroidCleanupReusedClaimRemains(t *testing.T) {
	a := startAndroid(t, decl.ResourceAndroidEmu, androidEmuTestdata, fakeSerial, nil, []fakeStep{
		{Dir: "50-close-after-daemon-kill", Map: map[string]string{"aru-probe-4": leaseSess}},
		{Dir: "52b-device-status-reused"},
		{Dir: "53b-device-status-stale-reused", Map: map[string]string{"aru-probe-5": leaseSess}},
	})
	err := a.CleanupSession(leaseID, decl.ResourceAndroidEmu)
	if err == nil {
		t.Fatal("CleanupSession succeeded, want reused claim remains")
	}
	if !strings.Contains(err.Error(), "agentdevice-cleanup-claim-remains") {
		t.Fatalf("err=%v want literal agentdevice-cleanup-claim-remains", err)
	}
}

func TestAndroidCleanupSelectsOwnSerial(t *testing.T) {
	serialA := "SERIAL-A"
	serialB := "SERIAL-B"
	dir := t.TempDir()
	serialMap := map[string]string{"<EMU_SERIAL>": serialA}
	lk := agentdevicefake.Start(t, agentdevicefake.Opts{
		Dir:        dir,
		Recordings: androidEmuTestdata,
		Serial:     "LAYOUT-UNUSED",
		StateDir:   filepath.Join(dir, "state"),
		Steps: []fakeStep{
			{Dir: "35-close-success", Map: map[string]string{"aru-probe-1": leaseSess, "<EMU_SERIAL>": serialA}},
			{Dir: "37-device-status-post-close", Map: serialMap},
			{Dir: "33-device-status-stale", Map: serialMap},
		},
	})
	host, err := New(Config{
		Bin: lk.Bin, StateDir: lk.StateDir, ClaimsDir: lk.ClaimsDir,
		Targets: []Target{
			{Resource: decl.ResourceAndroidEmu, Platform: platformAndroid, Serial: serialA},
			{Resource: decl.ResourceAndroidPhone, Platform: platformAndroid, Serial: serialB,
				AllowedApps: []string{"com.android.settings"}},
		},
	}, lk.Dir)
	if err != nil {
		t.Fatal(err)
	}
	a := host.Bind(decl.ResourceAndroidEmu)
	if err := a.CleanupSession(leaseID, decl.ResourceAndroidEmu); err != nil {
		t.Fatalf("CleanupSession: %v", err)
	}
	caps := readCapture(t, a)
	if len(caps) != 3 {
		t.Fatalf("invocations=%d want 3", len(caps))
	}
	for i, cap := range caps {
		if !slices.Contains(cap.Argv, serialA) {
			t.Fatalf("call %d argv=%q missing this target serial", i, cap.Argv)
		}
		if slices.Contains(cap.Argv, serialB) {
			t.Fatalf("call %d argv=%q consulted other target serial", i, cap.Argv)
		}
	}
}

func TestAndroidCleanupDaemonKillCloseIsClue(t *testing.T) {
	a := startAndroid(t, decl.ResourceAndroidEmu, androidEmuTestdata, fakeSerial, nil, []fakeStep{
		{Dir: "50-close-after-daemon-kill", Map: map[string]string{"aru-probe-4": leaseSess}},
		{Dir: "37-device-status-post-close"},
		{Dir: "33-device-status-stale"},
	})
	if err := a.CleanupSession(leaseID, decl.ResourceAndroidEmu); err != nil {
		t.Fatalf("SESSION_NOT_FOUND close is a clue, views clean should succeed: %v", err)
	}
}

func TestAndroidUnknownResourceCleanupZeroCalls(t *testing.T) {
	calls := 0
	a := newStub(func(string, []string, []string) ([]byte, error) {
		calls++
		return nil, nil
	})
	a.resource = decl.ResourceAndroidEmu
	a.cfg.Targets = []Target{{Resource: decl.ResourceAndroidEmu, Platform: platformAndroid, Serial: fakeSerial}}
	if err := a.CleanupSession(leaseID, "ios-sim"); !proto.Is(err, proto.BAD_REQUEST) {
		t.Fatalf("err=%v want BAD_REQUEST", err)
	}
	if calls != 0 {
		t.Fatalf("calls=%d want 0", calls)
	}
}
