package main

import (
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestControlCandidateIPv4sFiltersVirtualBridgeInterfaces(t *testing.T) {
	unsetEnvironment(t, upCandidateEnv)
	cases := []struct {
		name       string
		interfaces []controlInterfaceAddresses
		tailscale  []netip.Addr
		want       []string
	}{
		{
			name: "private interfaces keep tailscale first and exclude virtual bridges",
			interfaces: []controlInterfaceAddresses{
				{name: "docker0", addresses: []string{"172.17.0.1/16"}},
				{name: "br-xxxx", addresses: []string{"172.18.0.1/16"}},
				{name: "veth1", addresses: []string{"172.19.0.1/16"}},
				{name: "virbr0", addresses: []string{"192.168.122.1/24"}},
				{name: "cni0", addresses: []string{"10.88.0.1/16"}},
				{name: "flannel.1", addresses: []string{"10.244.0.1/24"}},
				{name: "cali1234", addresses: []string{"10.0.0.1/32"}},
				{name: "vmnet1", addresses: []string{"192.168.100.1/24"}},
				{name: "vboxnet0", addresses: []string{"192.168.56.1/24"}},
				{name: "podman0", addresses: []string{"10.89.0.1/16"}},
				{name: "lxcbr0", addresses: []string{"10.0.3.1/24"}},
				{name: "lxdbr0", addresses: []string{"10.0.4.1/24"}},
				{name: "bridge100", addresses: []string{"192.168.64.1/24"}},
				{name: "en0", addresses: []string{"203.0.113.10/24"}},
				{name: "eth0", addresses: []string{"192.168.1.10/24"}},
				{name: "tailscale0", addresses: []string{"100.64.0.10/32"}},
			},
			tailscale: []netip.Addr{netip.MustParseAddr("100.64.0.10")},
			want:      []string{"100.64.0.10", "192.168.1.10"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := controlCandidateIPv4sWith(tc.tailscale, func() ([]controlInterfaceAddresses, error) {
				return tc.interfaces, nil
			})
			if err != nil {
				t.Fatal(err)
			}
			gotStrings := make([]string, 0, len(got))
			for _, ip := range got {
				gotStrings = append(gotStrings, ip.String())
			}
			if !slices.Equal(gotStrings, tc.want) {
				t.Fatalf("candidate IPv4s = %v, want %v", gotStrings, tc.want)
			}
		})
	}
}

func TestControlCandidateIPv4sOnlyVirtualInterfacesReturnsNoAddressError(t *testing.T) {
	unsetEnvironment(t, upCandidateEnv)
	got, err := controlCandidateIPv4sWith(nil, func() ([]controlInterfaceAddresses, error) {
		return []controlInterfaceAddresses{
			{name: "docker0", addresses: []string{"not-an-address"}},
			{name: "bridge100", addresses: []string{"172.17.0.1/16"}},
		}, nil
	})
	if err == nil || !strings.Contains(err.Error(), "no Tailscale or RFC1918 IPv4 address found") {
		t.Fatalf("candidate IPv4s = %v, error = %v; want existing no-address error", got, err)
	}
}

func TestControlCandidateIPv4sExplicitOverrideKeepsVirtualBridgeAddress(t *testing.T) {
	t.Setenv(upCandidateEnv, "172.17.0.1")
	called := false
	got, err := controlCandidateIPv4sWith(nil, func() ([]controlInterfaceAddresses, error) {
		called = true
		return nil, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if called || len(got) != 1 || got[0] != netip.MustParseAddr("172.17.0.1") {
		t.Fatalf("explicit override = %v, enumerator called = %v; want [172.17.0.1], not enumerated", got, called)
	}
}

func TestRunUpWritesListenFileWithoutVirtualBridgeAddresses(t *testing.T) {
	unsetEnvironment(t, upCandidateEnv)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	dataDir := filepath.Join(t.TempDir(), "gateway")
	candidates := func() ([]netip.Addr, error) {
		return controlCandidateIPv4sWith([]netip.Addr{netip.MustParseAddr("100.64.0.10")}, func() ([]controlInterfaceAddresses, error) {
			return []controlInterfaceAddresses{
				{name: "tailscale0", addresses: []string{"100.64.0.10/32"}},
				{name: "eth0", addresses: []string{"192.168.1.10/24"}},
				{name: "docker0", addresses: []string{"172.17.0.1/16"}},
				{name: "br-abc", addresses: []string{"172.18.0.1/16"}},
				{name: "veth1", addresses: []string{"172.19.0.1/16"}},
				{name: "bridge100", addresses: []string{"192.168.64.1/24"}},
			}, nil
		})
	}
	if code := runUpWith([]string{"--data-dir", dataDir, "--port", "8443"}, candidates); code != 0 {
		t.Fatalf("aru up returned %d", code)
	}
	listenBytes, err := os.ReadFile(filepath.Join(dataDir, "listen.json"))
	if err != nil {
		t.Fatal(err)
	}
	want := "{\"listen\":[\"100.64.0.10:8443\",\"192.168.1.10:8443\"],\"addrs\":[\"https://100.64.0.10:8443\",\"https://192.168.1.10:8443\"]}\n"
	if string(listenBytes) != want {
		t.Fatalf("listen.json bytes = %q, want %q", listenBytes, want)
	}
}

func unsetEnvironment(t *testing.T, key string) {
	t.Helper()
	oldValue, hadValue := os.LookupEnv(key)
	if err := os.Unsetenv(key); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if hadValue {
			if err := os.Setenv(key, oldValue); err != nil {
				t.Error(err)
			}
			return
		}
		if err := os.Unsetenv(key); err != nil {
			t.Error(err)
		}
	})
}
