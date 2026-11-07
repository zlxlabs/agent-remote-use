package macos_test

import (
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestParseKeychainList(t *testing.T) {
	if _, err := exec.LookPath("zsh"); err != nil {
		t.Skip("zsh not found; skip parse_keychain_list (CI golang image has no zsh)")
	}
	_, thisFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed")
	}
	dir := filepath.Dir(thisFile)
	cases := []struct {
		name, input, want string
	}{
		{
			name:  "one",
			input: "    \"/Users/user/Library/Keychains/login.keychain-db\"\n",
			want:  "/Users/user/Library/Keychains/login.keychain-db\n",
		},
		{
			name: "two",
			input: "    \"/Users/user/Library/Keychains/login.keychain-db\"\n" +
				"    \"/Library/Keychains/System.keychain\"\n",
			want: "/Users/user/Library/Keychains/login.keychain-db\n/Library/Keychains/System.keychain\n",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cmd := exec.Command("zsh", "-c", `source ./aru-signing.zsh && parse_keychain_list`)
			cmd.Dir = dir
			cmd.Stdin = strings.NewReader(tc.input)
			out, err := cmd.Output()
			if err != nil {
				if ee, ok := err.(*exec.ExitError); ok {
					t.Fatalf("parse_keychain_list exit=%d stderr=%s stdout=%q", ee.ExitCode(), ee.Stderr, out)
				}
				t.Fatal(err)
			}
			got := string(out)
			if got != tc.want {
				t.Fatalf("parsed %q, want %q", got, tc.want)
			}
			for _, line := range strings.Split(strings.TrimSuffix(got, "\n"), "\n") {
				if strings.Contains(line, `"`) || strings.HasPrefix(line, " ") {
					t.Fatalf("path still has quotes or leading space: %q", line)
				}
			}
		})
	}
}
