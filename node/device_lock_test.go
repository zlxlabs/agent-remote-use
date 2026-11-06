package node

import (
	"encoding/binary"
	"testing"
)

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

func TestParseWTSInfoEx(t *testing.T) {
	sample := make([]byte, 232)
	binary.LittleEndian.PutUint32(sample[0:4], 1)
	binary.LittleEndian.PutUint32(sample[8:12], 1)
	binary.LittleEndian.PutUint32(sample[12:16], 4)
	binary.LittleEndian.PutUint32(sample[16:20], 0)
	wrongLevel := append([]byte(nil), sample...)
	binary.LittleEndian.PutUint32(wrongLevel[0:4], 0)
	wrongSession := append([]byte(nil), sample...)
	binary.LittleEndian.PutUint32(wrongSession[8:12], 2)
	cases := []struct {
		name                      string
		raw                       []byte
		sid, wantState, wantFlags uint32
		wantErr                   bool
	}{
		{"real layout", sample, 1, 4, 0, false},
		{"wrong level", wrongLevel, 1, 0, 0, true},
		{"wrong session id", wrongSession, 1, 0, 0, true},
		{"short buffer", sample[:19], 1, 0, 0, true},
	}
	for _, tc := range cases {
		state, flags, err := parseWTSInfoEx(tc.raw, tc.sid)
		if (err != nil) != tc.wantErr || state != tc.wantState || flags != tc.wantFlags {
			t.Errorf("%s: parseWTSInfoEx() = (%d, %d, %v), want (%d, %d, error=%t)", tc.name, state, flags, err, tc.wantState, tc.wantFlags, tc.wantErr)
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
