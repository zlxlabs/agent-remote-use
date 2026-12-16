package exec

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	execdecl "github.com/zlxlabs/agent-remote-use/adapter/exec/decl"
	"github.com/zlxlabs/agent-remote-use/proto"
)

func TestExecWindowsCallerPathExt(t *testing.T) {
	if os.Getenv("ARU_WINDOWS_PATH_PROBE") == "1" {
		fmt.Print("child")
		os.Exit(0)
	}
	node, caller := t.TempDir(), t.TempDir()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	binary, err := os.ReadFile(self)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(caller, "probe.special"), binary, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(caller, "node-extension.exe"), binary, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", node)
	t.Setenv("PATHEXT", ".EXE")
	res, err := invokeExec(t, t.TempDir(), "windows-ext", execdecl.Params{
		Argv: []string{"probe", "-test.run=^TestExecWindowsCallerPathExt$"},
		Env:  map[string]string{"Path": caller, "PathExt": ".SPECIAL", "ARU_WINDOWS_PATH_PROBE": "1"},
	})
	if err != nil || res.ExitCode != 0 || res.Stdout != "child" {
		t.Fatalf("got result %+v, error %v; want child", res, err)
	}
	_, err = invokeExec(t, t.TempDir(), "windows-no-node-ext", execdecl.Params{
		Argv: []string{"node-extension"},
		Env:  map[string]string{"Path": caller, "PathExt": ".SPECIAL"},
	})
	if err == nil || !proto.Is(err, proto.BAD_REQUEST) {
		t.Fatalf("node PATHEXT must not supply a candidate: %v", err)
	}
}
