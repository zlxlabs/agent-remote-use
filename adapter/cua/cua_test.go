package cua

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	cuadecl "github.com/zlxlabs/agent-remote-use/adapter/cua/decl"
	"github.com/zlxlabs/agent-remote-use/proto"
)

func TestDeclMatchesSpecs(t *testing.T) {
	declared := make(map[string]proto.ActionDecl, len(cuadecl.Declaration.Actions))
	for _, action := range cuadecl.Declaration.Actions {
		if _, duplicate := declared[action.Name]; duplicate {
			t.Fatalf("duplicate declaration %s", action.Name)
		}
		declared[action.Name] = action
	}
	if len(declared) != len(actions) {
		t.Fatalf("declared actions=%d spec actions=%d", len(declared), len(actions))
	}
	for name, spec := range actions {
		action, ok := declared[name]
		if !ok {
			t.Fatalf("action %s missing declaration", name)
		}
		schema := action.InputSchema
		if schema["type"] != "object" || schema["additionalProperties"] != false {
			t.Fatalf("%s schema=%v", name, schema)
		}
		properties, ok := schema["properties"].(map[string]any)
		if !ok || len(properties) != len(spec.params) {
			t.Fatalf("%s properties=%v spec=%v", name, properties, spec.params)
		}
		for param, ps := range spec.params {
			property, ok := properties[param].(map[string]any)
			if !ok || property["type"] != ps.kind {
				t.Errorf("%s.%s schema=%v want type=%s", name, param, properties[param], ps.kind)
			}
			if len(ps.enum) > 0 {
				got, _ := property["enum"].([]string)
				if !slices.Equal(got, ps.enum) {
					t.Errorf("%s.%s enum=%v want %v", name, param, got, ps.enum)
				}
			}
		}
		required, _ := schema["required"].([]string)
		if !slices.Equal(required, spec.required) {
			t.Errorf("%s required=%v want %v", name, required, spec.required)
		}
		if action.Abortable {
			t.Errorf("%s must not be abortable", name)
		}
	}
}

func TestDeclAuditAndFileFields(t *testing.T) {
	byName := make(map[string]proto.ActionDecl)
	for _, action := range cuadecl.Declaration.Actions {
		byName[action.Name] = action
	}
	if action := byName["get_window_state"]; !slices.Equal(action.FileFields.Output, []string{"screenshot_file_path"}) ||
		!slices.Equal(action.AuditHMACFields, []string{"query"}) {
		t.Fatalf("get_window_state file=%v audit=%v", action.FileFields, action.AuditHMACFields)
	}
	if action := byName["type_text"]; !slices.Equal(action.AuditHMACFields, []string{"text"}) {
		t.Fatalf("type_text audit=%v", action.AuditHMACFields)
	}
	if action := byName["set_value"]; !slices.Equal(action.AuditHMACFields, []string{"value"}) {
		t.Fatalf("set_value audit=%v", action.AuditHMACFields)
	}
	for _, name := range []string{"list_apps", "list_windows", "click", "press_key", "hotkey", "scroll"} {
		if action := byName[name]; len(action.FileFields.Output) > 0 || len(action.FileFields.Input) > 0 {
			t.Fatalf("%s must not declare file fields: %v", name, action.FileFields)
		}
	}
}

func TestLoadConfig(t *testing.T) {
	dir := t.TempDir()
	write := func(t *testing.T, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, ConfigFile), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	t.Run("absent means not enabled", func(t *testing.T) {
		cfg, err := LoadConfig(t.TempDir())
		if err != nil || cfg != nil {
			t.Fatalf("cfg=%v err=%v", cfg, err)
		}
	})
	t.Run("ok", func(t *testing.T) {
		write(t, `{"bin":"/opt/cua/cua-driver","socket":"/tmp/cua.sock","version":"0.41.2"}`)
		cfg, err := LoadConfig(dir)
		if err != nil {
			t.Fatal(err)
		}
		if cfg.Bin != "/opt/cua/cua-driver" || cfg.Socket != "/tmp/cua.sock" || cfg.Version != "0.41.2" {
			t.Fatalf("cfg=%+v", cfg)
		}
	})
	t.Run("socket optional", func(t *testing.T) {
		write(t, `{"bin":"/opt/cua/cua-driver","version":"0.41.2"}`)
		cfg, err := LoadConfig(dir)
		if err != nil || cfg.Socket != "" {
			t.Fatalf("cfg=%+v err=%v", cfg, err)
		}
	})
	t.Run("bad json", func(t *testing.T) {
		write(t, `{`)
		if _, err := LoadConfig(dir); !proto.Is(err, proto.BAD_REQUEST) {
			t.Fatalf("err=%v", err)
		}
	})
	t.Run("unknown field", func(t *testing.T) {
		write(t, `{"bin":"/opt/cua/cua-driver","version":"0.41.2","launch_app":true}`)
		if _, err := LoadConfig(dir); !proto.Is(err, proto.BAD_REQUEST) {
			t.Fatalf("err=%v", err)
		}
	})
	t.Run("trailing json", func(t *testing.T) {
		write(t, `{"bin":"/opt/cua/cua-driver","version":"0.41.2"} {}`)
		if _, err := LoadConfig(dir); !proto.Is(err, proto.BAD_REQUEST) {
			t.Fatalf("err=%v", err)
		}
	})
	t.Run("relative bin", func(t *testing.T) {
		write(t, `{"bin":"cua-driver","version":"0.41.2"}`)
		if _, err := LoadConfig(dir); !proto.Is(err, proto.BAD_REQUEST) {
			t.Fatalf("err=%v", err)
		}
	})
	t.Run("missing version", func(t *testing.T) {
		write(t, `{"bin":"/opt/cua/cua-driver"}`)
		if _, err := LoadConfig(dir); !proto.Is(err, proto.BAD_REQUEST) {
			t.Fatalf("err=%v", err)
		}
	})
}

func TestNewRejectsMissingBinary(t *testing.T) {
	if _, err := New(Config{Bin: filepath.Join(t.TempDir(), "nope"), Version: "0.41.2"}, ""); !proto.Is(err, proto.TOOL_UNAVAILABLE) {
		t.Fatalf("err=%v", err)
	}
}

func TestBindSession(t *testing.T) {
	out, err := BindSession([]byte(`{"pid":1}`), "l_1")
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]json.RawMessage
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatal(err)
	}
	if string(got["session"]) != `"aru-l_1"` {
		t.Fatalf("session=%s", got["session"])
	}
	if _, err := BindSession([]byte(`{"session":"aru-old","pid":1}`), "l_2"); !proto.Is(err, proto.BAD_REQUEST) {
		t.Fatalf("agent session err=%v", err)
	}
	if _, err := BindSession([]byte(`{}`), ""); !proto.Is(err, proto.BAD_REQUEST) {
		t.Fatalf("empty lease err=%v", err)
	}
	if _, err := BindSession([]byte(`[1]`), "l_1"); !proto.Is(err, proto.BAD_REQUEST) {
		t.Fatalf("non-object err=%v", err)
	}
}

func withSession(session string, kv map[string]any) []byte {
	m := map[string]any{"session": session}
	for k, v := range kv {
		m[k] = v
	}
	b, err := json.Marshal(m)
	if err != nil {
		panic(err)
	}
	return b
}

func newAdapter(t *testing.T, cfg Config, respond func(argv []string) ([]byte, error)) *Adapter {
	t.Helper()
	if cfg.Bin == "" {
		cfg.Bin = "/bin/true"
	}
	if cfg.Version == "" {
		cfg.Version = "0.41.2"
	}
	a, err := New(cfg, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	a.execer = func(_ string, argv []string) ([]byte, error) { return respond(argv) }
	t.Cleanup(func() {
		if a.DataDir != "" {
			_ = os.RemoveAll(a.DataDir)
		}
	})
	return a
}

func jsonArgv(t *testing.T, argv []string) (tool string, params map[string]json.RawMessage) {
	t.Helper()
	if len(argv) != 3 {
		t.Fatalf("argv=%q", argv)
	}
	if argv[0] != "call" {
		t.Fatalf("argv=%q", argv)
	}
	tool = argv[1]
	if err := json.Unmarshal([]byte(argv[2]), &params); err != nil {
		t.Fatalf("json arg %q: %v", argv[2], err)
	}
	return tool, params
}

func TestBuildCallArgv(t *testing.T) {
	t.Run("list_apps no socket", func(t *testing.T) {
		a := newAdapter(t, Config{}, nil)
		call, err := a.BuildCall("list_apps", withSession("aru-l1", nil))
		if err != nil {
			t.Fatal(err)
		}
		tool, params := jsonArgv(t, call.Argv())
		if tool != "list_apps" || string(params["session"]) != `"aru-l1"` {
			t.Fatalf("tool=%s params=%v", tool, params)
		}
	})
	t.Run("socket appended", func(t *testing.T) {
		a := newAdapter(t, Config{Socket: "/tmp/cua.sock"}, nil)
		call, err := a.BuildCall("list_apps", withSession("aru-l1", nil))
		if err != nil {
			t.Fatal(err)
		}
		argv := call.Argv()
		if !slices.Equal(argv[len(argv)-2:], []string{"--socket", "/tmp/cua.sock"}) {
			t.Fatalf("argv=%q", argv)
		}
	})
	t.Run("click with token and enum", func(t *testing.T) {
		a := newAdapter(t, Config{}, nil)
		call, err := a.BuildCall("click", withSession("aru-l1", map[string]any{
			"element_token": "s1234abcd:5", "delivery_mode": "background",
		}))
		if err != nil {
			t.Fatal(err)
		}
		_, params := jsonArgv(t, call.Argv())
		if string(params["element_token"]) != `"s1234abcd:5"` || string(params["delivery_mode"]) != `"background"` {
			t.Fatalf("params=%v", params)
		}
	})
	t.Run("click with window target", func(t *testing.T) {
		a := newAdapter(t, Config{}, nil)
		if _, err := a.BuildCall("click", withSession("aru-l1", map[string]any{"pid": 1, "window_id": 2})); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("click without target", func(t *testing.T) {
		a := newAdapter(t, Config{}, nil)
		if _, err := a.BuildCall("click", withSession("aru-l1", map[string]any{"button": "left"})); !proto.Is(err, proto.BAD_REQUEST) {
			t.Fatalf("err=%v", err)
		}
		if _, err := a.BuildCall("click", withSession("aru-l1", map[string]any{"pid": 1})); !proto.Is(err, proto.BAD_REQUEST) {
			t.Fatalf("pid without window_id err=%v", err)
		}
	})
	t.Run("unknown fields rejected", func(t *testing.T) {
		a := newAdapter(t, Config{}, nil)
		for _, field := range []string{"from_zoom", "x", "y", "capture_id", "action", "timeout_ms", "post_action_wait", "desktop"} {
			params := withSession("aru-l1", map[string]any{"pid": 1, "window_id": 2, field: true})
			if _, err := a.BuildCall("click", params); !proto.Is(err, proto.BAD_REQUEST) {
				t.Fatalf("%s err=%v", field, err)
			}
		}
	})
	t.Run("bad delivery_mode", func(t *testing.T) {
		a := newAdapter(t, Config{}, nil)
		params := withSession("aru-l1", map[string]any{"text": "hi", "delivery_mode": "auto"})
		if _, err := a.BuildCall("type_text", params); !proto.Is(err, proto.BAD_REQUEST) {
			t.Fatalf("err=%v", err)
		}
	})
	t.Run("special text stays one argv element", func(t *testing.T) {
		a := newAdapter(t, Config{}, nil)
		text := "a&b\"c\nd中文-e"
		call, err := a.BuildCall("type_text", withSession("aru-l1", map[string]any{"text": text}))
		if err != nil {
			t.Fatal(err)
		}
		argv := call.Argv()
		if len(argv) != 3 {
			t.Fatalf("argv=%q", argv)
		}
		_, params := jsonArgv(t, argv)
		var got string
		if err := json.Unmarshal(params["text"], &got); err != nil {
			t.Fatal(err)
		}
		if got != text {
			t.Fatalf("text=%q want %q", got, text)
		}
	})
	t.Run("required parameters", func(t *testing.T) {
		a := newAdapter(t, Config{}, nil)
		cases := []struct {
			tool   string
			params []byte
		}{
			{"type_text", withSession("aru-l1", nil)},
			{"set_value", withSession("aru-l1", map[string]any{"value": "v"})},
			{"set_value", withSession("aru-l1", map[string]any{"element_token": "t"})},
			{"press_key", withSession("aru-l1", nil)},
			{"hotkey", withSession("aru-l1", nil)},
			{"scroll", withSession("aru-l1", nil)},
			{"get_window_state", withSession("aru-l1", nil)},
			{"get_window_state", withSession("aru-l1", map[string]any{"pid": 1})},
		}
		for _, c := range cases {
			if _, err := a.BuildCall(c.tool, c.params); !proto.Is(err, proto.BAD_REQUEST) {
				t.Fatalf("%s %s err=%v", c.tool, c.params, err)
			}
		}
	})
	t.Run("hotkey needs two keys", func(t *testing.T) {
		a := newAdapter(t, Config{}, nil)
		if _, err := a.BuildCall("hotkey", withSession("aru-l1", map[string]any{"keys": []string{"cmd"}})); !proto.Is(err, proto.BAD_REQUEST) {
			t.Fatalf("err=%v", err)
		}
		if _, err := a.BuildCall("hotkey", withSession("aru-l1", map[string]any{"keys": []string{"cmd", "c"}})); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("array of strings only", func(t *testing.T) {
		a := newAdapter(t, Config{}, nil)
		if _, err := a.BuildCall("press_key", withSession("aru-l1", map[string]any{"key": "a", "modifiers": []any{1}})); !proto.Is(err, proto.BAD_REQUEST) {
			t.Fatalf("err=%v", err)
		}
	})
	t.Run("integer must be integer", func(t *testing.T) {
		a := newAdapter(t, Config{}, nil)
		if _, err := a.BuildCall("list_windows", withSession("aru-l1", map[string]any{"pid": "12"})); !proto.Is(err, proto.BAD_REQUEST) {
			t.Fatalf("string pid err=%v", err)
		}
		if _, err := a.BuildCall("list_windows", withSession("aru-l1", map[string]any{"pid": 1.5})); !proto.Is(err, proto.BAD_REQUEST) {
			t.Fatalf("float pid err=%v", err)
		}
	})
	t.Run("unknown action", func(t *testing.T) {
		a := newAdapter(t, Config{}, nil)
		if _, err := a.BuildCall("drag", withSession("aru-l1", nil)); !proto.Is(err, proto.BAD_REQUEST) {
			t.Fatalf("err=%v", err)
		}
		if _, err := a.BuildCall("end_session", withSession("aru-l1", nil)); !proto.Is(err, proto.BAD_REQUEST) {
			t.Fatalf("end_session must not be callable err=%v", err)
		}
	})
	t.Run("session required", func(t *testing.T) {
		a := newAdapter(t, Config{}, nil)
		if _, err := a.BuildCall("list_apps", []byte(`{}`)); !proto.Is(err, proto.BAD_REQUEST) {
			t.Fatalf("err=%v", err)
		}
		if _, err := a.BuildCall("list_apps", []byte(`{"session":42}`)); !proto.Is(err, proto.BAD_REQUEST) {
			t.Fatalf("err=%v", err)
		}
	})
	t.Run("agent screenshot_out_file rejected", func(t *testing.T) {
		a := newAdapter(t, Config{}, nil)
		if _, err := a.BuildCall("get_window_state", []byte(`{"session":"aru-l1","pid":1,"window_id":2,"screenshot_out_file":"/tmp/x.png"}`)); !proto.Is(err, proto.BAD_REQUEST) {
			t.Fatalf("err=%v", err)
		}
	})
}

func TestGetWindowStateScreenshotPath(t *testing.T) {
	a := newAdapter(t, Config{}, nil)
	t.Run("injected when screenshot not disabled", func(t *testing.T) {
		for _, include := range []any{true, nil} {
			kv := map[string]any{"pid": 1, "window_id": 2}
			if include != nil {
				kv["include_screenshot"] = include
			}
			call, err := a.BuildCall("get_window_state", withSession("aru-l1", kv))
			if err != nil {
				t.Fatal(err)
			}
			_, params := jsonArgv(t, call.Argv())
			var path string
			if err := json.Unmarshal(params["screenshot_out_file"], &path); err != nil {
				t.Fatalf("include=%v params=%v err=%v", include, params, err)
			}
			want := filepath.Join(a.DataDir, "leases", "l1")
			if !strings.HasPrefix(path, want+"/capture-") || !strings.HasSuffix(path, ".png") {
				t.Fatalf("path=%q want prefix %s", path, want)
			}
			if call.screenshotOut != path {
				t.Fatalf("call.screenshotOut=%q path=%q", call.screenshotOut, path)
			}
			if st, err := os.Stat(filepath.Dir(path)); err != nil || !st.IsDir() {
				t.Fatalf("lease dir stat=%v err=%v", st, err)
			}
		}
	})
	t.Run("not injected when disabled", func(t *testing.T) {
		call, err := a.BuildCall("get_window_state", withSession("aru-l1", map[string]any{"pid": 1, "window_id": 2, "include_screenshot": false}))
		if err != nil {
			t.Fatal(err)
		}
		_, params := jsonArgv(t, call.Argv())
		if _, ok := params["screenshot_out_file"]; ok {
			t.Fatalf("params=%v", params)
		}
		if call.screenshotOut != "" {
			t.Fatalf("screenshotOut=%q", call.screenshotOut)
		}
	})
	t.Run("paths are unique per call", func(t *testing.T) {
		first, err := a.BuildCall("get_window_state", withSession("aru-l1", map[string]any{"pid": 1, "window_id": 2}))
		if err != nil {
			t.Fatal(err)
		}
		second, err := a.BuildCall("get_window_state", withSession("aru-l1", map[string]any{"pid": 1, "window_id": 2}))
		if err != nil {
			t.Fatal(err)
		}
		if first.screenshotOut == second.screenshotOut {
			t.Fatalf("both calls share %q", first.screenshotOut)
		}
	})
}

func writeScript(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "cua-driver")
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestInvokePassthroughAndRefused(t *testing.T) {
	raw := []byte(`{"effect":"confirmed","route":"accessibility"}`)
	a := newAdapter(t, Config{}, func(argv []string) ([]byte, error) { return raw, nil })
	out, err := a.Invoke("click", withSession("aru-l1", map[string]any{"element_token": "s1:1"}))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(out, raw) {
		t.Fatalf("out=%s want raw stdout", out)
	}
	a = newAdapter(t, Config{}, func(argv []string) ([]byte, error) {
		return []byte(`{"effect":"refused","error":{"code":"background_unavailable"}}`), nil
	})
	_, err = a.Invoke("click", withSession("aru-l1", map[string]any{"element_token": "s1:1"}))
	if !proto.Is(err, proto.TOOL_UNAVAILABLE) || !strings.Contains(err.Error(), "refused") || !strings.Contains(err.Error(), "background_unavailable") {
		t.Fatalf("err=%v", err)
	}
}

func TestInvokeExitCodes(t *testing.T) {
	const stderrText = "connection refused to daemon socket /home/user/.cache/cua.sock"
	cases := []struct {
		name     string
		body     string
		wantCode string
		wantSub  []string
	}{
		{"exit 2 is bad request", `echo "received: {$" >&2; exit 2`, proto.BAD_REQUEST, []string{"exit=2", "stderr_bytes="}},
		{"exit 64 is bad request", `echo "usage" >&2; exit 64`, proto.BAD_REQUEST, []string{"exit=64"}},
		{"exit 1 is tool unavailable", `echo "` + stderrText + `" >&2; exit 1`, proto.TOOL_UNAVAILABLE, []string{"exit=1"}},
		{"killed process is tool unavailable", `kill $$`, proto.TOOL_UNAVAILABLE, []string{"exit=-1"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			a, err := New(Config{Bin: writeScript(t, c.body), Version: "0.41.2"}, "")
			if err != nil {
				t.Fatal(err)
			}
			_, invokeErr := a.Invoke("list_apps", withSession("aru-l1", nil))
			if !proto.Is(invokeErr, c.wantCode) {
				t.Fatalf("err=%v want %s", invokeErr, c.wantCode)
			}
			for _, sub := range c.wantSub {
				if !strings.Contains(invokeErr.Error(), sub) {
					t.Fatalf("err=%v want %s", invokeErr, sub)
				}
			}
			if strings.Contains(invokeErr.Error(), stderrText) || strings.Contains(invokeErr.Error(), "received") {
				t.Fatalf("stderr leaked: %v", invokeErr)
			}
		})
	}
	t.Run("exit 1 with structured error keeps upstream code", func(t *testing.T) {
		a, err := New(Config{Bin: writeScript(t, `echo '{"error":{"code":"PERMISSION_DENIED","message":"accessibility off"}}'; exit 1`), Version: "0.41.2"}, "")
		if err != nil {
			t.Fatal(err)
		}
		_, invokeErr := a.Invoke("list_apps", withSession("aru-l1", nil))
		if !proto.Is(invokeErr, proto.TOOL_UNAVAILABLE) || !strings.Contains(invokeErr.Error(), "upstream_code=PERMISSION_DENIED") {
			t.Fatalf("err=%v", invokeErr)
		}
		if strings.Contains(invokeErr.Error(), "accessibility off") {
			t.Fatalf("upstream message leaked: %v", invokeErr)
		}
	})
	t.Run("non-json stdout is internal", func(t *testing.T) {
		a, err := New(Config{Bin: writeScript(t, `echo "plain text output"`), Version: "0.41.2"}, "")
		if err != nil {
			t.Fatal(err)
		}
		_, invokeErr := a.Invoke("list_apps", withSession("aru-l1", nil))
		if !proto.Is(invokeErr, proto.INTERNAL) || !strings.Contains(invokeErr.Error(), "not a JSON object") {
			t.Fatalf("err=%v", invokeErr)
		}
		if strings.Contains(invokeErr.Error(), "plain text") {
			t.Fatalf("stdout leaked: %v", invokeErr)
		}
	})
}

const screenshotFakeBody = `json="$3"
out=$(printf '%s' "$json" | sed -n 's/.*"screenshot_out_file":"\([^"]*\)".*/\1/p')
if [ -n "$out" ] && [ -z "$SKIP_WRITE" ]; then
  if [ -n "$EMPTY_FILE" ]; then : > "$out"; else printf 'PNG-BYTES-01' > "$out"; fi
  if [ -n "$WRONG_PATH" ]; then out="$out.alt"; printf 'PNG-BYTES-01' > "$out"; fi
fi
if [ -n "$NO_PATH_IN_RESULT" ]; then echo '{"pid":1,"window_id":2}'; exit 0; fi
if [ -n "$SCREENSHOT_ERROR" ]; then printf '{"pid":1,"window_id":2,"screenshot_error":"capture failed","file_path":"%s"}' "$out"; exit 0; fi
if [ -n "$out" ]; then printf '{"pid":1,"window_id":2,"file_path":"%s"}' "$out"; exit 0; fi
echo '{"pid":1,"window_id":2}'
`

func invokeWindowState(t *testing.T, flags string, include *bool) ([]byte, error) {
	t.Helper()
	bin := writeScript(t, flags+"\n"+screenshotFakeBody)
	a, err := New(Config{Bin: bin, Version: "0.41.2"}, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	params := map[string]any{"pid": 1, "window_id": 2}
	if include != nil {
		params["include_screenshot"] = *include
	}
	return a.Invoke("get_window_state", withSession("aru-l1", params))
}

func TestInvokeScreenshot(t *testing.T) {
	var noInclude *bool
	disabled := false
	t.Run("written bytes and normalized field", func(t *testing.T) {
		out, err := invokeWindowState(t, "", noInclude)
		if err != nil {
			t.Fatal(err)
		}
		var m map[string]json.RawMessage
		if err := json.Unmarshal(out, &m); err != nil {
			t.Fatal(err)
		}
		var path string
		if err := json.Unmarshal(m["screenshot_file_path"], &path); err != nil {
			t.Fatalf("out=%s err=%v", out, err)
		}
		if _, ok := m["file_path"]; ok {
			t.Fatalf("upstream file_path must be replaced: %s", out)
		}
		if !strings.Contains(path, filepath.Join("leases", "l1", "capture-")) {
			t.Fatalf("path=%q", path)
		}
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if string(b) != "PNG-BYTES-01" {
			t.Fatalf("bytes=%q", b)
		}
	})
	t.Run("screenshot_error fails", func(t *testing.T) {
		if _, err := invokeWindowState(t, "SCREENSHOT_ERROR=1", noInclude); !proto.Is(err, proto.TOOL_UNAVAILABLE) || !strings.Contains(err.Error(), "screenshot_error") {
			t.Fatalf("err=%v", err)
		}
	})
	t.Run("missing path fails", func(t *testing.T) {
		if _, err := invokeWindowState(t, "NO_PATH_IN_RESULT=1", noInclude); !proto.Is(err, proto.TOOL_UNAVAILABLE) {
			t.Fatalf("err=%v", err)
		}
	})
	t.Run("empty file fails", func(t *testing.T) {
		if _, err := invokeWindowState(t, "EMPTY_FILE=1", noInclude); !proto.Is(err, proto.TOOL_UNAVAILABLE) || !strings.Contains(err.Error(), "empty") {
			t.Fatalf("err=%v", err)
		}
	})
	t.Run("mismatched path fails", func(t *testing.T) {
		if _, err := invokeWindowState(t, "WRONG_PATH=1", noInclude); !proto.Is(err, proto.TOOL_UNAVAILABLE) || !strings.Contains(err.Error(), "does not match") {
			t.Fatalf("err=%v", err)
		}
	})
	t.Run("disabled screenshot skips verification", func(t *testing.T) {
		if _, err := invokeWindowState(t, "NO_PATH_IN_RESULT=1", &disabled); err != nil {
			t.Fatalf("err=%v", err)
		}
	})
}

func TestHealth(t *testing.T) {
	t.Run("version match", func(t *testing.T) {
		a, err := New(Config{Bin: writeScript(t, `echo "cua-driver 0.41.2 (build 86b5ea2d)"`), Version: "0.41.2"}, "")
		if err != nil {
			t.Fatal(err)
		}
		if err := a.Health(); err != nil {
			t.Fatalf("err=%v", err)
		}
	})
	t.Run("version mismatch", func(t *testing.T) {
		a, err := New(Config{Bin: writeScript(t, `echo "cua-driver 0.40.0"`), Version: "0.41.2"}, "")
		if err != nil {
			t.Fatal(err)
		}
		if err := a.Health(); !proto.Is(err, proto.TOOL_UNAVAILABLE) || !strings.Contains(err.Error(), "version mismatch") {
			t.Fatalf("err=%v", err)
		}
	})
	t.Run("binary fails", func(t *testing.T) {
		a, err := New(Config{Bin: writeScript(t, `echo "boom" >&2; exit 1`), Version: "0.41.2"}, "")
		if err != nil {
			t.Fatal(err)
		}
		if err := a.Health(); !proto.Is(err, proto.TOOL_UNAVAILABLE) {
			t.Fatalf("err=%v", err)
		}
	})
	t.Run("argv is bare version flag", func(t *testing.T) {
		var seen [][]string
		a := newAdapter(t, Config{}, func(argv []string) ([]byte, error) {
			seen = append(seen, argv)
			return []byte("cua-driver 0.41.2"), nil
		})
		if err := a.Health(); err != nil {
			t.Fatal(err)
		}
		if len(seen) != 1 || !slices.Equal(seen[0], []string{"--version"}) {
			t.Fatalf("argv=%v", seen)
		}
	})
}

func TestCleanupSession(t *testing.T) {
	t.Run("end_session argv", func(t *testing.T) {
		var seen [][]string
		a := newAdapter(t, Config{Socket: "/tmp/cua.sock"}, func(argv []string) ([]byte, error) {
			seen = append(seen, argv)
			return []byte(`{"session":"aru-l1","active":false}`), nil
		})
		if err := a.CleanupSession("l1", "desktop"); err != nil {
			t.Fatal(err)
		}
		if len(seen) != 1 {
			t.Fatalf("argv=%v", seen)
		}
		want := []string{"call", "end_session", `{"session":"aru-l1"}`, "--socket", "/tmp/cua.sock"}
		if !slices.Equal(seen[0], want) {
			t.Fatalf("argv=%q want %q", seen[0], want)
		}
	})
	t.Run("failure returns error", func(t *testing.T) {
		a, err := New(Config{Bin: writeScript(t, `exit 1`), Version: "0.41.2"}, "")
		if err != nil {
			t.Fatal(err)
		}
		if err := a.CleanupSession("l1", "desktop"); !proto.Is(err, proto.TOOL_UNAVAILABLE) {
			t.Fatalf("err=%v", err)
		}
	})
	t.Run("guards", func(t *testing.T) {
		a := newAdapter(t, Config{}, nil)
		if err := a.CleanupSession("l1", "browser:work"); !proto.Is(err, proto.BAD_REQUEST) {
			t.Fatalf("err=%v", err)
		}
		if err := a.CleanupSession("", "desktop"); !proto.Is(err, proto.BAD_REQUEST) {
			t.Fatalf("err=%v", err)
		}
	})
}

func TestRunUsesDirectExec(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "argv-recorder")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\nprintf '%s\\0' \"$@\" > "+filepath.Join(dir, "argv.bin")+"\necho '{\"ok\":true}'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	a, err := New(Config{Bin: bin, Socket: "/tmp/cua.sock", Version: "0.41.2"}, dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.Invoke("list_apps", withSession("aru-l1", nil)); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "argv.bin"))
	if err != nil {
		t.Fatal(err)
	}
	parts := bytes.Split(bytes.TrimRight(raw, "\x00"), []byte{0})
	got := make([]string, len(parts))
	for i, p := range parts {
		got[i] = string(p)
	}
	want := []string{"call", "list_apps", `{"session":"aru-l1"}`, "--socket", "/tmp/cua.sock"}
	if !slices.Equal(got, want) {
		t.Fatalf("argv=%q want %q", got, want)
	}
}
