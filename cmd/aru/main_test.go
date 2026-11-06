package main

import (
	"testing"
)

func TestResolveNodeTokenPriority(t *testing.T) {
	cases := []struct {
		name      string
		flagToken string
		envToken  string
		want      string
	}{
		{name: "flag wins", flagToken: "flag-secret", envToken: "env-secret", want: "flag-secret"},
		{name: "environment fallback", envToken: "env-secret", want: "env-secret"},
		{name: "missing", want: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := resolveNodeToken(tc.flagToken, tc.envToken); got != tc.want {
				t.Fatalf("resolved token = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestRunNodeRequiresExplicitOrEnvironmentToken(t *testing.T) {
	t.Setenv("ARU_TOKEN", "")
	got := runNode([]string{"run", "--gateway", "http://127.0.0.1:1", "--device", "synthetic-device"})
	if got != 2 {
		t.Fatalf("exit code = %d, want 2 for missing token", got)
	}
}
