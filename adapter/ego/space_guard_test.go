//go:build !windows

package ego

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestRunScriptRejectsFixedTaskSpaceName(t *testing.T) {
	a, dir, paths := newExecutingAdapter(t)
	t.Cleanup(func() { _ = a.Close() })
	a.LeaseGranted("L1")
	script := `await taskSpace("fixed")`
	params, _ := json.Marshal(Params{Script: script})
	internal, _ := json.Marshal(Internal{Params: params, LeaseID: "L1", DispatchID: "D1"})
	got, err := a.Invoke("run_script", internal)
	if err != nil {
		t.Fatal(err)
	}
	var result Result
	if err := json.Unmarshal(got, &result); err != nil {
		t.Fatal(err)
	}
	if result.ExitCode == 0 {
		t.Fatalf("fixed taskSpace name succeeded: %+v", result)
	}
	if !strings.Contains(result.Stderr, "Error: taskSpace name must be aru.space; use taskSpace(aru.space)") {
		t.Fatalf("stderr=%q, want guarded Error mentioning taskSpace(aru.space)", result.Stderr)
	}
	want := "const aru = Object.freeze({\"files\":[],\"output\":\"\",\"space\":\"aru-L1\"});\n" + taskSpaceGuardJS + script
	if stdin := readTestFile(t, paths.cliStdin); stdin != want {
		t.Fatalf("stdin=%q, want %q", stdin, want)
	}
	if spaceByName(readSpacesJSON(t, filepath.Join(dir, "spaces.json")), "fixed") != nil {
		t.Fatal("fixed name was forwarded or rewritten into a task space")
	}
}

func TestRunScriptAllowsAruSpace(t *testing.T) {
	a, dir, paths := newExecutingAdapter(t)
	t.Cleanup(func() { _ = a.Close() })
	a.LeaseGranted("L1")
	script := `await taskSpace(aru.space); console.log("ready")`
	params, _ := json.Marshal(Params{Script: script})
	internal, _ := json.Marshal(Internal{Params: params, LeaseID: "L1", DispatchID: "D1"})
	got, err := a.Invoke("run_script", internal)
	if err != nil {
		t.Fatal(err)
	}
	var result Result
	if err := json.Unmarshal(got, &result); err != nil {
		t.Fatal(err)
	}
	if result.ExitCode != 0 || result.Stdout != "ready\n" {
		t.Fatalf("result=%+v", result)
	}
	if strings.Contains(result.Stderr, "Error: taskSpace name must be aru.space") {
		t.Fatalf("aru.space was rejected: stderr=%q", result.Stderr)
	}
	want := "const aru = Object.freeze({\"files\":[],\"output\":\"\",\"space\":\"aru-L1\"});\n" + taskSpaceGuardJS + script
	if stdin := readTestFile(t, paths.cliStdin); stdin != want {
		t.Fatalf("stdin=%q, want %q", stdin, want)
	}
	if spaceByName(readSpacesJSON(t, filepath.Join(dir, "spaces.json")), "aru-L1") == nil {
		t.Fatal("aru.space did not reach the host taskSpace")
	}
}

func TestRunScriptForwardsTaskSpaceExtraArgs(t *testing.T) {
	a, _, paths := newExecutingAdapter(t)
	t.Cleanup(func() { _ = a.Close() })
	a.LeaseGranted("L1")
	script := `await taskSpace(aru.space, "keep-me"); console.log("ready")`
	params, _ := json.Marshal(Params{Script: script})
	internal, _ := json.Marshal(Internal{Params: params, LeaseID: "L1", DispatchID: "D1"})
	got, err := a.Invoke("run_script", internal)
	if err != nil {
		t.Fatal(err)
	}
	var result Result
	if err := json.Unmarshal(got, &result); err != nil {
		t.Fatal(err)
	}
	if result.ExitCode != 0 || !strings.Contains(result.Stdout, `taskSpace-extra:["keep-me"]`) || !strings.Contains(result.Stdout, "ready") {
		t.Fatalf("result=%+v, want host taskSpace to receive extra arg keep-me", result)
	}
	stdin := readTestFile(t, paths.cliStdin)
	want := "const aru = Object.freeze({\"files\":[],\"output\":\"\",\"space\":\"aru-L1\"});\n" + taskSpaceGuardJS + script
	if stdin != want {
		t.Fatalf("stdin=%q, want %q", stdin, want)
	}
	if !strings.Contains(stdin, "...rest") {
		t.Fatalf("stdin missing rest-parameter forward: %q", stdin)
	}
}

func newExecutingAdapter(t *testing.T) (*Adapter, string, fixturePaths) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("shell fake upstream is used for Unix process-group tests")
	}
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, TemplateDir), 0o700); err != nil {
		t.Fatal(err)
	}
	app, _ := filepath.Abs("testdata/fake_app.sh")
	host, _ := filepath.Abs("testdata/fake_js_host.py")
	cli := filepath.Join(dir, "exec-cli.sh")
	body := "#!/bin/sh\nset -eu\n" +
		"if [ \"$#\" -eq 1 ] && [ \"$1\" = \"--version\" ]; then\n" +
		"  printf 'fake-ego-browser 1.0\\n'\n" +
		"  exit 0\n" +
		"fi\n" +
		"[ \"$#\" -eq 2 ] || exit 51\n" +
		"case \"$1\" in --ego-server-name=aru-*) ;; *) exit 52 ;; esac\n" +
		"[ \"$2\" = \"nodejs\" ] || exit 53\n" +
		"printf '%s\\n%s\\n' \"$1\" \"$2\" > \"$EGO_CLI_ARGV\"\n" +
		"script=$(cat)\n" +
		"printf '%s' \"$script\" > \"$EGO_CLI_STDIN\"\n" +
		"host='" + host + "'\n" +
		"case \"$script\" in\n" +
		"  *'Browser.close'*) : > \"$EGO_FAKE_PROFILE_DIR/aru-close.request\"; exit 0 ;;\n" +
		"esac\n" +
		"space=$(printf '%s\\n' \"$script\" | sed -n '1s/.*\"space\":\"\\([^\"]*\\)\".*/\\1/p')\n" +
		"if [ -n \"$space\" ] && [ -n \"${EGO_FAKE_SPACES:-}\" ]; then python3 \"$host\" append \"$space\"; fi\n" +
		"printf '%s' \"$script\" | python3 \"$host\" exec\n" +
		"exit $?\n"
	if err := os.WriteFile(cli, []byte(body), 0o700); err != nil {
		t.Fatal(err)
	}
	paths := fixturePaths{
		appArgv: filepath.Join(dir, "app.argv"), cliArgv: filepath.Join(dir, "cli.argv"),
		cliStdin: filepath.Join(dir, "cli.stdin"), readyMarker: filepath.Join(dir, "ready.marker"),
	}
	profileDir := filepath.Join(dir, ProfilesDir, "work")
	t.Setenv("EGO_APP_ARGV", paths.appArgv)
	t.Setenv("EGO_CLI_ARGV", paths.cliArgv)
	t.Setenv("EGO_CLI_STDIN", paths.cliStdin)
	t.Setenv("EGO_READY_MARKER", paths.readyMarker)
	t.Setenv("EGO_FAKE_PROFILE_DIR", profileDir)
	t.Setenv("EGO_FAKE_SPACES", filepath.Join(dir, "spaces.json"))
	a, err := New(Config{DataDir: dir, Profile: Profile{Name: "work", App: app, CLI: cli}})
	if err != nil {
		t.Fatal(err)
	}
	return a, dir, paths
}
