//go:build !windows

package ego

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zlxlabs/agent-remote-use/proto"
)

func TestWindowsCLIPathDerivedFromAppFileVersion(t *testing.T) {
	a, err := New(Config{
		DataDir: t.TempDir(),
		Profile: Profile{Name: "work", App: `C:\X\Application\ego.exe`},
		GOOS:    func() string { return "windows" },
		FileVersion: func(app string) (string, error) {
			if app != `C:\X\Application\ego.exe` {
				t.Fatalf("version reader app=%q", app)
			}
			return "0.6.3.14", nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	got, err := a.cliPath()
	if err != nil {
		t.Fatal(err)
	}
	want := `C:\X\Application\0.6.3.14\ego-browser.exe`
	if got != want {
		t.Fatalf("cliPath()=%q, want %q", got, want)
	}
}

func TestWindowsCLIPathReevaluatesFileVersionOnEveryCall(t *testing.T) {
	version := "0.6.3.14"
	a, err := New(Config{
		DataDir:     t.TempDir(),
		Profile:     Profile{Name: "work", App: `C:\X\Application\ego.exe`},
		GOOS:        func() string { return "windows" },
		FileVersion: func(string) (string, error) { return version, nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	first, err := a.cliPath()
	if err != nil {
		t.Fatal(err)
	}
	version = "0.6.4.2"
	second, err := a.cliPath()
	if err != nil {
		t.Fatal(err)
	}
	if first != `C:\X\Application\0.6.3.14\ego-browser.exe` || second != `C:\X\Application\0.6.4.2\ego-browser.exe` || first == second {
		t.Fatalf("successive paths = %q, %q; want paths from both current versions", first, second)
	}
}

func TestWindowsProfileRejectsConfiguredCLI(t *testing.T) {
	_, err := New(Config{
		DataDir: t.TempDir(),
		Profile: Profile{Name: "work", App: `C:\X\Application\ego.exe`, CLI: `C:\X\Application\0.6.3.14\ego-browser.exe`},
		GOOS:    func() string { return "windows" },
	})
	if err == nil || !proto.Is(err, proto.BAD_REQUEST) || !strings.Contains(err.Error(), "omit cli") {
		t.Fatalf("New with Windows cli error=%v, want BAD_REQUEST mentioning omit cli", err)
	}
	_, err = New(Config{
		DataDir: t.TempDir(),
		Profile: Profile{Name: "work", App: "relative\\ego.exe"},
		GOOS:    func() string { return "windows" },
	})
	if err == nil || !proto.Is(err, proto.BAD_REQUEST) {
		t.Fatalf("New with relative Windows app error=%v, want BAD_REQUEST", err)
	}
}

func TestWindowsCLIPathRejectsUnreadableOrInvalidFileVersion(t *testing.T) {
	for _, tc := range []struct {
		name    string
		version string
		err     error
	}{
		{name: "read error", err: errors.New("version data unavailable")},
		{name: "empty", version: ""},
		{name: "three components", version: "1.2.3"},
		{name: "non-numeric", version: "a.b.c.d"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, err := New(Config{
				DataDir: t.TempDir(),
				Profile: Profile{Name: "work", App: `C:\X\Application\ego.exe`},
				GOOS:    func() string { return "windows" },
				FileVersion: func(string) (string, error) {
					return tc.version, tc.err
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := a.cliPath(); err == nil || !proto.Is(err, proto.TOOL_UNAVAILABLE) || !strings.Contains(err.Error(), "ego executable is unavailable") {
				t.Fatalf("cliPath() error=%v, want TOOL_UNAVAILABLE ego executable is unavailable", err)
			}
		})
	}
}

func TestWindowsDerivedCLIPathUsedByHealthAndInvokeArgv0(t *testing.T) {
	a, dir, _ := newFixtureAdapter(t, "")
	appDir := filepath.Join(dir, "Application")
	app := filepath.Join(appDir, "ego.exe")
	if err := os.MkdirAll(appDir, 0o700); err != nil {
		t.Fatal(err)
	}
	appBytes, err := os.ReadFile("testdata/fake_app.sh")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(app, appBytes, 0o700); err != nil {
		t.Fatal(err)
	}
	a.cfg.Profile.App = app
	a.cfg.Profile.CLI = ""
	a.cfg.GOOS = func() string { return "windows" }
	a.cfg.FileVersion = func(gotApp string) (string, error) {
		if gotApp != app {
			t.Fatalf("version reader app=%q, want %q", gotApp, app)
		}
		return "0.6.3.14", nil
	}
	cli, err := a.cliPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(cli), 0o700); err != nil {
		t.Fatal(err)
	}
	wrapper := "#!/bin/sh\nprintf '%s\\n' \"$0\" >> \"$EGO_CLI_PATHS\"\nexec \"$EGO_ORIGINAL_CLI\" \"$@\"\n"
	if err := os.WriteFile(cli, []byte(wrapper), 0o700); err != nil {
		t.Fatal(err)
	}
	originalCLI, err := filepath.Abs("testdata/fake_cli.sh")
	if err != nil {
		t.Fatal(err)
	}
	pathLog := filepath.Join(dir, "actual-cli-paths")
	t.Setenv("EGO_CLI_PATHS", pathLog)
	t.Setenv("EGO_ORIGINAL_CLI", originalCLI)
	if err := a.Health(); err != nil {
		t.Fatal(err)
	}
	a.LeaseGranted("L1")
	params, _ := json.Marshal(Params{Script: "console.log('derived')"})
	internal, _ := json.Marshal(Internal{Params: params, LeaseID: "L1", DispatchID: "D-derived-cli"})
	if _, err := a.Invoke("run_script", internal); err != nil {
		t.Fatal(err)
	}
	lines := strings.Fields(readTestFile(t, pathLog))
	if len(lines) != 4 {
		t.Fatalf("CLI invocations recorded %d paths (%q), want Health, invoke Health, readiness, and script execution", len(lines), lines)
	}
	for _, got := range lines {
		if got != cli {
			t.Fatalf("actual CLI argv[0]=%q, want derived %q", got, cli)
		}
	}
	if err := a.CleanupSession("L1", "browser:ego:work"); err != nil {
		t.Fatal(err)
	}
}

func TestNonWindowsCLIPathRemainsConfiguredValue(t *testing.T) {
	const configured = "/configured/ego-browser"
	a, err := New(Config{
		DataDir:  t.TempDir(),
		Profile: Profile{Name: "work", App: "/configured/ego", CLI: configured},
		GOOS:    func() string { return "linux" },
	})
	if err != nil {
		t.Fatal(err)
	}
	got, err := a.cliPath()
	if err != nil || got != configured {
		t.Fatalf("cliPath()=%q, err=%v; want configured path %q", got, err, configured)
	}
}
