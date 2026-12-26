//go:build !windows

package ego

import (
	"context"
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

// must fails the test on a non-nil error.
func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func contains(s, substr string) bool { return strings.Contains(s, substr) }

func splitCalls(body string) []string { return strings.Split(body, "===CALL===\n") }

func readEgoPID(path string) (int, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0, err
	}
	return strconv.Atoi(string(b))
}

func invokeScript(t *testing.T, slot *Slot, leaseID, dispatchID, script string) {
	t.Helper()
	params, _ := json.Marshal(Params{Script: script})
	internal, _ := json.Marshal(Internal{Params: params, LeaseID: leaseID, DispatchID: dispatchID})
	_, err := slot.Invoke("run_script", internal)
	must(t, err)
}

func TestLoadProfilesSlotsValidation(t *testing.T) {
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
			dir := t.TempDir()
			body := `[{"name":"work","app":"/app","cli":"/cli"` + tc.slots + `}]`
			if err := os.WriteFile(filepath.Join(dir, ConfigFile), []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
			profiles, err := LoadProfiles(dir)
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
	if validName("a#b") {
		t.Fatal("profile name containing # was accepted")
	}
	if validName("a:b") {
		t.Fatal("profile name containing : was accepted")
	}
}

func TestOpenSlotsResourceNames(t *testing.T) {
	one, _, _ := newSlotsFixture(t, nil)
	slots := OpenSlots(one)
	if len(slots) != 1 || slots[0].Resource() != "browser:ego:work" {
		t.Fatalf("default slots: %d slots, resource=%s", len(slots), slots[0].Resource())
	}
	two, _, _ := newSlotsFixture(t, intp(2))
	slots = OpenSlots(two)
	want := []string{"browser:ego:work#1", "browser:ego:work#2"}
	if len(slots) != len(want) {
		t.Fatalf("slots=2 opened %d slots", len(slots))
	}
	for i, s := range slots {
		if s.Resource() != want[i] || s.Decl().Resource != want[i] {
			t.Fatalf("slot %d resource=%s decl=%s, want %s", i, s.Resource(), s.Decl().Resource, want[i])
		}
	}
}

func TestSlotCallsSerializePerSlotAndInjectSpace(t *testing.T) {
	a, dir, paths := newSlotsFixture(t, intp(2))
	t.Cleanup(func() { _ = a.stopInstance() })
	log := filepath.Join(dir, "stdin.log")
	t.Setenv("EGO_CLI_STDIN_LOG", log)
	slots := OpenSlots(a)
	slots[0].LeaseGranted("L1")
	slots[1].LeaseGranted("L2")
	invokeScript(t, slots[0], "L1", "D-warmup", "console.log('warmup')")
	if body, err := os.ReadFile(log); err != nil {
		t.Fatal(err)
	} else if want := `const aru = Object.freeze({"files":[],"output":"","space":"aru-L1"});`; !contains(string(body), want) {
		t.Fatalf("stdin log missing %q:\n%s", want, body)
	}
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
		must(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("call on another slot did not run while slot 1 was busy")
	}
	same := invoke(slots[0], "L1", "D-same", "console.log('same')")
	if !a.CancelCall("D-hang") {
		t.Fatal("CancelCall missed the busy call")
	}
	must(t, <-hang)
	must(t, <-same)
	// 顺序证据：同槽调用必须在挂起调用结束之后才开始执行。
	body, err := os.ReadFile(log)
	must(t, err)
	var scripts []string
	for _, c := range splitCalls(string(body)) {
		if c != "" {
			scripts = append(scripts, c)
		}
	}
	pos := 0
	for _, w := range []string{"RUN_HANG", "console.log('other')", "console.log('same')"} {
		for pos < len(scripts) && !contains(scripts[pos], w) {
			pos++
		}
		if pos == len(scripts) {
			t.Fatalf("script %q out of order in %q", w, scripts)
		}
		pos++
	}
}

func TestSlotReleaseFinishesOnlyOwnSpaces(t *testing.T) {
	for _, tc := range []struct {
		name      string
		env       map[string]string
		wantErr   string
		wantUser  string
		releaseL2 bool
	}{
		{name: "closes hosted pages then finish removes own space", releaseL2: true},
		{name: "finish without closing pages leaves user space", env: map[string]string{"EGO_SKIP_PAGE_CLOSE": "1"}, wantErr: "still exists", wantUser: "aru-L1"},
		{name: "close failure isolates slot", env: map[string]string{"EGO_CLOSE_FAIL": "1"}, wantErr: "close failed"},
		{name: "finish failure isolates slot", env: map[string]string{"EGO_CLEAN_FAIL": "1"}, wantErr: "finish failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, dir, paths := newSlotsFixture(t, intp(2))
			spaces := filepath.Join(dir, "spaces")
			t.Setenv("EGO_FAKE_SPACES", spaces)
			for k, v := range tc.env {
				t.Setenv(k, v)
			}
			seedUnrelatedUserSpace(t, spaces)
			slots := OpenSlots(a)
			slots[0].LeaseGranted("L1")
			slots[1].LeaseGranted("L2")
			invokeScript(t, slots[0], "L1", "D-r1", "console.log('run')")
			invokeScript(t, slots[1], "L2", "D-r2", "console.log('run')")
			pid := fakeInstancePID(t, dir)
			err := slots[0].CleanupSession("L1", "browser:ego:work#1")
			got := readSpacesJSON(t, spaces)
			if tc.wantErr != "" {
				if err == nil || !proto.Is(err, proto.TOOL_UNAVAILABLE) || !contains(err.Error(), tc.wantErr) {
					t.Fatalf("cleanup error=%v, want TOOL_UNAVAILABLE containing %q", err, tc.wantErr)
				}
				if a.current == nil {
					t.Fatal("failed cleanup discarded the shared instance")
				}
				if spaceByName(got, "aru-L1") == nil || spaceByName(got, "aru-L2") == nil || spaceByName(got, "") == nil {
					t.Fatalf("failed cleanup spaces=%v, want aru-L1, aru-L2, and empty-name user space", got)
				}
				if tc.wantUser != "" {
					left := spaceByName(got, tc.wantUser)
					if left == nil || left["ownership"] != "user" {
						t.Fatalf("contrast C leftover=%v, want ownership=user", left)
					}
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if spaceByName(got, "aru-L1") != nil || spaceByName(got, "aru-L2") == nil || spaceByName(got, "") == nil {
				t.Fatalf("spaces after slot#1 release=%v", got)
			}
			stdin := readTestFile(t, paths.cliStdin)
			if !contains(stdin, "listTaskSpaces()") || !contains(stdin, "space.pages()") || !contains(stdin, "p.close()") || !contains(stdin, "space.finish({ keep: [] })") || !contains(stdin, "aru-L1") || contains(stdin, "aru-L2") {
				t.Fatalf("cleanup script stdin=%q", stdin)
			}
			if !processAlive(pid) {
				t.Fatal("slot#1 release stopped the shared instance")
			}
			if !tc.releaseL2 {
				return
			}
			if err := slots[1].CleanupSession("L2", "browser:ego:work#2"); err != nil {
				t.Fatal(err)
			}
			waitForProcessExit(t, pid)
			if a.current != nil {
				t.Fatal("final release left the instance registered")
			}
			got = readSpacesJSON(t, spaces)
			if spaceByName(got, "aru-L2") != nil || spaceByName(got, "") == nil {
				t.Fatalf("spaces after both releases=%v, want only empty-name user space", got)
			}
		})
	}
}

func TestSlotTimeoutThenInstanceExitNotifiesHolders(t *testing.T) {
	a, dir, paths := newSlotsFixture(t, intp(2))
	t.Cleanup(func() { _ = a.stopInstance() })
	lost := make(chan string, 4)
	a.cfg.OnLost = func(resource, leaseID string) { lost <- resource + ":" + leaseID }
	slots := OpenSlots(a)
	slots[0].LeaseGranted("L1")
	slots[1].LeaseGranted("L2")
	params, _ := json.Marshal(Params{Script: "RUN_HANG"})
	internal, _ := json.Marshal(Internal{Params: params, LeaseID: "L1", DispatchID: "D-timeout"})
	type callOutcome struct {
		body []byte
		err  error
	}
	expired := make(chan struct{})
	ctx := deadlineSignalContext{Context: context.Background(), expired: expired}
	done := make(chan callOutcome, 1)
	go func() {
		body, err := slots[0].InvokeContext(ctx, "run_script", internal)
		done <- callOutcome{body: body, err: err}
	}()
	t.Cleanup(func() {
		if ctx.Err() == nil {
			close(expired)
			<-done
		}
	})
	waitForFileContent(t, paths.cliStdin, "RUN_HANG")
	close(expired)
	completed := <-done
	must(t, completed.err)
	var result Result
	if err := json.Unmarshal(completed.body, &result); err != nil || !result.Timeout {
		t.Fatalf("timeout result=%+v err=%v", result, err)
	}
	pid := fakeInstancePID(t, dir)
	if !processAlive(pid) {
		t.Fatal("timeout stopped the shared instance")
	}
	// 超时只终止本次客户端：另一槽照常成功。
	invokeScript(t, slots[1], "L2", "D-after", "console.log('still-ok')")
	// 实例意外退出：所有持有槽的租约都按各自槽资源收到丢失通知。
	must(t, syscall.Kill(pid, syscall.SIGKILL))
	seen := make(map[string]bool, 2)
	for i := 0; i < 2; i++ {
		select {
		case msg := <-lost:
			seen[msg] = true
		case <-time.After(5 * time.Second):
			t.Fatalf("missing lost notifications, got %v", seen)
		}
	}
	if !seen["browser:ego:work#1:L1"] || !seen["browser:ego:work#2:L2"] {
		t.Fatalf("lost notifications=%v", seen)
	}
}

func newSlotsFixture(t *testing.T, slots *int) (*Adapter, string, fixturePaths) {
	t.Helper()
	base, dir, paths := newFixtureAdapter(t, "")
	a, err := New(Config{DataDir: dir, Profile: Profile{Name: "work", App: base.cfg.Profile.App, CLI: base.cfg.Profile.CLI, Slots: slots}})
	must(t, err)
	t.Cleanup(func() { _ = a.Close() })
	return a, dir, paths
}

func fakeInstancePID(t *testing.T, dir string) int {
	t.Helper()
	pid, err := readEgoPID(filepath.Join(dir, ProfilesDir, "work", "fake.pid"))
	must(t, err)
	return pid
}

func processAlive(pid int) bool { return syscall.Kill(pid, 0) == nil }

func testdataJSON(t *testing.T, name string, dest any) {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name))
	must(t, err)
	must(t, json.Unmarshal(b, dest))
}

func seedUnrelatedUserSpace(t *testing.T, path string) {
	t.Helper()
	var recorded []map[string]any
	testdataJSON(t, "list_task_spaces_recorded.json", &recorded)
	var user map[string]any
	for _, row := range recorded {
		name, _ := row["name"].(string)
		if name == "" {
			user = row
			break
		}
	}
	if user == nil {
		t.Fatal("recorded listTaskSpaces fixture missing empty-name user space")
	}
	b, err := json.Marshal([]map[string]any{user})
	must(t, err)
	must(t, os.WriteFile(path, append(b, '\n'), 0o600))
}

func readSpacesJSON(t *testing.T, path string) []map[string]any {
	t.Helper()
	var spaces []map[string]any
	must(t, json.Unmarshal([]byte(readTestFile(t, path)), &spaces))
	return spaces
}

func spaceByName(spaces []map[string]any, name string) map[string]any {
	for _, s := range spaces {
		if s["name"] == name {
			return s
		}
	}
	return nil
}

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
