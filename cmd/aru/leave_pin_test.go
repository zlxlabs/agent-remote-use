package main

import (
	"bytes"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/zlxlabs/agent-remote-use/node"
	"github.com/zlxlabs/agent-remote-use/proto"
)

func TestLeavePinMismatchPreservesLocalInstallation(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()

	for _, tc := range []struct {
		name, goos string
		presealed  bool
	}{
		{name: "linux", goos: "linux"},
		{name: "windows", goos: "windows"},
		{name: "windows_already_sealed", goos: "windows", presealed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, home := t.TempDir(), t.TempDir()
			if err := node.WriteNodeConfig(dir, node.NodeConfigFile{
				Gateway: server.URL, GatewayPin: "sha256:" + strings.Repeat("0", 64), Device: "device-a",
			}, "node-secret"); err != nil {
				t.Fatal(err)
			}
			config := filepath.Join(dir, node.NodeConfigFilename)
			tokenPath := filepath.Join(dir, node.NodeTokenFilename)
			sealedPath := tokenPath + node.NodeTokenLeavingSuffix
			presentToken, absentToken := tokenPath, sealedPath
			if tc.presealed {
				if err := os.Rename(tokenPath, sealedPath); err != nil {
					t.Fatal(err)
				}
				presentToken, absentToken = sealedPath, tokenPath
			}
			paths := []string{config, presentToken}
			linux := &leaveTestRunner{}
			windows := &leaveTestTaskRunner{owned: utf16TaskForTest(config), ownedSet: true}
			deps := newLeaveDeps()
			deps.goos = tc.goos
			deps.home = func() (string, error) { return home, nil }
			if tc.goos == "windows" {
				deps.runner = windows
			} else {
				deps.runner = linux
				paths = append(paths, installLeaveTestService(t, "linux", home, config))
			}
			before := make(map[string][]byte)
			for _, path := range paths {
				raw, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				before[path] = raw
			}

			var removeErr error
			var attempts int
			deps.remove = func(gateway, pin, token string) error {
				attempts++
				removeErr = leaveRemoteRemove(gateway, pin, token)
				return removeErr
			}
			var stdout, stderr strings.Builder
			if code := runLeaveWithDeps([]string{"--config", config}, deps, &stdout, &stderr); code != 1 {
				t.Errorf("exit=%d, want 1; stderr=%q", code, stderr.String())
			}
			var urlErr *url.Error
			if attempts != 1 || !proto.Is(removeErr, proto.GATEWAY_PIN_MISMATCH) || !errors.As(removeErr, &urlErr) {
				t.Fatalf("leave attempts=%d, error=%T %v; want one *url.Error wrapping GATEWAY_PIN_MISMATCH", attempts, removeErr, removeErr)
			}
			if !strings.EqualFold(urlErr.Op, http.MethodPost) || urlErr.URL != server.URL+"/v1/node/leave" {
				t.Errorf("failed HTTP request=%s %s, want POST /v1/node/leave on test server", urlErr.Op, urlErr.URL)
			}
			if requests.Load() != 0 {
				t.Error("leave request reached the HTTP handler despite the mismatched pin")
			}
			if leaveGatewayUnreachable(removeErr) {
				t.Error("TLS pin mismatch classified as gateway unreachable")
			}
			if !strings.Contains(stderr.String(), proto.GATEWAY_PIN_MISMATCH) || strings.Contains(stderr.String(), "控制端补偿命令") {
				t.Errorf("stderr=%q, want pin mismatch without offline removal advice", stderr.String())
			}
			if len(linux.calls) != 0 || windows.saw("/End /TN") || windows.saw("/Delete /F /TN") {
				t.Errorf("service stop or uninstall attempted: linux=%v windows=%v", linux.calls, windows.calls)
			}
			for _, path := range paths {
				raw, err := os.ReadFile(path)
				if err != nil || !bytes.Equal(raw, before[path]) {
					t.Errorf("%s not preserved byte for byte: read error=%v", filepath.Base(path), err)
				}
			}
			if _, err := os.Stat(absentToken); !os.IsNotExist(err) {
				t.Errorf("unexpected %s after rejection: stat error=%v", filepath.Base(absentToken), err)
			}
		})
	}
}
