package agentdevice

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/zlxlabs/agent-remote-use/adapter/agentdevice/agentdevicefake"
	"github.com/zlxlabs/agent-remote-use/adapter/agentdevice/decl"
	"github.com/zlxlabs/agent-remote-use/proto"
)

const (
	androidEmuTestdata   = "testdata/0.21.37-android/emu"
	androidPhoneTestdata = "testdata/0.21.37-android/phone"
	fakeSerial           = "SERIALTEST0001"
	// phoneFillSelector 是真机 09-fill-no-test-ime argv.json 里的 selector
	// 字面量（含反斜杠转义引号，与 stdout/契约里的无反斜杠写法不同；假 CLI
	// 按 argv.json 比对）。
	phoneFillSelector = `id=\"android:id/input\" editable=true`
)

func startAndroid(t *testing.T, resource, recordings, serial string, allowed []string, steps []fakeStep) *Adapter {
	t.Helper()
	dir := t.TempDir()
	lk := agentdevicefake.Start(t, agentdevicefake.Opts{
		Dir:        dir,
		Recordings: recordings,
		Serial:     serial,
		StateDir:   filepath.Join(dir, "state"),
		Steps:      steps,
	})
	host, err := New(Config{
		Bin: lk.Bin, StateDir: lk.StateDir, ClaimsDir: lk.ClaimsDir,
		Targets: []Target{{
			Resource: resource, Platform: platformAndroid,
			Serial: serial, AllowedApps: allowed,
		}},
	}, lk.Dir)
	if err != nil {
		t.Fatal(err)
	}
	return host.Bind(resource)
}

func TestAndroidInvokeUsesSerialNotUdid(t *testing.T) {
	a := startAndroid(t, decl.ResourceAndroidEmu, androidEmuTestdata, fakeSerial, nil, []fakeStep{
		{Dir: "01-open-settings", Map: map[string]string{"aru-probe-1": leaseSess}},
	})
	if _, err := a.Invoke("open", bindParams(t, a, map[string]any{"bundle_id": "com.android.settings"})); err != nil {
		t.Fatalf("Invoke: %v", err)
	}
	caps := readCapture(t, a)
	if len(caps) != 1 {
		t.Fatalf("invocations=%d want 1", len(caps))
	}
	got := caps[0].Argv
	want := []string{"open", "com.android.settings",
		"--session", leaseSess, "--serial", fakeSerial, "--platform", "android",
		"--json", "--daemon-transport", "socket", "--state-dir", a.cfg.StateDir,
		"--timeout", androidOpenTimeout}
	if !slices.Equal(got, want) {
		t.Fatalf("argv=%q want %q", got, want)
	}
	if slices.Contains(got, "--udid") {
		t.Fatalf("android argv must not contain --udid: %q", got)
	}
}

func TestAndroidCallerDeviceParamsRejected(t *testing.T) {
	calls := 0
	a := newStub(func(string, []string, []string) ([]byte, error) {
		calls++
		return nil, nil
	})
	a.resource = decl.ResourceAndroidEmu
	a.cfg.Targets = []Target{{Resource: decl.ResourceAndroidEmu, Platform: platformAndroid, Serial: fakeSerial}}
	for _, p := range []map[string]any{
		{"bundle_id": "com.android.settings", "serial": "evil"},
		{"bundle_id": "com.android.settings", "udid": "evil"},
		{"bundle_id": "com.android.settings", "platform": "ios"},
	} {
		if _, err := BindSession(mustJSON(t, p), leaseID); !proto.Is(err, proto.BAD_REQUEST) {
			t.Fatalf("BindSession(%v) err=%v want BAD_REQUEST", p, err)
		}
	}
	if calls != 0 {
		t.Fatalf("fake CLI invoked %d times, want 0", calls)
	}
}

func TestAndroidPhoneOpenWhitelist(t *testing.T) {
	t.Run("outside whitelist is zero-call BAD_REQUEST", func(t *testing.T) {
		calls := 0
		a := newStub(func(string, []string, []string) ([]byte, error) {
			calls++
			return nil, nil
		})
		a.resource = decl.ResourceAndroidPhone
		a.cfg.Targets = []Target{{
			Resource: decl.ResourceAndroidPhone, Platform: platformAndroid,
			Serial: fakeSerial, AllowedApps: []string{"com.android.settings"},
		}}
		_, err := a.Invoke("open", bindParams(t, a, map[string]any{"bundle_id": "com.android.vending"}))
		if !proto.Is(err, proto.BAD_REQUEST) {
			t.Fatalf("err=%v want BAD_REQUEST", err)
		}
		if !strings.Contains(err.Error(), "allowed_apps") {
			t.Fatalf("err=%v want allowed_apps", err)
		}
		if calls != 0 {
			t.Fatalf("fake CLI invoked %d times, want 0", calls)
		}
	})
	t.Run("inside whitelist succeeds", func(t *testing.T) {
		a := startAndroid(t, decl.ResourceAndroidPhone, androidPhoneTestdata, fakeSerial,
			[]string{"com.android.settings"}, []fakeStep{
				{Dir: "01-open-settings", Map: map[string]string{"aru-probe-1": leaseSess}},
			})
		if _, err := a.Invoke("open", bindParams(t, a, map[string]any{"bundle_id": "com.android.settings"})); err != nil {
			t.Fatalf("Invoke: %v", err)
		}
		if n := len(readCapture(t, a)); n != 1 {
			t.Fatalf("invocations=%d want 1", n)
		}
	})
	t.Run("star allows any valid package", func(t *testing.T) {
		const pkg = "com.android.vending"
		var got []string
		a := newStub(func(_ string, argv []string, _ []string) ([]byte, error) {
			got = append([]string(nil), argv...)
			return []byte(`{"success":true}`), nil
		})
		a.resource = decl.ResourceAndroidPhone
		a.cfg.Targets = []Target{{
			Resource: decl.ResourceAndroidPhone, Platform: platformAndroid,
			Serial: fakeSerial, AllowedApps: []string{"*"},
		}}
		if _, err := a.Invoke("open", bindParams(t, a, map[string]any{"bundle_id": pkg})); err != nil {
			t.Fatalf("Invoke: %v", err)
		}
		if !slices.Contains(got, pkg) {
			t.Fatalf("argv=%q want package %q", got, pkg)
		}
	})
	t.Run("star rejects invalid package with zero calls", func(t *testing.T) {
		calls := 0
		a := newStub(func(string, []string, []string) ([]byte, error) {
			calls++
			return nil, nil
		})
		a.resource = decl.ResourceAndroidPhone
		a.cfg.Targets = []Target{{
			Resource: decl.ResourceAndroidPhone, Platform: platformAndroid,
			Serial: fakeSerial, AllowedApps: []string{"*"},
		}}
		_, err := a.Invoke("open", bindParams(t, a, map[string]any{"bundle_id": "not-a-bundle"}))
		if !proto.Is(err, proto.BAD_REQUEST) {
			t.Fatalf("err=%v want BAD_REQUEST", err)
		}
		if calls != 0 {
			t.Fatalf("fake CLI invoked %d times, want 0", calls)
		}
	})
}

func TestAndroidGetExpiredRefFails(t *testing.T) {
	snap := agentdevicefake.Recording(t, androidEmuTestdata, "08-snapshot-i-search", "stdout")
	expired := agentdevicefake.Recording(t, androidEmuTestdata, "15-get-old-ref", "stdout")
	a := newStub(func(_ string, argv []string, _ []string) ([]byte, error) {
		if argv[0] == "snapshot" {
			return snap, nil
		}
		return expired, nil
	})
	a.resource = decl.ResourceAndroidEmu
	a.cfg.Targets = []Target{{Resource: decl.ResourceAndroidEmu, Platform: platformAndroid, Serial: fakeSerial}}
	if _, err := a.Invoke("snapshot", bindParams(t, a, nil)); err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	_, err := a.Invoke("get", bindParams(t, a, map[string]any{"ref": "@e2"}))
	if !proto.Is(err, proto.BAD_REQUEST) {
		t.Fatalf("err=%v want BAD_REQUEST", err)
	}
	if !strings.Contains(err.Error(), "过期") {
		t.Fatalf("err=%v want 过期", err)
	}
}

func TestAndroidFillNonEditableFails(t *testing.T) {
	snap := agentdevicefake.Recording(t, androidPhoneTestdata, "03-snapshot-i-settings", "stdout")
	fill := agentdevicefake.Recording(t, androidPhoneTestdata, "09b-fill-with-test-ime", "stdout")
	a := newStub(func(_ string, argv []string, _ []string) ([]byte, error) {
		if argv[0] == "snapshot" {
			return snap, nil
		}
		return fill, nil
	})
	a.resource = decl.ResourceAndroidPhone
	a.cfg.Targets = []Target{{
		Resource: decl.ResourceAndroidPhone, Platform: platformAndroid,
		Serial: fakeSerial, AllowedApps: []string{"com.android.settings"},
	}}
	if _, err := a.Invoke("snapshot", bindParams(t, a, nil)); err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	_, err := a.Invoke("fill", bindParams(t, a, map[string]any{"ref": "@e2", "text": "Aru Probe"}))
	if !proto.Is(err, proto.BAD_REQUEST) {
		t.Fatalf("err=%v want BAD_REQUEST", err)
	}
	if !strings.Contains(err.Error(), "输入框") {
		t.Fatalf("err=%v want 输入框", err)
	}
}

func TestAndroidPhoneFillSelectorReplays(t *testing.T) {
	a := startAndroid(t, decl.ResourceAndroidPhone, androidPhoneTestdata, fakeSerial,
		[]string{"com.android.settings"}, []fakeStep{
			{Dir: "09-fill-no-test-ime", Map: map[string]string{"aru-probe-1": leaseSess}},
		})
	_, err := a.Invoke("fill", bindParams(t, a, map[string]any{
		"selector": phoneFillSelector,
		"text":     "Aru Probe",
	}))
	if err != nil {
		t.Fatalf("Invoke: %v", err)
	}
	caps := readCapture(t, a)
	if len(caps) != 1 || caps[0].Argv[0] != "fill" {
		t.Fatalf("capture=%v want single fill", caps)
	}
	if slices.Contains(caps[0].Argv, "--test-ime") {
		t.Fatalf("open/fill must not pass --test-ime: %q", caps[0].Argv)
	}
}

func TestAndroidEmuActionReplays(t *testing.T) {
	cases := []struct {
		name   string
		dir    string
		rec    string
		tool   string
		params map[string]any
	}{
		{"open", "01-open-settings", "aru-probe-1", "open", map[string]any{"bundle_id": "com.android.settings"}},
		{"snapshot", "03-snapshot-i-settings", "aru-probe-1", "snapshot", nil},
		{"is selector", "06b-is-visible-selector", "aru-probe-1", "is", map[string]any{"selector": `label="Search Settings"`}},
		{"type", "10-type-append", "aru-probe-1", "type", map[string]any{"text": " Contract"}},
		{"scroll", "11-scroll-down", "aru-probe-1", "scroll", map[string]any{"direction": "down", "amount": 0.4}},
		{"wait", "12-wait-1500", "aru-probe-1", "wait", map[string]any{"ms": 1500}},
		{"back", "30-back-in-app", "aru-probe-1", "back", nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			a := startAndroid(t, decl.ResourceAndroidEmu, androidEmuTestdata, fakeSerial, nil, []fakeStep{
				{Dir: c.dir, Map: map[string]string{c.rec: leaseSess}},
			})
			if _, err := a.Invoke(c.tool, bindParams(t, a, c.params)); err != nil {
				t.Fatalf("Invoke(%s): %v", c.tool, err)
			}
		})
	}
}

func TestAndroidPhoneActionReplays(t *testing.T) {
	cases := []struct {
		name   string
		dir    string
		rec    string
		tool   string
		params map[string]any
	}{
		{"open", "01-open-settings", "aru-probe-1", "open", map[string]any{"bundle_id": "com.android.settings"}},
		{"snapshot", "03-snapshot-i-settings", "aru-probe-1", "snapshot", nil},
		{"is selector", "06b-is-visible-selector", "aru-probe-1", "is", map[string]any{"selector": `label="搜索系统设置项"`}},
		{"type", "10-type-no-test-ime", "aru-probe-1", "type", map[string]any{"text": " Contract"}},
		{"scroll", "11-scroll-down", "aru-probe-1", "scroll", map[string]any{"direction": "down", "amount": 0.4}},
		{"wait", "12-wait-1500", "aru-probe-1", "wait", map[string]any{"ms": 1500}},
		{"back", "30-back-in-app", "aru-probe-1", "back", nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			a := startAndroid(t, decl.ResourceAndroidPhone, androidPhoneTestdata, fakeSerial,
				[]string{"com.android.settings"}, []fakeStep{
					{Dir: c.dir, Map: map[string]string{c.rec: leaseSess}},
				})
			if _, err := a.Invoke(c.tool, bindParams(t, a, c.params)); err != nil {
				t.Fatalf("Invoke(%s): %v", c.tool, err)
			}
		})
	}
}

func TestAndroidEmuScreenshotReplays(t *testing.T) {
	const token = "<HOME>/.aru-agentdevice-android-probe/artifacts/emu-settings.png"
	a := startAndroid(t, decl.ResourceAndroidEmu, androidEmuTestdata, fakeSerial, nil, []fakeStep{{
		Dir: "04-screenshot-settings", Map: map[string]string{"aru-probe-1": leaseSess},
		Subst: map[string]int{token: 1}, WriteFile: map[string]string{token: "files/emu-settings.png"},
	}})
	if _, err := a.Invoke("screenshot", bindParams(t, a, nil)); err != nil {
		t.Fatalf("Invoke: %v", err)
	}
}

func TestAndroidDeclMatchesPhoneFillWhitelist(t *testing.T) {
	spec := androidPhoneActions["fill"]
	if _, ok := spec.params["selector"]; !ok {
		t.Fatal("android-phone fill must declare selector")
	}
	var found bool
	for _, a := range decl.DeclarationAndroidPhone.Actions {
		if a.Name != "fill" {
			continue
		}
		found = true
		props, _ := a.InputSchema["properties"].(map[string]any)
		if _, ok := props["selector"]; !ok {
			t.Fatal("android-phone fill schema missing selector")
		}
	}
	if !found {
		t.Fatal("android-phone missing fill")
	}
}

func TestAndroidPackageRules(t *testing.T) {
	for _, resource := range []string{decl.ResourceAndroidEmu, decl.ResourceAndroidPhone} {
		t.Run(resource, func(t *testing.T) {
			calls := 0
			guarded := newStub(func(string, []string, []string) ([]byte, error) { calls++; return []byte(`{"success":true}`), nil })
			guarded.resource = resource
			guarded.cfg.Targets = []Target{{Resource: resource, Platform: platformAndroid, Serial: fakeSerial, AllowedApps: []string{"com.example.my_app"}}}
			_, guardErr := guarded.Invoke("open", bindParams(t, guarded, map[string]any{"bundle_id": "com.example.other_app"}))
			if !proto.Is(guardErr, proto.BAD_REQUEST) || calls != 0 {
				t.Errorf("outside allowed_apps err=%v calls=%d", guardErr, calls)
			}
			declaration := decl.DeclarationAndroidEmu
			if resource == decl.ResourceAndroidPhone {
				declaration = decl.DeclarationAndroidPhone
			}
			props := declaration.Actions[0].InputSchema["properties"].(map[string]any)
			pattern := regexp.MustCompile(props["bundle_id"].(map[string]any)["pattern"].(string))
			for _, tc := range []struct {
				name  string
				valid bool
			}{
				{"com.example.my_app", true}, {"com.1abc", false}, {"com.my-app", false}, {"single", false},
			} {
				t.Run(tc.name, func(t *testing.T) {
					if pattern.MatchString(tc.name) != tc.valid {
						t.Errorf("schema rejected/accepted %q incorrectly", tc.name)
					}
					target := Target{Resource: resource, Platform: platformAndroid, Serial: fakeSerial, AllowedApps: []string{tc.name}}
					dir := t.TempDir()
					body := `{"bin":"/opt/agent-device","state_dir":"/var/state","claims_dir":"/var/claims","targets":[{"resource":"` + resource + `","platform":"android","serial":"S","allowed_apps":["` + tc.name + `"]}]}`
					if err := os.WriteFile(filepath.Join(dir, ConfigFile), []byte(body), 0600); err != nil {
						t.Fatal(err)
					}
					_, configErr := LoadConfig(dir)
					if err := configErr; (err == nil) != tc.valid {
						t.Errorf("config err=%v valid=%v", err, tc.valid)
					}
					var argv []string
					a := newStub(func(_ string, args []string, _ []string) ([]byte, error) {
						argv = append([]string(nil), args...)
						return []byte(`{"success":true}`), nil
					})
					a.resource = resource
					a.cfg.Targets = []Target{target}
					_, err := a.Invoke("open", bindParams(t, a, map[string]any{"bundle_id": tc.name}))
					if (err == nil) != tc.valid {
						t.Errorf("open err=%v valid=%v", err, tc.valid)
					}
					if tc.valid && !slices.Contains(argv, tc.name) {
						t.Errorf("argv=%q missing package", argv)
					}
					if !tc.valid && len(argv) != 0 {
						t.Errorf("invalid open dispatched %q", argv)
					}
				})
			}
		})
	}
	for _, tc := range []struct {
		name  string
		valid bool
	}{{"com.example.my-app", true}, {"com.example.my_app", false}} {
		t.Run("ios/"+tc.name, func(t *testing.T) {
			target := Target{Resource: decl.ResourceIOSDevice, Platform: platformIOS, AllowedApps: []string{tc.name}}
			if err := validateAllowedApps(target); (err == nil) != tc.valid {
				t.Errorf("ios allowed_apps err=%v", err)
			}
			a := newStub(func(string, []string, []string) ([]byte, error) { return []byte(`{"success":true}`), nil })
			a.resource = decl.ResourceIOSDevice
			a.cfg.Targets = []Target{target}
			_, err := a.Invoke("open", bindParams(t, a, map[string]any{"bundle_id": tc.name}))
			if (err == nil) != tc.valid {
				t.Errorf("ios open err=%v", err)
			}
		})
	}

}

func TestPinnedGetExpiredRecordedWarnings(t *testing.T) {
	for _, tc := range []struct{ name, resource, recordings, udid, serial, session, ref, pinned string }{
		{"android", decl.ResourceAndroidEmu, pinnedEmuTestdata, "", fakeSerial, "aru-pin-emu-1", "@e2", "@e2~s753111"},
		{"ios", decl.ResourceIOSSim, pinnedIOSTestdata, fakeUdid, "", "aru-pin-ios-1", "@e7", "@e7~s163668"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := startPinned(t, tc.resource, tc.recordings, tc.udid, tc.serial, []fakeStep{
				{Dir: "05-snapshot-sub", Map: pinMap(tc.session, leaseSess)},
				{Dir: "05-snapshot-sub", Map: pinMap(tc.session, leaseSess)},
				{Dir: "09-get-pinned-expired", Map: pinMap(tc.session, leaseSess)},
			})
			if _, err := a.Invoke("snapshot", bindParams(t, a, nil)); err != nil {
				t.Fatal(err)
			}
			out, err := a.Invoke("get", bindParams(t, a, map[string]any{"ref": tc.ref}))
			caps := readCapture(t, a)
			if len(caps) != 3 || !slices.Contains(caps[2].Argv, tc.pinned) {
				t.Fatalf("captures=%v want pinned %s", caps, tc.pinned)
			}
			if !proto.Is(err, proto.BAD_REQUEST) || !strings.Contains(err.Error(), "过期") || len(out) != 0 {
				t.Fatalf("out=%s err=%v want expired error and no output", out, err)
			}
		})
	}
	for _, tc := range []struct {
		warning string
		expired bool
	}{
		{getExpiredWarning, true},
		{"Ref @e123 was minted from snapshot s42 but the session's ref frame is now s987 — re-run snapshot -i.", true},
		{"Ref @e123 was minted from snapshot s42 but the session's ref frame is now s987 — re-run snapshot -i. extra", false},
		{"Unrecognized upstream warning", false},
	} {
		out, err := json.Marshal(map[string]any{"success": true, "data": map[string]any{"warning": tc.warning, "text": "value"}})
		if err != nil {
			t.Fatal(err)
		}
		err = rejectStaleSuccess("get", out)
		if (err != nil) != tc.expired {
			t.Errorf("warning %q: err=%v", tc.warning, err)
		}
	}

}
