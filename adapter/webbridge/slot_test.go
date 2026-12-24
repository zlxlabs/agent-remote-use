package webbridge

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/zlxlabs/agent-remote-use/proto"
)

func slotsOf(n int) *int { return &n }

func TestSlotsValidationAndResourceNames(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, ConfigFile)
	for _, tc := range []struct {
		json string
		err  bool
	}{
		{json: `{"profiles":[{"name":"work","command":"fake"}]}`},
		{json: `{"profiles":[{"name":"work","command":"fake","slots":1}]}`},
		{json: `{"profiles":[{"name":"work","command":"fake","slots":16}]}`},
		{json: `{"profiles":[{"name":"work","command":"fake","slots":0}]}`, err: true},
		{json: `{"profiles":[{"name":"work","command":"fake","slots":-1}]}`, err: true},
		{json: `{"profiles":[{"name":"work","command":"fake","slots":17}]}`, err: true},
		{json: `{"profiles":[{"name":"work#1","command":"fake"}]}`, err: true},
	} {
		if err := os.WriteFile(path, []byte(tc.json), 0o600); err != nil {
			t.Fatal(err)
		}
		profiles, err := LoadProfiles(dir)
		if tc.err {
			if !proto.Is(err, proto.BAD_REQUEST) {
				t.Errorf("json=%s error=%v want BAD_REQUEST", tc.json, err)
			}
			continue
		}
		if err != nil || len(profiles) != 1 {
			t.Fatalf("json=%s profiles=%+v err=%v", tc.json, profiles, err)
		}
	}
}

func TestProfileFromResourceRejectsHash(t *testing.T) {
	for _, c := range []struct {
		resource, slot string
		profileOK      bool
		slotOK         bool
	}{
		{resource: "browser:webbridge:work", slot: "work", profileOK: true, slotOK: true},
		{resource: "browser:webbridge:work#1", slot: "work#1", slotOK: true},
		{resource: "browser:webbridge:work#16", slot: "work#16", slotOK: true},
		{resource: "browser:webbridge:work#0"},
		{resource: "browser:webbridge:work#17"},
		{resource: "browser:webbridge:work#01"},
		{resource: "browser:webbridge:work#1#2"},
		{resource: "browser:webbridge:foo#bar"},
		{resource: "browser:webbridge:"},
		{resource: "browser:webbridge"},
		{resource: "browser:work"},
		{resource: "browser:ego:work"},
		{resource: "browser:webbridge:foo:bar"},
		{resource: "desktop:agent-desktop"},
	} {
		_, pok := ProfileFromResource(c.resource)
		slot, sok := SlotNameFromResource(c.resource)
		if pok != c.profileOK || sok != c.slotOK || (sok && slot != c.slot) {
			t.Errorf("%s profileOK=%v slot=(%q,%v) want profileOK=%v slot=(%q,%v)",
				c.resource, pok, slot, sok, c.profileOK, c.slot, c.slotOK)
		}
	}
}

func TestOpenSlotsNamesAndBindSession(t *testing.T) {
	one, err := New(Config{DataDir: t.TempDir(), Profile: Profile{Name: "work", Command: "fake"}})
	if err != nil {
		t.Fatal(err)
	}
	got := OpenSlots(one)
	if len(got) != 1 || got[0].Resource() != "browser:webbridge:work" || got[0].Decl().Resource != "browser:webbridge:work" {
		t.Fatalf("slots=1 resources=%v", slotResources(got))
	}
	params, err := BindSession([]byte(`{}`), "L1", "work")
	if err != nil {
		t.Fatal(err)
	}
	if sessionOf(t, params) != "L1:work" {
		t.Fatalf("slots=1 session=%s", sessionOf(t, params))
	}

	two, err := New(Config{DataDir: t.TempDir(), Profile: Profile{Name: "work", Command: "fake", Slots: slotsOf(2)}})
	if err != nil {
		t.Fatal(err)
	}
	got = OpenSlots(two)
	if len(got) != 2 || got[0].Resource() != "browser:webbridge:work#1" || got[1].Resource() != "browser:webbridge:work#2" {
		t.Fatalf("slots=2 resources=%v", slotResources(got))
	}
	params, err = BindSession([]byte(`{}`), "L1", "work#1")
	if err != nil {
		t.Fatal(err)
	}
	if sessionOf(t, params) != "L1:work#1" {
		t.Fatalf("slot session=%s", sessionOf(t, params))
	}
}

func TestSlotDaemonLossReportsEachSlotAndCleanupIsIsolated(t *testing.T) {
	capture := filepath.Join(t.TempDir(), "request.json")
	t.Setenv("ARU_TEST_WEBBRIDGE_HELPER", "1")
	t.Setenv("ARU_TEST_WEBBRIDGE_CAPTURE", capture)
	lost := make(chan struct {
		resource string
		leaseID  string
	}, 2)
	adapter, err := New(Config{
		DataDir:       t.TempDir(),
		Profile:       Profile{Name: "work", Port: 0, Command: os.Args[0], Args: []string{"-test.run=^TestWebBridgeFakeDaemonProcess$", "--", "--addr", "127.0.0.1:{port}"}, Slots: slotsOf(2)},
		CheckInterval: 10 * time.Millisecond,
		OnLost: func(resource, leaseID string) {
			lost <- struct {
				resource string
				leaseID  string
			}{resource, leaseID}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := adapter.Close(); err != nil {
			t.Errorf("stop fake WebBridge: %v", err)
		}
	})
	slots := OpenSlots(adapter)
	if err := slots[0].Start(); err != nil {
		t.Fatal(err)
	}
	if err := slots[1].Start(); err != nil {
		t.Fatal(err)
	}
	waitAdapterAvailable(t, adapter)
	slots[0].LeaseGranted("L1")
	slots[1].LeaseGranted("L2")

	params, err := BindSession([]byte(`{}`), "L1", "work#1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := slots[0].Invoke("screenshot", params); err != nil {
		t.Fatal(err)
	}
	if err := slots[0].CleanupSession("L1", "browser:webbridge:work#1"); err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(capture)
	if err != nil {
		t.Fatal(err)
	}
	var closed struct {
		Action, Session string
	}
	if err := json.Unmarshal(body, &closed); err != nil || closed.Action != "close_session" || closed.Session != "L1:work#1" {
		t.Fatalf("cleanup payload=%s", body)
	}
	adapter.mu.Lock()
	_, stillHeld := adapter.sessions["L2:work#2"]
	adapter.mu.Unlock()
	if !stillHeld {
		t.Fatal("cleanup of slot#1 must not drop slot#2 session")
	}
	if err := slots[0].CleanupSession("L1", "browser:webbridge:work#2"); !proto.Is(err, proto.BAD_REQUEST) {
		t.Fatalf("cross-slot cleanup error=%v want BAD_REQUEST", err)
	}
	slots[0].LeaseGranted("L1")

	adapter.mu.Lock()
	process := adapter.process.cmd.Process
	adapter.mu.Unlock()
	if err := process.Kill(); err != nil {
		t.Fatal(err)
	}
	seen := map[string]string{}
	deadline := time.After(5 * time.Second)
	for len(seen) < 2 {
		select {
		case event := <-lost:
			seen[event.resource] = event.leaseID
		case <-deadline:
			t.Fatalf("OnLost per slot got %v", seen)
		}
	}
	if seen["browser:webbridge:work#1"] != "L1" || seen["browser:webbridge:work#2"] != "L2" {
		t.Fatalf("OnLost events=%v want browser:webbridge:work#1=L1 browser:webbridge:work#2=L2", seen)
	}
}

func slotResources(slots []*Slot) []string {
	out := make([]string, len(slots))
	for i, s := range slots {
		out[i] = s.Resource()
	}
	return out
}

func sessionOf(t *testing.T, params []byte) string {
	t.Helper()
	var values map[string]json.RawMessage
	if err := json.Unmarshal(params, &values); err != nil {
		t.Fatal(err)
	}
	var session string
	if err := json.Unmarshal(values["session"], &session); err != nil {
		t.Fatal(err)
	}
	return session
}
