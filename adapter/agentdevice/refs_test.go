package agentdevice

import (
	"encoding/json"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/zlxlabs/agent-remote-use/adapter/agentdevice/agentdevicefake"
	"github.com/zlxlabs/agent-remote-use/adapter/agentdevice/decl"
	"github.com/zlxlabs/agent-remote-use/proto"
)

const (
	pinnedEmuTestdata = "testdata/0.21.37-pinned/emu"
	pinnedIOSTestdata = "testdata/0.21.37-pinned/ios"
)

func startPinned(t *testing.T, resource, recordings, udid, serial string, steps []fakeStep) *Adapter {
	t.Helper()
	dir := t.TempDir()
	lk := agentdevicefake.Start(t, agentdevicefake.Opts{
		Dir:        dir,
		Recordings: recordings,
		Udid:       udid,
		Serial:     serial,
		StateDir:   filepath.Join(dir, "state"),
		Steps:      steps,
	})
	target := Target{Resource: resource, Platform: platformIOS, Udid: udid}
	if serial != "" {
		target = Target{Resource: resource, Platform: platformAndroid, Serial: serial}
	}
	host, err := New(Config{
		Bin: lk.Bin, StateDir: lk.StateDir, ClaimsDir: lk.ClaimsDir,
		Targets: []Target{target},
	}, lk.Dir)
	if err != nil {
		t.Fatal(err)
	}
	return host.Bind(resource)
}

func pinMap(rec, session string) map[string]string {
	return map[string]string{rec: session}
}

func TestRefPressPinsInternalGeneration(t *testing.T) {
	t.Run("android emu", func(t *testing.T) {
		a := startPinned(t, decl.ResourceAndroidEmu, pinnedEmuTestdata, "", fakeSerial, []fakeStep{
			{Dir: "01-snapshot-home", Map: pinMap("aru-pin-emu-1", leaseSess)},
			{Dir: "02-snapshot-home-again", Map: pinMap("aru-pin-emu-1", leaseSess)},
			{Dir: "04-press-pinned-home", Map: pinMap("aru-pin-emu-1", leaseSess)},
		})
		if _, err := a.Invoke("snapshot", bindParams(t, a, nil)); err != nil {
			t.Fatal(err)
		}
		if _, err := a.Invoke("press", bindParams(t, a, map[string]any{"ref": "@e11"})); err != nil {
			t.Fatal(err)
		}
		caps := readCapture(t, a)
		if len(caps) != 3 {
			t.Fatalf("invocations=%d want 3 (user snapshot, internal snapshot, press)", len(caps))
		}
		if caps[0].Argv[0] != "snapshot" || caps[1].Argv[0] != "snapshot" || caps[2].Argv[0] != "press" {
			t.Fatalf("argv sequence=%v", [][]string{caps[0].Argv, caps[1].Argv, caps[2].Argv})
		}
		if !slices.Contains(caps[2].Argv, "@e11~s753105") {
			t.Fatalf("press argv=%q want pinned @e11~s753105", caps[2].Argv)
		}
	})
	t.Run("ios", func(t *testing.T) {
		a := startPinned(t, decl.ResourceIOSSim, pinnedIOSTestdata, fakeUdid, "", []fakeStep{
			{Dir: "01-snapshot-home", Map: pinMap("aru-pin-ios-1", leaseSess)},
			{Dir: "02-snapshot-home-again", Map: pinMap("aru-pin-ios-1", leaseSess)},
			{Dir: "04-press-pinned-home", Map: pinMap("aru-pin-ios-1", leaseSess)},
		})
		if _, err := a.Invoke("snapshot", bindParams(t, a, nil)); err != nil {
			t.Fatal(err)
		}
		if _, err := a.Invoke("press", bindParams(t, a, map[string]any{"ref": "@e9"})); err != nil {
			t.Fatal(err)
		}
		caps := readCapture(t, a)
		if len(caps) != 3 || !slices.Contains(caps[2].Argv, "@e9~s163664") {
			t.Fatalf("press argv=%v want @e9~s163664 after two snapshots", caps)
		}
	})
}

func TestRefFillAndGetPin(t *testing.T) {
	t.Run("android fill", func(t *testing.T) {
		a := startPinned(t, decl.ResourceAndroidEmu, pinnedEmuTestdata, "", fakeSerial, []fakeStep{
			{Dir: "16-snapshot-search", Map: pinMap("aru-pin-emu-1", leaseSess)},
			{Dir: "16-snapshot-search", Map: pinMap("aru-pin-emu-1", leaseSess)},
			{Dir: "17-fill-pinned", Map: pinMap("aru-pin-emu-1", leaseSess)},
		})
		if _, err := a.Invoke("snapshot", bindParams(t, a, nil)); err != nil {
			t.Fatal(err)
		}
		if _, err := a.Invoke("fill", bindParams(t, a, map[string]any{"ref": "@e2", "text": "Aru Pin"})); err != nil {
			t.Fatal(err)
		}
		caps := readCapture(t, a)
		if !slices.Contains(caps[2].Argv, "@e2~s753126") {
			t.Fatalf("fill argv=%q want @e2~s753126", caps[2].Argv)
		}
	})
	t.Run("android get", func(t *testing.T) {
		a := startPinned(t, decl.ResourceAndroidEmu, pinnedEmuTestdata, "", fakeSerial, []fakeStep{
			{Dir: "05-snapshot-sub", Map: pinMap("aru-pin-emu-1", leaseSess)},
			{Dir: "05-snapshot-sub", Map: pinMap("aru-pin-emu-1", leaseSess)},
			{Dir: "06-get-pinned", Map: pinMap("aru-pin-emu-1", leaseSess)},
		})
		if _, err := a.Invoke("snapshot", bindParams(t, a, nil)); err != nil {
			t.Fatal(err)
		}
		if _, err := a.Invoke("get", bindParams(t, a, map[string]any{"ref": "@e6"})); err != nil {
			t.Fatal(err)
		}
		caps := readCapture(t, a)
		if !slices.Contains(caps[2].Argv, "@e6~s753111") {
			t.Fatalf("get argv=%q want @e6~s753111", caps[2].Argv)
		}
	})
	t.Run("ios fill", func(t *testing.T) {
		a := startPinned(t, decl.ResourceIOSSim, pinnedIOSTestdata, fakeUdid, "", []fakeStep{
			{Dir: "14-snapshot-contacts-search", Map: pinMap("aru-pin-ios-1", leaseSess)},
			{Dir: "14-snapshot-contacts-search", Map: pinMap("aru-pin-ios-1", leaseSess)},
			{Dir: "15-fill-pinned", Map: pinMap("aru-pin-ios-1", leaseSess)},
		})
		if _, err := a.Invoke("snapshot", bindParams(t, a, nil)); err != nil {
			t.Fatal(err)
		}
		if _, err := a.Invoke("fill", bindParams(t, a, map[string]any{"ref": "@e3", "text": "Aru Pin"})); err != nil {
			t.Fatal(err)
		}
		caps := readCapture(t, a)
		if !slices.Contains(caps[2].Argv, "@e3~s163680") {
			t.Fatalf("fill argv=%q want @e3~s163680", caps[2].Argv)
		}
	})
}

func TestRefIdentityDriftRejectsWithoutAction(t *testing.T) {
	for _, drift := range []string{"13-snapshot-after-drift", "15-snapshot-after-drift-home"} {
		t.Run(drift, func(t *testing.T) {
			a := startPinned(t, decl.ResourceAndroidEmu, pinnedEmuTestdata, "", fakeSerial, []fakeStep{
				{Dir: "01-snapshot-home", Map: pinMap("aru-pin-emu-1", leaseSess)},
				{Dir: drift, Map: pinMap("aru-pin-emu-1", leaseSess)},
			})
			if _, err := a.Invoke("snapshot", bindParams(t, a, nil)); err != nil {
				t.Fatal(err)
			}
			_, err := a.Invoke("press", bindParams(t, a, map[string]any{"ref": "@e11"}))
			if !proto.Is(err, proto.BAD_REQUEST) {
				t.Fatalf("err=%v want BAD_REQUEST", err)
			}
			if !strings.Contains(err.Error(), "界面已变化") {
				t.Fatalf("err=%v want 界面已变化", err)
			}
			caps := readCapture(t, a)
			for i, c := range caps {
				if c.Argv[0] != "snapshot" {
					t.Fatalf("call %d argv=%q want only snapshot (action must not run)", i, c.Argv)
				}
			}
		})
	}
}

func TestRefUnparsableSnapshotDropsCallerFrame(t *testing.T) {
	home := agentdevicefake.Recording(t, pinnedEmuTestdata, "01-snapshot-home", "stdout")
	var envelope map[string]json.RawMessage
	if err := json.Unmarshal(home, &envelope); err != nil {
		t.Fatal(err)
	}
	delete(envelope, "data")
	unparsable, err := json.Marshal(envelope)
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	a := newStub(func(_ string, argv []string, _ []string) ([]byte, error) {
		calls++
		if argv[0] != "snapshot" {
			t.Fatalf("unexpected argv %q", argv)
		}
		if calls == 1 {
			return home, nil
		}
		return unparsable, nil
	})
	a.resource = decl.ResourceAndroidEmu
	a.cfg.Targets = []Target{{Resource: decl.ResourceAndroidEmu, Platform: platformAndroid, Serial: fakeSerial}}
	if _, err := a.Invoke("snapshot", bindParams(t, a, nil)); err != nil {
		t.Fatalf("snapshot A: %v", err)
	}
	if _, err := a.Invoke("snapshot", bindParams(t, a, nil)); err != nil {
		t.Fatalf("unparsable snapshot must still return the CLI envelope: %v", err)
	}
	before := calls
	_, err = a.Invoke("press", bindParams(t, a, map[string]any{"ref": "@e11"}))
	if !proto.Is(err, proto.BAD_REQUEST) {
		t.Fatalf("err=%v want BAD_REQUEST", err)
	}
	if !strings.Contains(err.Error(), "snapshot") {
		t.Fatalf("err=%v want snapshot first", err)
	}
	if calls != before {
		t.Fatalf("press invoked fake CLI %d extra times, want 0", calls-before)
	}
}

func TestRefRequiresSnapshotZeroCalls(t *testing.T) {
	calls := 0
	a := newStub(func(string, []string, []string) ([]byte, error) {
		calls++
		return nil, nil
	})
	_, err := a.Invoke("press", bindParams(t, a, map[string]any{"ref": "@e11"}))
	if !proto.Is(err, proto.BAD_REQUEST) {
		t.Fatalf("err=%v want BAD_REQUEST", err)
	}
	if !strings.Contains(err.Error(), "snapshot") {
		t.Fatalf("err=%v want snapshot first", err)
	}
	if calls != 0 {
		t.Fatalf("calls=%d want 0", calls)
	}
}

func TestRefCallerPinSuffixRejected(t *testing.T) {
	calls := 0
	a := newStub(func(string, []string, []string) ([]byte, error) {
		calls++
		return nil, nil
	})
	_, err := a.Invoke("press", bindParams(t, a, map[string]any{"ref": "@e11~s753105"}))
	if !proto.Is(err, proto.BAD_REQUEST) {
		t.Fatalf("err=%v want BAD_REQUEST", err)
	}
	if calls != 0 {
		t.Fatalf("calls=%d want 0", calls)
	}
}

func TestRefGenerationMismatchIsBadRequestNoRetry(t *testing.T) {
	home := agentdevicefake.Recording(t, pinnedEmuTestdata, "01-snapshot-home", "stdout")
	again := agentdevicefake.Recording(t, pinnedEmuTestdata, "02-snapshot-home-again", "stdout")
	mismatch := agentdevicefake.Recording(t, pinnedEmuTestdata, "11-press-pinned-wronggen", "stdout")
	calls := 0
	a := newStub(func(_ string, argv []string, _ []string) ([]byte, error) {
		calls++
		if argv[0] == "snapshot" {
			if calls == 1 {
				return home, nil
			}
			return again, nil
		}
		return mismatch, exitErr(1)
	})
	a.resource = decl.ResourceAndroidEmu
	a.cfg.Targets = []Target{{Resource: decl.ResourceAndroidEmu, Platform: platformAndroid, Serial: fakeSerial}}
	if _, err := a.Invoke("snapshot", bindParams(t, a, nil)); err != nil {
		t.Fatal(err)
	}
	_, err := a.Invoke("press", bindParams(t, a, map[string]any{"ref": "@e11"}))
	if !proto.Is(err, proto.BAD_REQUEST) {
		t.Fatalf("err=%v want BAD_REQUEST", err)
	}
	if !strings.Contains(err.Error(), "ref_generation_mismatch") && !strings.Contains(err.Error(), "COMMAND_FAILED") {
		t.Fatalf("err=%v want mismatch mapping", err)
	}
	if calls != 3 {
		t.Fatalf("calls=%d want 3 (snapshot+internal snapshot+press, no retry)", calls)
	}
}

func TestRefFramesDoNotCrossLeases(t *testing.T) {
	a := startPinned(t, decl.ResourceAndroidEmu, pinnedEmuTestdata, "", fakeSerial, []fakeStep{
		{Dir: "01-snapshot-home", Map: pinMap("aru-pin-emu-1", "aru-l1")},
		{Dir: "15-snapshot-after-drift-home", Map: pinMap("aru-pin-emu-1", "aru-l2")},
		{Dir: "02-snapshot-home-again", Map: pinMap("aru-pin-emu-1", "aru-l1")},
		{Dir: "04-press-pinned-home", Map: pinMap("aru-pin-emu-1", "aru-l1")},
	})
	p1, err := BindSession(mustJSON(t, nil), "l1")
	if err != nil {
		t.Fatal(err)
	}
	p2, err := BindSession(mustJSON(t, nil), "l2")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.Invoke("snapshot", p1); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Invoke("snapshot", p2); err != nil {
		t.Fatal(err)
	}
	press1, err := BindSession(mustJSON(t, map[string]any{"ref": "@e11"}), "l1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.Invoke("press", press1); err != nil {
		t.Fatal(err)
	}
	caps := readCapture(t, a)
	if len(caps) != 4 || caps[3].Argv[0] != "press" {
		t.Fatalf("captures=%d last=%v want press on l1 only", len(caps), caps)
	}
}

func TestSelectorSkipsIdentityCheck(t *testing.T) {
	a := startAndroid(t, decl.ResourceAndroidPhone, androidPhoneTestdata, fakeSerial,
		[]string{"com.android.settings"}, []fakeStep{
			{Dir: "09-fill-no-test-ime", Map: map[string]string{"aru-probe-1": leaseSess}},
		})
	if _, err := a.Invoke("fill", bindParams(t, a, map[string]any{
		"selector": phoneFillSelector,
		"text":     "Aru Probe",
	})); err != nil {
		t.Fatal(err)
	}
	caps := readCapture(t, a)
	if len(caps) != 1 || caps[0].Argv[0] != "fill" {
		t.Fatalf("selector fill must not prepend snapshot, got %v", caps)
	}
}
