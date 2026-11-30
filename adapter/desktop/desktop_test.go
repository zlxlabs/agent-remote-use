package desktop

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	desktopdecl "github.com/zlxlabs/agent-remote-use/adapter/desktop/decl"
	"github.com/zlxlabs/agent-remote-use/internal/testfake"
	"github.com/zlxlabs/agent-remote-use/proto"
)

func TestMain(m *testing.M) {
	testfake.ExecHelper()
	os.Exit(m.Run())
}

func TestDeclaredInputSchemasMatchToolSpecs(t *testing.T) {
	declared := make(map[string]proto.ActionDecl, len(desktopdecl.Declaration.Actions))
	for _, action := range desktopdecl.Declaration.Actions {
		if _, duplicate := declared[action.Name]; duplicate {
			t.Fatalf("duplicate declaration %s", action.Name)
		}
		declared[action.Name] = action
	}
	if len(declared) != len(tools) {
		t.Fatalf("declared actions=%v tools=%v", declared, tools)
	}
	for name, spec := range tools {
		action, ok := declared[name]
		if !ok {
			t.Fatalf("tool %s missing declaration", name)
		}
		schema := action.InputSchema
		if schema["type"] != "object" || schema["additionalProperties"] != false {
			t.Fatalf("%s schema=%v", name, schema)
		}
		properties, ok := schema["properties"].(map[string]any)
		if !ok || len(properties) != len(spec.flags)+len(spec.positionals) {
			t.Fatalf("%s properties=%v spec=%+v", name, properties, spec)
		}
		for _, flag := range spec.flags {
			want := "string"
			if spec.boolFlags[flag] {
				want = "boolean"
			}
			property, ok := properties[flag].(map[string]any)
			if !ok || property["type"] != want {
				t.Errorf("%s.%s schema=%v want type=%s", name, flag, properties[flag], want)
			}
		}
		for _, positional := range spec.positionals {
			property, ok := properties[positional].(map[string]any)
			if !ok || property["type"] != "string" {
				t.Errorf("%s.%s schema=%v want string", name, positional, properties[positional])
			}
		}
		required, _ := schema["required"].([]string)
		if !slices.Equal(required, spec.positionals) {
			t.Errorf("%s required=%v want positionals=%v", name, required, spec.positionals)
		}
	}
}

func TestBinaryName(t *testing.T) {
	if BinaryName("windows") != "agent-desktop-win32-x64.exe" {
		t.Fatalf("windows name=%s", BinaryName("windows"))
	}
	if BinaryName("darwin") != "agent-desktop" {
		t.Fatalf("darwin name=%s", BinaryName("darwin"))
	}
	if strings.Contains(BinaryName("windows"), ".cmd") || strings.Contains(BinaryName("darwin"), ".cmd") {
		t.Fatal("must not use .cmd")
	}
}

func TestRejectSessionFromAgent(t *testing.T) {
	_, err := BindSession([]byte(`{"session":"stolen","value":"x"}`), "l_1")
	if !proto.Is(err, proto.BAD_REQUEST) {
		t.Fatalf("err=%v", err)
	}
	_, err = BindSession([]byte(`{"--session":"stolen"}`), "l_1")
	if !proto.Is(err, proto.BAD_REQUEST) {
		t.Fatalf("err=%v", err)
	}
	_, err = BuildArgv("set-value", []byte(`{"session":"stolen","value":"x"}`), "l_1", "")
	if !proto.Is(err, proto.BAD_REQUEST) {
		t.Fatalf("err=%v", err)
	}
}

func TestRejectForbiddenAndUnknown(t *testing.T) {
	cases := []string{
		`{"trace":"1"}`,
		`{"debug":true}`,
		`{"screenshot":"/tmp/x"}`,
		`{"path":"/tmp/x"}`,
		`{"not-a-flag":"1"}`,
	}
	for _, c := range cases {
		_, err := BuildArgv("set-value", []byte(c), "l_1", t.TempDir())
		if !proto.Is(err, proto.BAD_REQUEST) {
			t.Fatalf("params=%s err=%v", c, err)
		}
	}
	_, err := BuildArgv("batch", []byte(`{}`), "l_1", "")
	if !proto.Is(err, proto.BAD_REQUEST) {
		t.Fatalf("batch err=%v", err)
	}
}

func TestSnapshotDefaultMaxDepth(t *testing.T) {
	argv, err := BuildArgv("snapshot", []byte(`{"window-id":"w1"}`), "l_1", "")
	if err != nil {
		t.Fatal(err)
	}
	if !containsPair(argv, "--max-depth", "25") {
		t.Fatalf("argv=%v", argv)
	}
	argv, err = BuildArgv("snapshot", []byte(`{"window-id":"w1","max-depth":40}`), "l_1", "")
	if err != nil {
		t.Fatal(err)
	}
	if !containsPair(argv, "--max-depth", "40") {
		t.Fatalf("argv=%v", argv)
	}
}

func TestSpecialCharArgvBytes(t *testing.T) {
	val := "a&b\"c中文"
	params, err := json.Marshal(map[string]string{"ref": "@snapshot:e1", "value": val})
	if err != nil {
		t.Fatal(err)
	}
	bound, err := BindSession(params, "l_lease")
	if err != nil {
		t.Fatal(err)
	}
	session, rest, err := TakeSession(bound)
	if err != nil {
		t.Fatal(err)
	}
	if session != "l_lease" {
		t.Fatalf("session=%s", session)
	}
	argv, err := BuildArgv("set-value", rest, session, "")
	if err != nil {
		t.Fatal(err)
	}
	if !containsStr(argv, val) || !containsStr(argv, "--") || !containsStr(argv, "@snapshot:e1") {
		t.Fatalf("positionals missing from argv=%v", argv)
	}
	if pair(argv, "--session") != "l_lease" {
		t.Fatalf("session argv=%v", argv)
	}
}

func TestWriteToolArgvMatchesAgentDesktopHelp(t *testing.T) {
	cases := []struct {
		tool, params string
		args         []string
	}{
		{"click", `{"headed":true,"ref":"@s42:e1"}`, []string{"click", "--headed", "--", "@s42:e1"}},
		{"type", `{"headed":true,"ref":"@s42:e2","text":"--screenshot=x.html"}`, []string{"type", "--headed", "--", "@s42:e2", "--screenshot=x.html"}},
		{"set-value", `{"ref":"@s42:e3","value":"a&b\"c中文"}`, []string{"set-value", "--", "@s42:e3", "a&b\"c中文"}},
		{"clear", `{"ref":"@s42:e4"}`, []string{"clear", "--", "@s42:e4"}},
		{"get", `{"property":"value","ref":"@s42:e5"}`, []string{"get", "--property", "value", "--", "@s42:e5"}},
		{"press", `{"app":"Editor","headed":true,"keys":"ctrl+shift+p","window-id":"w-7"}`, []string{"press", "--app", "Editor", "--window-id", "w-7", "--headed", "--", "ctrl+shift+p"}},
	}
	for _, goos := range []string{"linux", "windows", "darwin"} {
		for _, tc := range cases {
			t.Run(goos+"/"+tc.tool, func(t *testing.T) {
				var got []string
				a := New(Config{})
				a.goos, a.lookBin = func() string { return goos }, func() (string, error) { return "agent-desktop", nil }
				a.execer = func(_ string, argv []string) ([]byte, error) {
					got = append([]string(nil), argv...)
					return []byte(`{"ok":true}`), nil
				}
				bound, err := BindSession([]byte(tc.params), "lease-1")
				if err != nil {
					t.Fatal(err)
				}
				if _, err := a.Invoke(tc.tool, bound); err != nil {
					t.Fatal(err)
				}
				want := append([]string(nil), tc.args...)
				if goos != "darwin" {
					i := slices.Index(want, "--")
					want = slices.Insert(want, i, "--session", "lease-1")
				}
				if !reflect.DeepEqual(got, want) {
					t.Fatalf("argv=%#v, want %#v", got, want)
				}
			})
		}
	}
}

func TestWriteArgvRejectsMissingOrUnsupportedParams(t *testing.T) {
	missing := map[string]string{"click": `{}`, "type": `{"ref":"@s:e1"}`, "set-value": `{"ref":"@s:e1"}`, "clear": `{}`, "get": `{}`, "press": `{}`}
	for tool, params := range missing {
		a := New(Config{})
		a.lookBin = func() (string, error) { return "agent-desktop", nil }
		called := false
		a.execer = func(string, []string) ([]byte, error) { called = true; return nil, nil }
		bound, err := BindSession([]byte(params), "lease-1")
		if err != nil {
			t.Fatal(err)
		}
		_, err = a.Invoke(tool, bound)
		if !proto.Is(err, proto.BAD_REQUEST) || called {
			t.Fatalf("tool=%s err=%v upstream=%t", tool, err, called)
		}
	}
	for _, tool := range []string{"click", "type", "set-value", "clear", "get"} {
		for _, key := range []string{"app", "window-id"} {
			if _, err := BuildArgv(tool, []byte(`{"`+key+`":"x"}`), "lease-1", ""); !proto.Is(err, proto.BAD_REQUEST) {
				t.Fatalf("tool=%s key=%s err=%v", tool, key, err)
			}
		}
	}
}

func TestInvokeFakeArgvAndOffscreen(t *testing.T) {
	bin := buildFake(t)
	a := New(Config{Bin: bin, DataDir: t.TempDir()})
	val := "a&b\"c中文"
	params, err := json.Marshal(map[string]string{"ref": "@snapshot:e1", "value": val})
	if err != nil {
		t.Fatal(err)
	}
	bound, err := BindSession(params, "l_lease")
	if err != nil {
		t.Fatal(err)
	}
	out, err := a.Invoke("set-value", bound)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(out, []byte(`"ok":true`)) {
		t.Fatalf("out=%s", out)
	}
	got := readArgv(t, filepath.Join(filepath.Dir(bin), "argv.bin"))
	if !containsStr(got, val) {
		t.Fatalf("argv=%q", got)
	}
	if !containsPair(got, "--session", "l_lease") {
		t.Fatalf("session missing %q", got)
	}

	typeBound, err := BindSession([]byte(`{"ref":"@snapshot:e2","text":"--screenshot=x.html"}`), "l_lease")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.Invoke("type", typeBound); err != nil {
		t.Fatalf("text beginning with option syntax was rejected upstream: %v", err)
	}
	typeArgv := readArgv(t, filepath.Join(filepath.Dir(bin), "argv.bin"))
	if len(typeArgv) == 0 || !containsPair(typeArgv, "--", "@snapshot:e2") || typeArgv[len(typeArgv)-1] != "--screenshot=x.html" {
		t.Fatalf("text was not preserved as a positional after --: argv=%q", typeArgv)
	}

	t.Setenv("ARU_FAKE_MODE", "offscreen")
	clickBound, err := BindSession([]byte(`{"ref":"@snapshot:e1"}`), "l_lease")
	if err != nil {
		t.Fatal(err)
	}
	out, err = a.Invoke("click", clickBound)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(out, []byte("offscreen")) {
		t.Fatalf("offscreen not passed through: %s", out)
	}
}

func TestFakeRejectsUndeclaredOption(t *testing.T) {
	bin := buildFake(t)
	cmd := exec.Command(bin, "click", "--ref", "@snapshot:e1")
	if err := cmd.Run(); err == nil {
		t.Fatal("fake agent-desktop accepted undeclared --ref option")
	} else if exitErr, ok := err.(*exec.ExitError); !ok || exitErr.ExitCode() != 1 {
		t.Fatalf("fake agent-desktop error = %v, want exit 1", err)
	}
}

func TestParseWindows(t *testing.T) {
	cases := []struct {
		name    string
		output  []byte
		wantIDs []string
		wantErr string
	}{
		{
			name:    "agent-desktop 1.0.2 data payload",
			output:  []byte(`{"command":"list-windows","data":[{"id":"window-1","title":"Synthetic title","app_name":"Synthetic app","pid":1,"bounds":{},"is_focused":false,"visible":true,"accessible":true,"process_instance":"synthetic-process"}],"ok":true,"version":"1.0.2"}`),
			wantIDs: []string{"window-1"},
		},
		{name: "missing data", output: []byte(`{"command":"list-windows","ok":true}`), wantErr: `no "data" field`},
		{name: "data not array", output: []byte(`{"data":{"id":"window-1"}}`), wantErr: `"data" is not an array`},
		{name: "entry not object", output: []byte(`{"data":[42]}`), wantErr: "window entry is not an object"},
		{name: "entry missing id", output: []byte(`{"data":[{"title":"Synthetic title"}]}`), wantErr: "window entry has no id"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			windows, err := parseWindows(tc.output)
			if tc.wantErr != "" {
				if err == nil || err.Error() != tc.wantErr {
					t.Fatalf("error = %v, want %q", err, tc.wantErr)
				}
				return
			}
			ids := make([]string, len(windows))
			for i, window := range windows {
				ids[i] = window.ID
			}
			if err != nil || !reflect.DeepEqual(ids, tc.wantIDs) {
				t.Fatalf("window IDs = %v, error = %v; want %v", ids, err, tc.wantIDs)
			}
		})
	}
}

func TestInvokeSessionArgvByPlatform(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "Agent Tools", "agent-desktop")
	if err := os.MkdirAll(filepath.Dir(bin), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bin, []byte("synthetic executable"), 0o755); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name    string
		goos    string
		wantArg []string
	}{
		{name: "darwin", goos: "darwin", wantArg: []string{"list-windows"}},
		{name: "windows", goos: "windows", wantArg: []string{"list-windows", "--session", "lease-1"}},
		{name: "linux", goos: "linux", wantArg: []string{"list-windows", "--session", "lease-1"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a := New(Config{Bin: bin})
			a.goos = func() string { return tc.goos }
			var gotBin string
			var gotArg []string
			a.execer = func(bin string, args []string) ([]byte, error) {
				gotBin = bin
				gotArg = append([]string(nil), args...)
				return []byte(`{"command":"list-windows","data":[],"ok":true,"version":"1.0.2"}`), nil
			}
			bound, err := BindSession([]byte(`{}`), "lease-1")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := a.Invoke("list-windows", bound); err != nil {
				t.Fatal(err)
			}
			if gotBin != bin || !reflect.DeepEqual(gotArg, tc.wantArg) {
				t.Fatalf("command = (%q, %#v), want (%q, %#v)", gotBin, gotArg, bin, tc.wantArg)
			}
		})
	}
}

func TestRunExecutesBinaryDirectly(t *testing.T) {
	bin := `C:\Program Files\Agent Tools\agent-desktop.exe`
	argv := []string{"list-windows", "--window-id", "window with spaces"}
	cases := []struct {
		name string
		goos string
	}{
		{name: "darwin", goos: "darwin"},
		{name: "windows", goos: "windows"},
		{name: "linux", goos: "linux"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a := New(Config{Bin: bin})
			a.goos = func() string { return tc.goos }
			var gotBin string
			var gotArg []string
			a.execer = func(bin string, args []string) ([]byte, error) {
				gotBin = bin
				gotArg = append([]string(nil), args...)
				return nil, nil
			}
			if _, err := a.run(bin, argv); err != nil {
				t.Fatal(err)
			}
			if gotBin != bin || !reflect.DeepEqual(gotArg, argv) {
				t.Fatalf("command = (%q, %#v), want direct binary (%q, %#v)", gotBin, gotArg, bin, argv)
			}
		})
	}
}

func TestPeriodicHealthRunsListWindowsOnly(t *testing.T) {
	bin := buildFake(t)
	a := New(Config{Bin: bin})
	var calls [][]string
	a.execer = func(_ string, argv []string) ([]byte, error) {
		calls = append(calls, append([]string(nil), argv...))
		switch argv[0] {
		case "list-windows":
			return []byte(`{"command":"list-windows","data":[{"id":"window-1"}],"ok":true,"version":"1.0.2"}`), nil
		case "screenshot":
			return []byte(`{"command":"screenshot","data":{"path":"synthetic.png"},"ok":true,"version":"1.0.2"}`), nil
		default:
			t.Fatalf("unexpected periodic health command argv=%v", argv)
			return nil, nil
		}
	}
	if err := a.Health(); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(calls, [][]string{{"list-windows"}}) {
		t.Fatalf("periodic health argv = %v, want [[list-windows]]", calls)
	}
}

func TestDoctorHealthProbesAccessibleWindow(t *testing.T) {
	windowFixture, err := os.ReadFile("testdata/list_windows.json")
	if err != nil {
		t.Fatal(err)
	}
	unsupported, err := os.ReadFile("testdata/window_without_accessibility.json")
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name, probe, note string
		windows           []byte
		denied            bool
	}{
		{"skips inaccessible first window", "synthetic-accessible-window", "", windowFixture, false},
		{"no accessible window", "", "no accessible window to probe", bytes.ReplaceAll(windowFixture, []byte(`"accessible":true`), []byte(`"accessible":false`)), false},
		{"missing accessible field is probeable", "synthetic-missing-field", "", []byte(`{"data":[{"id":"synthetic-missing-field"}]}`), false},
		{"PERM_DENIED remains permission missing", "synthetic-accessible", "", []byte(`{"data":[{"id":"synthetic-accessible","accessible":true}]}`), true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var calls [][]string
			a := &Adapter{
				lookBin: func() (string, error) { return "agent-desktop", nil },
				execer: func(_ string, argv []string) ([]byte, error) {
					calls = append(calls, append([]string(nil), argv...))
					switch argv[0] {
					case "list-windows":
						return tc.windows, nil
					case "screenshot":
						return []byte(`{"ok":true}`), nil
					case "snapshot":
						if tc.denied {
							return []byte(`{"error":{"code":"PERM_DENIED"}}`), errors.New("exit status 1")
						}
						if slices.Contains(argv, tc.probe) {
							return []byte(`{"ok":true}`), nil
						}
						return unsupported, errors.New("exit status 1")
					default:
						t.Fatalf("unexpected probe argv=%v", argv)
						return nil, nil
					}
				},
			}
			note, err := a.DoctorHealth()
			if tc.denied {
				if !proto.Is(err, proto.PERMISSION_MISSING) {
					t.Fatalf("DoctorHealth error = %v, want PERMISSION_MISSING", err)
				}
			} else if err != nil {
				t.Fatalf("DoctorHealth error = %v", err)
			}
			if note != tc.note {
				t.Fatalf("DoctorHealth note = %q, want %q", note, tc.note)
			}
			want := [][]string{{"list-windows"}}
			if tc.probe != "" {
				want = append(want, []string{"screenshot", "--window-id", tc.probe}, []string{"snapshot", "--window-id", tc.probe})
			}
			if !reflect.DeepEqual(calls, want) {
				t.Fatalf("upstream argv = %v, want %v", calls, want)
			}
		})
	}
}

func TestHealthSurfaceReadFailureClassification(t *testing.T) {
	fixture, err := os.ReadFile("testdata/surface_read_retry_safe.json")
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name, output, wantCode, wantMsg string
	}{
		{"ax_error -25211", string(fixture), proto.PERMISSION_MISSING, "docs/deploy.md"},
		{"other surface read with safe retry", `{"error":{"code":"PERM_DENIED","details":{"kind":"surface_read","ax_error":-25204},"disposition":{"retry":"safe"}}}`, proto.TOOL_UNAVAILABLE, "temporary accessibility surface read failure"},
		{"surface read without safe retry", `{"error":{"code":"PERM_DENIED","details":{"kind":"surface_read"}}}`, proto.PERMISSION_MISSING, "PERM_DENIED"},
		{"ordinary permission denial", `{"error":{"code":"PERM_DENIED"}}`, proto.PERMISSION_MISSING, "PERM_DENIED"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			a := &Adapter{
				lookBin: func() (string, error) { return "agent-desktop", nil },
				execer: func(_ string, argv []string) ([]byte, error) {
					calls++
					if !reflect.DeepEqual(argv, []string{"list-windows"}) {
						t.Fatalf("upstream argv = %v, want [list-windows]", argv)
					}
					return []byte(tc.output), errors.New("exit status 1")
				},
			}
			err := a.Health()
			if !proto.Is(err, tc.wantCode) {
				t.Fatalf("Health error = %v, want %s", err, tc.wantCode)
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantMsg) {
				t.Fatalf("Health error = %v, want substring %q", err, tc.wantMsg)
			}
			if calls != 1 {
				t.Fatalf("health probe calls = %d, want 1", calls)
			}
		})
	}
}

func TestHealthFailureClassification(t *testing.T) {
	cases := []struct{ code, wantCode string }{
		{"PERM_DENIED", proto.PERMISSION_MISSING},
		{"TIMEOUT", proto.TOOL_UNAVAILABLE},
		{"ACTION_FAILED", proto.PERMISSION_MISSING},
	}
	for _, tc := range cases {
		t.Run(tc.code, func(t *testing.T) {
			a := &Adapter{
				lookBin: func() (string, error) { return "agent-desktop", nil },
				execer: func(string, []string) ([]byte, error) {
					return []byte(`{"ok":false,"error":{"code":"` + tc.code + `","message":"probe failed"}}`), errors.New("exit status 1")
				},
			}
			if err := a.Health(); !proto.Is(err, tc.wantCode) {
				t.Fatalf("Health error = %v, want %s", err, tc.wantCode)
			}
		})
	}
}

func TestHealthPermissionMissing(t *testing.T) {
	bin := buildFake(t)
	t.Setenv("ARU_FAKE_MODE", "perm")
	out, err := exec.Command(bin, "list-windows").Output()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 1 {
		t.Fatalf("permission replay exit = %v, want exit status 1", err)
	}
	// 真实响应的 error 是对象；旧字符串替身即使被兼容逻辑识别也必须失败。
	var got struct {
		Error map[string]json.RawMessage `json:"error"`
	}
	if err := json.Unmarshal(out, &got); err != nil || string(got.Error["code"]) != `"PERM_DENIED"` {
		t.Fatalf("permission replay stdout = %q, want nested error.code PERM_DENIED (decode error: %v)", out, err)
	}
	err = New(Config{Bin: bin}).Health()
	if !proto.Is(err, proto.PERMISSION_MISSING) || !strings.Contains(err.Error(), "PERM_DENIED") {
		t.Fatalf("Health error = %v, want PERMISSION_MISSING with the upstream error", err)
	}
}

func TestHealthEmptyListNeedsInteractiveSession(t *testing.T) {
	bin := buildFake(t)
	t.Setenv("ARU_FAKE_MODE", "empty")

	// 判定源缺失 = 无法确认 = 不可用（Session 0 / SSH 假成功的特征）
	err := New(Config{Bin: bin}).Health()
	if !proto.Is(err, proto.DEVICE_UNAVAILABLE) {
		t.Fatalf("nil probe: err=%v", err)
	}
	// 明确非交互（SSH / 服务会话 / 断开）= 不可用
	err = New(Config{Bin: bin, SessionInteractive: func() (bool, error) { return false, nil }}).Health()
	if !proto.Is(err, proto.DEVICE_UNAVAILABLE) {
		t.Fatalf("detached: err=%v", err)
	}
	// 判定源自身报错 = 无法确认 = 不可用
	err = New(Config{Bin: bin, SessionInteractive: func() (bool, error) { return true, errors.New("probe broke") }}).Health()
	if !proto.Is(err, proto.DEVICE_UNAVAILABLE) {
		t.Fatalf("probe error: err=%v", err)
	}
	if !strings.Contains(err.Error(), "probe broke") {
		t.Fatalf("probe error not carried: %v", err)
	}
	// 确认交互会话下的空列表才是正常空桌面（不误报）
	if err := New(Config{Bin: bin, SessionInteractive: func() (bool, error) { return true, nil }}).Health(); err != nil {
		t.Fatalf("interactive empty desktop should be ok: %v", err)
	}
}

func TestHealthUnexpectedOutputFails(t *testing.T) {
	bin := buildFake(t)
	cases := map[string]string{
		"garbage":   "not a JSON object",
		"nowindows": `no "data" field`,
		"no-id":     "window entry has no id",
	}
	for mode, want := range cases {
		t.Setenv("ARU_FAKE_MODE", mode)
		// 即便确认交互会话，非预期输出也不得报健康
		a := New(Config{Bin: bin, SessionInteractive: func() (bool, error) { return true, nil }})
		err := a.Health()
		if !proto.Is(err, proto.PERMISSION_MISSING) {
			t.Fatalf("mode=%s err=%v", mode, err)
		}
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("mode=%s want %q in %v", mode, want, err)
		}
	}
}

func TestRunErrorKeepsUpstreamOutput(t *testing.T) {
	bin := buildFake(t)
	t.Setenv("ARU_FAKE_MODE", "fail")
	a := New(Config{Bin: bin, DataDir: t.TempDir()})
	bound, err := BindSession([]byte(`{}`), "l_1")
	if err != nil {
		t.Fatal(err)
	}
	_, err = a.Invoke("list-windows", bound)
	if !proto.Is(err, proto.INTERNAL) {
		t.Fatalf("err=%v", err)
	}
	msg := err.Error()
	if !strings.Contains(msg, "upstream backend crashed on startup") || !strings.Contains(msg, "exit status 3") {
		t.Fatalf("upstream output lost: %v", msg)
	}
}

func TestResultHolds350KB(t *testing.T) {
	bin := buildFake(t)
	t.Setenv("ARU_FAKE_MODE", "big")
	a := New(Config{Bin: bin})
	bound, err := BindSession([]byte(`{}`), "l_1")
	if err != nil {
		t.Fatal(err)
	}
	out, err := a.Invoke("list-windows", bound)
	if err != nil {
		t.Fatal(err)
	}
	if len(out) < 350*1024 {
		t.Fatalf("len=%d", len(out))
	}
}

func TestScreenshotRejectsAgentPath(t *testing.T) {
	_, err := BuildArgv("screenshot", []byte(`{"window-id":"1","path":"/tmp/x.png"}`), "l_1", t.TempDir())
	if !proto.Is(err, proto.BAD_REQUEST) {
		t.Fatalf("err=%v", err)
	}
}

func TestResolveBinResolvesSymlink(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "real", "agent-desktop")
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(target, []byte("synthetic executable"), 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "agent-desktop-link")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	want, err := filepath.Abs(target)
	if err != nil {
		t.Fatal(err)
	}
	got, err := New(Config{Bin: link}).ResolveBin()
	if err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Fatalf("resolved path = %q, want real target %q", got, want)
	}
}

func TestResolveMissingBinToolUnavailable(t *testing.T) {
	a := New(Config{Bin: filepath.Join(t.TempDir(), "missing-agent-desktop")})
	_, err := a.ResolveBin()
	if !proto.Is(err, proto.TOOL_UNAVAILABLE) {
		t.Fatalf("err=%v", err)
	}
	err = a.Health()
	if !proto.Is(err, proto.TOOL_UNAVAILABLE) {
		t.Fatalf("health err=%v", err)
	}
}

func TestScreenshotPathInLeaseDir(t *testing.T) {
	data := t.TempDir()
	lease := "l_lease"
	bin := buildFake(t)
	a := New(Config{Bin: bin, DataDir: data})
	bound, err := BindSession([]byte(`{"window-id":"1"}`), lease)
	if err != nil {
		t.Fatal(err)
	}
	leasedir := filepath.Join(data, "leases", lease)
	var first string
	for i := 0; i < 2; i++ {
		if _, err := a.Invoke("screenshot", bound); err != nil {
			t.Fatal(err)
		}
		got := readArgv(t, filepath.Join(filepath.Dir(bin), "argv.bin"))
		if len(got) < 4 || got[0] != "screenshot" || !containsPair(got, "--window-id", "1") {
			t.Fatalf("call %d: unexpected screenshot argv %q", i+1, got)
		}
		out := got[len(got)-1]
		if filepath.Dir(out) != leasedir || filepath.Ext(out) != ".png" {
			t.Fatalf("call %d: argv=%q, want final PNG path in %q", i+1, got, leasedir)
		}
		if out == first {
			t.Fatalf("same-lease screenshots share output path %q", out)
		}
		first = out
	}
	st, err := os.Stat(leasedir)
	if err != nil || !st.IsDir() {
		t.Fatalf("lease dir missing: %v", err)
	}
}

func buildFake(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	bin := filepath.Join(dir, "agent-desktop")
	if err := testfake.WriteCommand(bin, testfake.KindDesktop); err != nil {
		t.Fatalf("write fake agent-desktop: %v", err)
	}
	return bin
}

func readArgv(t *testing.T, path string) []string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for len(b) >= 4 {
		n := binary.BigEndian.Uint32(b[:4])
		b = b[4:]
		if uint32(len(b)) < n {
			t.Fatalf("truncated argv")
		}
		out = append(out, string(b[:n]))
		b = b[n:]
	}
	return out
}

func containsPair(argv []string, k, v string) bool {
	for i := 0; i+1 < len(argv); i++ {
		if argv[i] == k && argv[i+1] == v {
			return true
		}
	}
	return false
}

func containsStr(argv []string, v string) bool {
	for _, a := range argv {
		if a == v {
			return true
		}
	}
	return false
}

func pair(argv []string, k string) string {
	for i := 0; i+1 < len(argv); i++ {
		if argv[i] == k {
			return argv[i+1]
		}
	}
	return ""
}
