package main

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zlxlabs/agent-remote-use/client"
)

func mustHelpOutput(t *testing.T, args ...string) []byte {
	t.Helper()
	out, err := exec.Command(aruBin, args...).CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %v\n%s", args, err, out)
	}
	return out
}

func TestE2ERootHelpListsEveryCommand(t *testing.T) {
	t.Parallel()
	extras := []string{"gateway init", "gateway run", "node run", "node doctor", "node request-permissions", "version", "join", "up", "pair", "mcp install"}
	for _, args := range [][]string{{"--help"}, {"-h"}, {"help"}, {}} {
		out := mustHelpOutput(t, args...)
		for _, op := range client.Table() {
			if !bytes.Contains(out, []byte(op.Use)) {
				t.Fatalf("root help %v missing %q\n%s", args, op.Use, out)
			}
		}
		for _, extra := range extras {
			if !bytes.Contains(out, []byte(extra)) {
				t.Fatalf("root help %v missing %q\n%s", args, extra, out)
			}
		}
	}
}

func TestE2ELeafHelpHasSummariesAndParamHelp(t *testing.T) {
	t.Parallel()
	for _, op := range client.Table() {
		out := mustHelpOutput(t, append(strings.Split(op.Use, " "), "--help")...)
		if op.Summary == "" || !bytes.Contains(out, []byte(op.Summary)) {
			t.Fatalf("%s missing summary %q\n%s", op.Use, op.Summary, out)
		}
		for _, p := range op.Params {
			if p.Help == "" || !bytes.Contains(out, []byte(p.Help)) {
				t.Fatalf("%s missing param help %q\n%s", op.Use, p.Help, out)
			}
		}
		if op.Positional != "" && (op.PositionalHelp == "" || !bytes.Contains(out, []byte(op.PositionalHelp))) {
			t.Fatalf("%s missing positional help\n%s", op.Use, out)
		}
	}
}

func TestE2EFilePutFlagOrderAndExtraArg(t *testing.T) {
	t.Parallel()
	extra := runExpectFail(t, aruBin, "file", "put", "a.txt", "b.txt", "--lease", "L1", "--resource", "echo")
	if !bytes.Contains(extra, []byte("BAD_REQUEST")) {
		t.Fatalf("extra positional: %s", extra)
	}
	gwURL, admin, agent, nodeTok := setupE2E(t, 0)
	stop, _ := startNodeProc(t, gwURL, nodeTok, "mac1", t.TempDir())
	defer stop()
	waitCLIStatus(t, gwURL, admin, "mac1", "online")
	leaseRaw := runCLI(t, aruBin, "lease", "acquire", "--holder", "aru-test", "--device", "mac1", "--resource", "echo", "--gateway", gwURL, "--token", agent)
	var leaseOut struct {
		LeaseID string `json:"lease"`
	}
	if err := json.Unmarshal(leaseRaw, &leaseOut); err != nil || leaseOut.LeaseID == "" {
		t.Fatal(err, string(leaseRaw))
	}
	src := filepath.Join(t.TempDir(), "a.txt")
	if err := os.WriteFile(src, []byte("flag-order"), 0o600); err != nil {
		t.Fatal(err)
	}
	decode := func(raw []byte) (sha string, size int64) {
		t.Helper()
		var put struct {
			SHA256 string `json:"sha256"`
			Size   int64  `json:"size"`
		}
		if err := json.Unmarshal(raw, &put); err != nil || put.SHA256 == "" {
			t.Fatal(err, string(raw))
		}
		return put.SHA256, put.Size
	}
	sha1, n1 := decode(runCLI(t, aruBin, "file", "put", "--lease", leaseOut.LeaseID, src, "--resource", "echo", "--gateway", gwURL, "--token", agent))
	sha2, n2 := decode(runCLI(t, aruBin, "file", "put", src, "--lease", leaseOut.LeaseID, "--resource", "echo", "--gateway", gwURL, "--token", agent))
	if sha1 != sha2 || n1 != n2 {
		t.Fatalf("flag-first sha=%s size=%d positional-first sha=%s size=%d", sha1, n1, sha2, n2)
	}
}
