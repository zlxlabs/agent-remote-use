//go:build !windows

package ego

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/zlxlabs/agent-remote-use/proto"
)

func intp(v int) *int { return &v }

func contains(s, substr string) bool { return strings.Contains(s, substr) }

func splitCalls(body string) []string { return strings.Split(body, "===CALL===\n") }

func readEgoPID(path string) (int, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0, err
	}
	return strconv.Atoi(string(b))
}

func TestLoadProfilesSlotsValidation(t *testing.T) {
	writeConfig := func(t *testing.T, slots string) string {
		t.Helper()
		dir := t.TempDir()
		body := `[{"name":"work","app":"/app","cli":"/cli"` + slots + `}]`
		if err := os.WriteFile(filepath.Join(dir, ConfigFile), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	for _, tc := range []struct {
		slots   string
		wantErr bool
		want    int
	}{
		{slots: "", want: 1},
		{slots: `,"slots":1`, want: 1},
		{slots: `,"slots":2`, want: 2},
		{slots: `,"slots":16`, want: 16},
		{slots: `,"slots":0`, wantErr: true},
		{slots: `,"slots":17`, wantErr: true},
		{slots: `,"slots":-1`, wantErr: true},
	} {
		t.Run("slots"+tc.slots, func(t *testing.T) {
			profiles, err := LoadProfiles(writeConfig(t, tc.slots))
			if tc.wantErr {
				if err == nil || !proto.Is(err, proto.BAD_REQUEST) {
					t.Fatalf("LoadProfiles slots%s error=%v, want BAD_REQUEST", tc.slots, err)
				}
				return
			}
			if err != nil || len(profiles) != 1 || SlotCount(profiles[0]) != tc.want {
				t.Fatalf("LoadProfiles slots%s profiles=%v err=%v, want slots=%d", tc.slots, profiles, err, tc.want)
			}
		})
	}
	if _, err := LoadProfiles(writeConfig(t, `,"slots":true`)); err == nil {
		t.Fatal("non-integer slots was accepted")
	}
	if _, err := New(Config{DataDir: t.TempDir(), Profile: Profile{Name: "work", App: "/app", CLI: "/cli", Slots: intp(17)}}); err == nil || !proto.Is(err, proto.BAD_REQUEST) {
		t.Fatalf("New slots=17 error=%v, want BAD_REQUEST", err)
	}
	if validName("a#b") {
		t.Fatal("profile name containing # was accepted")
	}
}

func TestOpenSlotsResourceNames(t *testing.T) {
	a, _, _ := newSlotsFixture(t, nil)
	slots := OpenSlots(a)
	if len(slots) != 1 || slots[0].Resource() != "browser:work" || slots[0].Decl().Resource != "browser:work" {
		t.Fatalf("default slots=%v", slotResources(slots))
	}
	two, _, _ := newSlotsFixture(t, intp(2))
	slots = OpenSlots(two)
	want := []string{"browser:work#1", "browser:work#2"}
	if len(slots) != 2 {
		t.Fatalf("slots=2 opened %v", slotResources(slots))
	}
	for i, s := range slots {
		if s.Resource() != want[i] || s.Decl().Resource != want[i] {
			t.Fatalf("slot %d resource=%s decl=%s, want %s", i, s.Resource(), s.Decl().Resource, want[i])
		}
	}
}

func slotResources(slots []*Slot) []string {
	out := make([]string, len(slots))
	for i, s := range slots {
		out[i] = s.Resource()
	}
	return out
}

func TestInvokeInjectsSpaceIntoScript(t *testing.T) {
	a, dir, _ := newSlotsFixture(t, intp(2))
	t.Cleanup(func() { _ = a.stopInstance() })
	log := filepath.Join(dir, "stdin.log")
	t.Setenv("EGO_CLI_STDIN_LOG", log)
	slots := OpenSlots(a)
	for i, leaseID := range []string{"L1", "L2"} {
		slots[i].LeaseGranted(leaseID)
		params, _ := json.Marshal(Params{Script: "console.log('" + leaseID + "')"})
		internal, _ := json.Marshal(Internal{Params: params, LeaseID: leaseID, DispatchID: "D-" + leaseID})
		if _, err := slots[i].Invoke("run_script", internal); err != nil {
			t.Fatal(err)
		}
	}
	body, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	for _, leaseID := range []string{"L1", "L2"} {
		want := `const aru = Object.freeze({"files":[],"output":"","space":"aru-` + leaseID + `"});`
		if !contains(string(body), want) {
			t.Fatalf("stdin log missing %q:\n%s", want, body)
		}
	}
}

func TestSlotCallsSerializePerSlot(t *testing.T) {
	a, dir, paths := newSlotsFixture(t, intp(2))
	t.Cleanup(func() { _ = a.stopInstance() })
	log := filepath.Join(dir, "stdin.log")
	t.Setenv("EGO_CLI_STDIN_LOG", log)
	slots := OpenSlots(a)
	slots[0].LeaseGranted("L1")
	slots[1].LeaseGranted("L2")
	warm, err := func() ([]byte, error) {
		params, _ := json.Marshal(Params{Script: "console.log('warmup')"})
		internal, _ := json.Marshal(Internal{Params: params, LeaseID: "L1", DispatchID: "D-warmup"})
		return slots[0].Invoke("run_script", internal)
	}()
	if err != nil {
		t.Fatalf("slot invoke failed before serialization check: %v", err)
	}
	_ = warm
	invoke := func(slot *Slot, leaseID, dispatchID, script string) chan error {
		ch := make(chan error, 1)
		go func() {
			params, _ := json.Marshal(Params{Script: script, TimeoutSeconds: 60})
			internal, _ := json.Marshal(Internal{Params: params, LeaseID: leaseID, DispatchID: dispatchID})
			_, err := slot.Invoke("run_script", internal)
			ch <- err
		}()
		return ch
	}
	hang := invoke(slots[0], "L1", "D-hang", "RUN_HANG")
	waitForFileContent(t, paths.cliStdin, "RUN_HANG")
	other := invoke(slots[1], "L2", "D-other", "console.log('other')")
	select {
	case err := <-other:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("call on another slot did not run while slot 1 was busy")
	}
	same := invoke(slots[0], "L1", "D-same", "console.log('same')")
	if !a.CancelCall("D-hang") {
		t.Fatal("CancelCall missed the busy call")
	}
	if err := <-hang; err != nil {
		t.Fatal(err)
	}
	if err := <-same; err != nil {
		t.Fatal(err)
	}
	scripts := callScripts(t, log)
	want := []string{"RUN_HANG", "console.log('other')", "console.log('same')"}
	at := 0
	for _, w := range want {
		found := -1
		for i := at; i < len(scripts); i++ {
			if contains(scripts[i], w) {
				found = i
				break
			}
		}
		if found < 0 {
			t.Fatalf("script %q out of order in %q", w, scripts)
		}
		at = found + 1
	}
}

func callScripts(t *testing.T, path string) []string {
	t.Helper()
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, chunk := range splitCalls(string(body)) {
		if chunk != "" {
			out = append(out, chunk)
		}
	}
	return out
}

func TestSlotReleaseFinishesOnlyOwnSpaces(t *testing.T) {
	a, dir, paths := newSlotsFixture(t, intp(2))
	spaces := filepath.Join(dir, "spaces")
	t.Setenv("EGO_FAKE_SPACES", spaces)
	slots := OpenSlots(a)
	slots[0].LeaseGranted("L1")
	slots[1].LeaseGranted("L2")
	run := func(slot *Slot, leaseID, dispatchID string) {
		t.Helper()
		params, _ := json.Marshal(Params{Script: "console.log('run')"})
		internal, _ := json.Marshal(Internal{Params: params, LeaseID: leaseID, DispatchID: dispatchID})
		if _, err := slot.Invoke("run_script", internal); err != nil {
			t.Fatal(err)
		}
	}
	run(slots[0], "L1", "D-r1")
	run(slots[1], "L2", "D-r2")
	pid := fakeInstancePID(t, dir)
	if err := slots[0].CleanupSession("L1", "browser:work#1"); err != nil {
		t.Fatal(err)
	}
	left := readTestFile(t, spaces)
	if contains(left, "aru-L1") || !contains(left, "aru-L2") {
		t.Fatalf("spaces after slot#1 release=%q", left)
	}
	stdin := readTestFile(t, paths.cliStdin)
	if !contains(stdin, "listTaskSpaces()") || !contains(stdin, "aru-L1") || contains(stdin, "aru-L2") {
		t.Fatalf("cleanup script stdin=%q", stdin)
	}
	if !processAlive(pid) {
		t.Fatal("slot#1 release stopped the shared instance")
	}
	if err := slots[1].CleanupSession("L2", "browser:work#2"); err != nil {
		t.Fatal(err)
	}
	waitForProcessExit(t, pid)
	if a.current != nil {
		t.Fatal("final release left the instance registered")
	}
}

func TestSlotReleaseFailureIsolatesSlot(t *testing.T) {
	a, dir, _ := newSlotsFixture(t, intp(2))
	t.Setenv("EGO_FAKE_SPACES", filepath.Join(dir, "spaces"))
	t.Setenv("EGO_CLEAN_FAIL", "1")
	slots := OpenSlots(a)
	slots[0].LeaseGranted("L1")
	params, _ := json.Marshal(Params{Script: "console.log('run')"})
	internal, _ := json.Marshal(Internal{Params: params, LeaseID: "L1", DispatchID: "D-fail"})
	if _, err := slots[0].Invoke("run_script", internal); err != nil {
		t.Fatal(err)
	}
	err := slots[0].CleanupSession("L1", "browser:work#1")
	if err == nil || !proto.Is(err, proto.TOOL_UNAVAILABLE) {
		t.Fatalf("cleanup failure error=%v, want TOOL_UNAVAILABLE", err)
	}
	if a.current == nil {
		t.Fatal("failed cleanup discarded the shared instance")
	}
}

func TestSlotTimeoutKillsOnlyTheCall(t *testing.T) {
	a, dir, _ := newSlotsFixture(t, intp(2))
	t.Cleanup(func() { _ = a.stopInstance() })
	slots := OpenSlots(a)
	slots[0].LeaseGranted("L1")
	slots[1].LeaseGranted("L2")
	params, _ := json.Marshal(Params{Script: "RUN_HANG", TimeoutSeconds: 1})
	internal, _ := json.Marshal(Internal{Params: params, LeaseID: "L1", DispatchID: "D-timeout"})
	got, err := slots[0].Invoke("run_script", internal)
	if err != nil {
		t.Fatal(err)
	}
	var result Result
	if err := json.Unmarshal(got, &result); err != nil || !result.Timeout {
		t.Fatalf("timeout result=%+v err=%v", result, err)
	}
	pid := fakeInstancePID(t, dir)
	if !processAlive(pid) {
		t.Fatal("timeout stopped the shared instance")
	}
	params2, _ := json.Marshal(Params{Script: "console.log('still-ok')"})
	internal2, _ := json.Marshal(Internal{Params: params2, LeaseID: "L2", DispatchID: "D-after"})
	if _, err := slots[1].Invoke("run_script", internal2); err != nil {
		t.Fatalf("other slot call after timeout: %v", err)
	}
}

func TestInstanceExitNotifiesEverySlotHolder(t *testing.T) {
	a, dir, _ := newSlotsFixture(t, intp(2))
	lost := make(chan string, 4)
	a.cfg.OnLost = func(resource, leaseID string) { lost <- resource + ":" + leaseID }
	slots := OpenSlots(a)
	slots[0].LeaseGranted("L1")
	slots[1].LeaseGranted("L2")
	run := func(slot *Slot, leaseID, dispatchID string) {
		t.Helper()
		params, _ := json.Marshal(Params{Script: "console.log('run')"})
		internal, _ := json.Marshal(Internal{Params: params, LeaseID: leaseID, DispatchID: dispatchID})
		if _, err := slot.Invoke("run_script", internal); err != nil {
			t.Fatal(err)
		}
	}
	run(slots[0], "L1", "D-lost1")
	run(slots[1], "L2", "D-lost2")
	pid := fakeInstancePID(t, dir)
	if err := syscall.Kill(pid, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	got := make(map[string]bool, 2)
	for i := 0; i < 2; i++ {
		select {
		case msg := <-lost:
			got[msg] = true
		case <-time.After(5 * time.Second):
			t.Fatalf("missing lost notifications, got %v", got)
		}
	}
	if !got["browser:work#1:L1"] || !got["browser:work#2:L2"] {
		t.Fatalf("lost notifications=%v", got)
	}
}

func newSlotsFixture(t *testing.T, slots *int) (*Adapter, string, fixturePaths) {
	t.Helper()
	base, dir, paths := newFixtureAdapter(t, "")
	a, err := New(Config{DataDir: dir, Profile: Profile{Name: "work", App: base.cfg.Profile.App, CLI: base.cfg.Profile.CLI, Slots: slots}})
	if err != nil {
		t.Fatal(err)
	}
	return a, dir, paths
}

func fakeInstancePID(t *testing.T, dir string) int {
	t.Helper()
	pid, err := readEgoPID(filepath.Join(dir, ProfilesDir, "work", "fake.pid"))
	if err != nil {
		t.Fatal(err)
	}
	return pid
}

func processAlive(pid int) bool { return syscall.Kill(pid, 0) == nil }

func waitForProcessExit(t *testing.T, pid int) {
	t.Helper()
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	for {
		if !processAlive(pid) {
			return
		}
		select {
		case <-ticker.C:
		case <-timer.C:
			t.Fatalf("instance pid %d still alive", pid)
		}
	}
}
