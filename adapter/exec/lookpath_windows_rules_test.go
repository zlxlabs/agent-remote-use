package exec

import (
	"reflect"
	"testing"
)

func TestWindowsPathCandidates(t *testing.T) {
	for _, tc := range []struct {
		name, ext string
		want      []string
	}{
		{"tool", "", []string{"tool.com", "tool.exe", "tool.bat", "tool.cmd"}},
		{"tool", "EXE;.CUSTOM;;bat", []string{"tool.exe", "tool.custom", "tool.bat"}},
		{"tool.CUSTOM", ".custom;.exe", []string{"tool.CUSTOM"}},
		{"tool.other", ".custom", []string{"tool.other", "tool.other.custom"}},
		{"tool", ";;", []string{"tool"}},
	} {
		if got := windowsPathCandidates(tc.name, tc.ext); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("candidates(%q, %q) = %v, want %v", tc.name, tc.ext, got, tc.want)
		}
	}
}

func TestBareCommandName(t *testing.T) {
	for _, tc := range []struct {
		name    string
		windows bool
		want    bool
	}{
		{"tool", true, true}, {`C:tool`, true, false}, {`C:\tool`, true, false},
		{`dir\tool`, true, false}, {"dir/tool", true, false},
		{"C:tool", false, true}, {`dir\tool`, false, true}, {"dir/tool", false, false},
	} {
		if got := bareCommandName(tc.name, tc.windows); got != tc.want {
			t.Errorf("bareCommandName(%q, %t) = %t, want %t", tc.name, tc.windows, got, tc.want)
		}
	}
}
