//go:build !windows

package ego

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	execdecl "github.com/zlxlabs/agent-remote-use/adapter/exec/decl"
)

func TestRunScriptPreservesOutputBytes(t *testing.T) {
	large := append(bytes.Repeat([]byte{'a'}, execdecl.StreamCap-1), []byte("测tail")...)
	binary := []byte{'b', 0xff, 'c'}
	for _, tc := range []struct {
		name                   string
		stdout, stderr         []byte
		outPreview, errPreview string
		outFile, errFile       bool
	}{
		{"stdout-split-stderr-binary", large, binary, string(large[:execdecl.StreamCap-1]), "", true, true},
		{"stdout-binary-stderr-split", binary, large, "", string(large[:execdecl.StreamCap-1]), true, true},
		{"short-text", []byte("hello\n"), []byte("warning\n"), "hello\n", "warning\n", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			out := filepath.Join(dir, "stdout")
			errout := filepath.Join(dir, "stderr")
			if err := os.WriteFile(out, tc.stdout, 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(errout, tc.stderr, 0o600); err != nil {
				t.Fatal(err)
			}
			t.Setenv("TEST_EGO_STDOUT", out)
			t.Setenv("TEST_EGO_STDERR", errout)
			cli := filepath.Join(dir, "cli")
			if err := os.WriteFile(cli, []byte("#!/bin/sh\ncat \"$TEST_EGO_STDOUT\"\ncat \"$TEST_EGO_STDERR\" >&2\n"), 0o700); err != nil {
				t.Fatal(err)
			}
			a, err := New(Config{DataDir: dir, Profile: Profile{Name: "work", App: cli, CLI: cli}})
			if err != nil {
				t.Fatal(err)
			}
			a.current = &instance{ready: true, tree: &controlledProcessTree{done: make(chan struct{})}}
			params, _ := json.Marshal(Params{Script: "test"})
			internal, _ := json.Marshal(Internal{Params: params, LeaseID: "L1", DispatchID: "D1"})
			got, err := a.Invoke("run_script", internal)
			if err != nil {
				t.Fatal(err)
			}
			if tc.name == "short-text" && string(got) != `{"stdout":"hello\n","stderr":"warning\n","exit_code":0,"stdout_bytes":6,"stderr_bytes":8}` {
				t.Errorf("short JSON = %s", got)
			}
			var result Result
			if err := json.Unmarshal(got, &result); err != nil {
				t.Fatal(err)
			}
			for _, stream := range []struct {
				name, preview, want, path, overflow string
				payload                             []byte
				file                                bool
				count                               int64
			}{
				{"stdout", result.Stdout, tc.outPreview, result.StdoutFile, result.StdoutOverflow, tc.stdout, tc.outFile, result.StdoutBytes},
				{"stderr", result.Stderr, tc.errPreview, result.StderrFile, result.StderrOverflow, tc.stderr, tc.errFile, result.StderrBytes},
			} {
				if !utf8.ValidString(stream.preview) || strings.Contains(stream.preview, "\ufffd") || stream.preview != stream.want {
					t.Errorf("%s preview invalid or incorrect (length %d, want %d)", stream.name, len(stream.preview), len(stream.want))
				}
				if stream.count != int64(len(stream.payload)) {
					t.Errorf("%s bytes=%d want %d", stream.name, stream.count, len(stream.payload))
				}
				if len(stream.payload) > execdecl.StreamCap {
					tail, err := os.ReadFile(stream.overflow)
					if err != nil || !bytes.Equal(tail, stream.payload[execdecl.StreamCap:]) {
						t.Errorf("%s overflow tail mismatch: %v", stream.name, err)
					}
				} else if stream.overflow != "" {
					t.Errorf("%s unexpected overflow %q", stream.name, stream.overflow)
				}
				if !stream.file {
					if stream.path != "" {
						t.Errorf("%s unexpected file %q", stream.name, stream.path)
					}
					continue
				}
				file, err := os.ReadFile(stream.path)
				if err != nil {
					t.Errorf("%s file %q: %v", stream.name, stream.path, err)
					continue
				}
				if len(file) != len(stream.payload) || sha256.Sum256(file) != sha256.Sum256(stream.payload) {
					t.Errorf("%s file length or hash mismatch: %d want %d", stream.name, len(file), len(stream.payload))
				}
			}
		})
	}
}
