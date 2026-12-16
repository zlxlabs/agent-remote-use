package fs

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
)

func TestLoadConfigStrict(t *testing.T) {
	root := t.TempDir()
	encoded, err := json.Marshal(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, content string
		valid         bool
	}{
		{"valid", `{"roots":["/allowed"]}`, true},
		{"null", `null`, false}, {"null roots", `{"roots":null}`, false},
		{"empty", `{"roots":[]}`, false}, {"missing", `{}`, false},
		{"relative", `{"roots":["relative"]}`, false}, {"null element", `{"roots":[null]}`, false},
		{"unknown", `{"roots":["/allowed"],"extra":true}`, false},
		{"trailing", `{"roots":["/allowed"]} {}`, false}, {"invalid", `{`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, ConfigFile), []byte(strings.ReplaceAll(tc.content, `"/allowed"`, string(encoded))), 0600); err != nil {
				t.Fatal(err)
			}
			cfg, err := LoadConfig(dir)
			if (err == nil) != tc.valid || (tc.valid && (cfg == nil || cfg.Roots[0] != root)) {
				t.Fatalf("cfg=%+v err=%v", cfg, err)
			}
		})
	}
	t.Run("dangling", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.Symlink(filepath.Join(dir, "absent"), filepath.Join(dir, ConfigFile)); err != nil {
			if runtime.GOOS == "windows" && (os.IsPermission(err) || errors.Is(err, syscall.Errno(1314))) {
				t.Skipf("symlink privilege unavailable: %v", err)
			}
			t.Fatal(err)
		}
		if _, err := LoadConfig(dir); err == nil {
			t.Fatal("dangling symlink accepted")
		}
	})
}
