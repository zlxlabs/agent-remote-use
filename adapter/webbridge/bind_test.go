package webbridge

import (
	"fmt"
	"os"
	"strings"
	"testing"
)

func TestCheckLoopbackBindingUsesOnlyExplicitNodeAddress(t *testing.T) {
	for _, tc := range []struct {
		name    string
		args    []string
		wantErr string
	}{
		{name: "ipv4 placeholder", args: []string{"run", "--addr", "127.0.0.1:{port}"}},
		{name: "ipv6 equals", args: []string{"run", "--addr=[::1]:10086"}},
		{name: "wildcard", args: []string{"run", "--addr", "0.0.0.0:{port}"}, wantErr: "upstream_bind_off_loopback address_class=unspecified"},
		{name: "private address", args: []string{"run", "--addr=10.0.0.2:10086"}, wantErr: "upstream_bind_off_loopback address_class=private"},
		{name: "address omitted", args: []string{"run"}, wantErr: "upstream_bind_address_unavailable address_class=unknown"},
		{name: "other option is not the bind contract", args: []string{"run", "--host", "127.0.0.1:10086"}, wantErr: "upstream_bind_address_unavailable address_class=unknown"},
		{name: "duplicate address", args: []string{"--addr", "127.0.0.1:1", "--addr", "[::1]:2"}, wantErr: "upstream_bind_address_unavailable"},
		{name: "malformed address", args: []string{"--addr", "127.0.0.1"}, wantErr: "upstream_bind_address_unavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := CheckLoopbackBinding(tc.args)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("CheckLoopbackBinding(%q)=%v, want success", tc.args, err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("CheckLoopbackBinding(%q)=%v, want error containing %q", tc.args, err, tc.wantErr)
			}
			if strings.Contains(err.Error(), "10.0.0.2") || strings.Contains(err.Error(), "0.0.0.0") {
				t.Fatalf("binding error leaked full address: %v", err)
			}
		})
	}
}

func TestStartRefusesExternalBindingBeforeLaunchingDaemon(t *testing.T) {
	marker := t.TempDir() + "/started"
	adapter, err := New(Config{DataDir: t.TempDir(), Profile: Profile{
		Name: "work", Command: "/bin/sh",
		Args: []string{"-c", fmt.Sprintf("touch %q", marker), "--addr", "0.0.0.0:{port}"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range []struct {
		name string
		call func() error
	}{
		{"Start", adapter.Start},
		{"Health", adapter.Health},
		{"Invoke", func() error { _, err := adapter.Invoke("invalid-action", nil); return err }},
	} {
		err := entry.call()
		if err == nil || !strings.Contains(err.Error(), "upstream_bind_off_loopback") {
			t.Fatalf("%s error=%v, want external binding rejection", entry.name, err)
		}
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("WebBridge process launched despite non-loopback bind contract")
	} else if !os.IsNotExist(err) {
		t.Fatalf("stat launch marker: %v", err)
	}
}

func webBridgeFakeArgs() []string {
	return []string{"-test.run=^TestWebBridgeFakeDaemonProcess$", "--", "--addr", "127.0.0.1:{port}"}
}
