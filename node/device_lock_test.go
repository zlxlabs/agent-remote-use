package node

import "testing"

func TestIsLockedWTS(t *testing.T) {
	cases := []struct {
		name         string
		state, flags uint32
		want         bool
	}{
		{"active lock", 0, 0, true},
		{"active unlock", 0, 1, false},
		{"disconnected lock flag", 4, 0, false},
		{"disconnected unlock flag", 4, 1, false},
	}
	for _, tc := range cases {
		if got := isLockedWTS(tc.state, tc.flags); got != tc.want {
			t.Errorf("%s: isLockedWTS(%d, %d) = %t, want %t", tc.name, tc.state, tc.flags, got, tc.want)
		}
	}
}

func TestParseConsoleLocked(t *testing.T) {
	cases := []struct {
		name, plist   string
		want, wantErr bool
	}{
		{"locked", `<plist version="1.0"><array><dict><key>IORegistryEntryName</key><string>Root</string><key>IOConsoleLocked</key><true/><key>kCGSSessionOnConsoleKey</key><true/></dict></array></plist>`, true, false},
		{"unlocked", `<plist version="1.0"><array><dict><key>IORegistryEntryName</key><string>Root</string><key>IOConsoleLocked</key><false/><key>kCGSSessionOnConsoleKey</key><true/></dict></array></plist>`, false, false},
		{"missing lock key", `<plist version="1.0"><array><dict><key>IORegistryEntryName</key><string>Root</string><key>kCGSSessionOnConsoleKey</key><true/></dict></array></plist>`, false, true},
	}
	for _, tc := range cases {
		got, err := parseConsoleLocked([]byte(tc.plist))
		if (err != nil) != tc.wantErr || got != tc.want {
			t.Errorf("%s: parseConsoleLocked() = %t, %v; want %t, error=%t", tc.name, got, err, tc.want, tc.wantErr)
		}
	}
}
