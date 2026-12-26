//go:build !windows

package exec

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	execdecl "github.com/zlxlabs/agent-remote-use/adapter/exec/decl"
	"github.com/zlxlabs/agent-remote-use/proto"
)

func TestExecCallerPath(t *testing.T) {
	if os.Getenv("ARU_PATH_ARGV_PROBE") == "1" {
		fmt.Printf("%s\n%s", os.Args[0], os.Getenv("PATH"))
		os.Exit(0)
	}
	nodeDir, callerDir, leaseDir := t.TempDir(), t.TempDir(), t.TempDir()
	write := func(dir, name, marker string) {
		t.Helper()
		script := "#!/bin/sh\nprintf '%s\\n%s' '" + marker + "' \"$PATH\"\n"
		if err := os.WriteFile(filepath.Join(dir, name), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write(nodeDir, "shared-tool", "node")
	write(callerDir, "shared-tool", "caller")
	write(nodeDir, "node-only", "node-only")
	write(callerDir, "caller-only", "caller-only")
	write(leaseDir, "local-only", "local-only")
	t.Setenv("PATH", nodeDir)

	for _, tc := range []struct {
		name, command, path, want string
		explicit, bad             bool
	}{
		{"override", "shared-tool", callerDir, "caller\n" + callerDir, true, false},
		{"inherited", "shared-tool", "", "node\n" + nodeDir, false, false},
		{"caller-only", "caller-only", callerDir, "caller-only\n" + callerDir, true, false},
		{"node-only", "node-only", callerDir, "", true, true},
		{"empty-and-relative", "local-only", ":.:relative", "", true, true},
		{"absolute", filepath.Join(nodeDir, "shared-tool"), callerDir, "node\n" + callerDir, true, false},
		{"relative-with-separator", "./local-only", callerDir, "local-only\n" + callerDir, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			params := execdecl.Params{Argv: []string{tc.command}}
			if tc.explicit {
				params.Env = map[string]string{"PATH": tc.path}
			}
			res, err := invokeExec(t, leaseDir, tc.name, params)
			if tc.bad {
				if err == nil || !proto.Is(err, proto.BAD_REQUEST) || !strings.Contains(err.Error(), "exec-path-not-found") {
					t.Errorf("want exec-path-not-found BAD_REQUEST, got result %+v, error %v", res, err)
				}
				if err != nil && (strings.Contains(err.Error(), tc.path) || strings.Contains(err.Error(), tc.command)) {
					t.Errorf("error exposes PATH or command: %v", err)
				}
				return
			}
			if err != nil || res.ExitCode != 0 || res.Stdout != tc.want {
				t.Errorf("result %+v, error %v; want stdout %q", res, err, tc.want)
			}
		})
	}

	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	binary, err := os.ReadFile(self)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(callerDir, "argv-probe"), binary, 0o755); err != nil {
		t.Fatal(err)
	}
	gorace := "atexit_sleep_ms=0"
	if existing := os.Getenv("GORACE"); existing != "" {
		gorace = existing + " " + gorace
	}
	res, err := invokeExec(t, leaseDir, "argv-probe", execdecl.Params{
		Argv: []string{"argv-probe", "-test.run=^TestExecCallerPath$"},
		Env:  map[string]string{"PATH": callerDir, "ARU_PATH_ARGV_PROBE": "1", "GORACE": gorace},
	})
	if err != nil || res.ExitCode != 0 || res.Stdout != "argv-probe\n"+callerDir {
		t.Errorf("child argv[0] or PATH changed: result %+v, error %v", res, err)
	}
}

func TestExecCallerPathSymlinkParent(t *testing.T) {
	root := t.TempDir()
	for _, dir := range []string{"bin", "target/bin", "target/child"} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(filepath.Join(root, "target/child"), filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ dir, marker string }{{"bin", "cleaned"}, {"target/bin", "original"}} {
		if err := os.WriteFile(filepath.Join(root, tc.dir, "probe"), []byte("#!/bin/sh\nprintf "+tc.marker), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	path := filepath.Join(root, "link") + "/../bin"
	res, err := invokeExec(t, t.TempDir(), "symlink", execdecl.Params{Argv: []string{"probe"}, Env: map[string]string{"PATH": path}})
	if err != nil || res.ExitCode != 0 || res.Stdout != "original" {
		t.Fatalf("got result %+v, error %v; want original", res, err)
	}
}
