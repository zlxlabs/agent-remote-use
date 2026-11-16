package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/zlxlabs/agent-remote-use/proto"
)

func TestARUVersionDefaultsToDev(t *testing.T) {
	out, _ := exec.Command(aruBin, "version").CombinedOutput()
	want := "aru dev protocol " + proto.ProtocolVersion + "\n"
	if string(out) != want {
		t.Fatalf("aru version output = %q, want %q", out, want)
	}
}

func TestARUVersionUsesInjectedBuildVersion(t *testing.T) {
	const injectedVersion = "1.2.3"
	binary := filepath.Join(t.TempDir(), "aru")
	build := exec.Command("go", "build", "-ldflags=-X=main.version="+injectedVersion, "-o", binary, ".")
	build.Env = append(os.Environ(), "CGO_ENABLED=0", "GOFLAGS=-buildvcs=false")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build versioned aru: %v\n%s", err, out)
	}

	out, _ := exec.Command(binary, "version").CombinedOutput()
	want := "aru " + injectedVersion + " protocol " + proto.ProtocolVersion + "\n"
	if string(out) != want {
		t.Fatalf("injected aru version output = %q, want %q", out, want)
	}
}
