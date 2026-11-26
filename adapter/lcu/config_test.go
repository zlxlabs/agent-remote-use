package lcu

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zlxlabs/agent-remote-use/proto"
)

func TestLoadConfigAbsentDisablesAdapter(t *testing.T) {
	cfg, err := LoadConfig(t.TempDir())
	if err != nil || cfg != nil {
		t.Fatalf("missing lcu.json config=%v err=%v, want nil,nil", cfg, err)
	}
	cfg, err = LoadConfig("")
	if err != nil || cfg != nil {
		t.Fatalf("empty data directory config=%v err=%v, want nil,nil", cfg, err)
	}
}

func TestLoadConfigValidationTable(t *testing.T) {
	tests := []struct {
		name        string
		data        string
		wantErr     bool
		wantTimeout int
	}{
		{name: "required fields and default", data: `{"bin":"/opt/lcu","version":"0.15.0","app_approval":"session"}`, wantTimeout: DefaultTimeoutMS},
		{name: "custom values", data: `{"bin":"/opt/lcu","version":"0.15.0","app_approval":"always","deny_bundle_ids":["com.example.app"],"max_timeout_ms":30000}`, wantTimeout: 30000},
		{name: "relative binary", data: `{"bin":"lcu","version":"0.15.0","app_approval":"session"}`, wantErr: true},
		{name: "missing version", data: `{"bin":"/opt/lcu","app_approval":"session"}`, wantErr: true},
		{name: "missing policy", data: `{"bin":"/opt/lcu","version":"0.15.0"}`, wantErr: true},
		{name: "unknown policy", data: `{"bin":"/opt/lcu","version":"0.15.0","app_approval":"prompt"}`, wantErr: true},
		{name: "timeout over limit", data: `{"bin":"/opt/lcu","version":"0.15.0","app_approval":"cancel","max_timeout_ms":30001}`, wantErr: true},
		{name: "negative timeout", data: `{"bin":"/opt/lcu","version":"0.15.0","app_approval":"cancel","max_timeout_ms":-1}`, wantErr: true},
		{name: "zero timeout invalid when explicit", data: `{"bin":"/opt/lcu","version":"0.15.0","app_approval":"cancel","max_timeout_ms":0}`, wantErr: true},
		{name: "empty deny id", data: `{"bin":"/opt/lcu","version":"0.15.0","app_approval":"session","deny_bundle_ids":[""]}`, wantErr: true},
		{name: "unknown field", data: `{"bin":"/opt/lcu","version":"0.15.0","app_approval":"session","chrome":true}`, wantErr: true},
		{name: "trailing value", data: `{"bin":"/opt/lcu","version":"0.15.0","app_approval":"session"}{}`, wantErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, ConfigFile), []byte(tc.data), 0600); err != nil {
				t.Fatal(err)
			}
			cfg, err := LoadConfig(dir)
			if (err != nil) != tc.wantErr {
				t.Fatalf("LoadConfig error=%v wantErr=%v", err, tc.wantErr)
			}
			if err == nil && cfg.MaxTimeoutMS != tc.wantTimeout {
				t.Fatalf("MaxTimeoutMS=%d want=%d", cfg.MaxTimeoutMS, tc.wantTimeout)
			}
		})
	}
}

func TestLoadConfigUsesStrictJSONAndRequiredValues(t *testing.T) {
	dir := t.TempDir()
	writeConfig := func(value any) {
		t.Helper()
		b, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, ConfigFile), b, 0600); err != nil {
			t.Fatal(err)
		}
	}
	writeConfig(map[string]any{"bin": "/opt/lcu", "version": "0.15.0", "app_approval": "session", "max_timeout_ms": 1})
	cfg, err := LoadConfig(dir)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.MaxTimeoutMS != 1 {
		t.Fatalf("MaxTimeoutMS=%d want 1", cfg.MaxTimeoutMS)
	}
	writeConfig(map[string]any{"bin": "/opt/lcu", "version": " ", "app_approval": "session"})
	if _, err := LoadConfig(dir); err == nil {
		t.Fatal("blank version unexpectedly accepted")
	}
	writeConfig(map[string]any{"bin": "/opt/lcu", "version": "0.15.0", "app_approval": "session"})
	cfg, err = LoadConfig(dir)
	if err != nil || cfg.MaxTimeoutMS != DefaultTimeoutMS {
		t.Fatalf("omitted timeout config=%+v err=%v", cfg, err)
	}
	writeConfig(map[string]any{"bin": "/opt/lcu", "version": "0.15.0", "app_approval": "session", "max_timeout_ms": 0})
	if _, err := LoadConfig(dir); err == nil {
		t.Fatal("explicit zero max_timeout_ms unexpectedly accepted")
	}
}

func TestNewRejectsNonDarwinAndInvalidExecutable(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "lcu")
	if err := os.WriteFile(bin, []byte("not executable"), 0600); err != nil {
		t.Fatal(err)
	}
	cfg := Config{Bin: bin, Version: "0.15.0", AppApproval: "session"}
	if _, err := New(cfg, WithGOOS("linux"), WithHomeDir("/tmp"), WithVersionCheck(func(string, string) error { return nil })); !proto.Is(err, proto.TOOL_UNAVAILABLE) {
		t.Fatalf("non-darwin New error=%v want TOOL_UNAVAILABLE", err)
	}
	if _, err := New(cfg, WithGOOS("darwin"), WithHomeDir("/tmp"), WithVersionCheck(func(string, string) error { return nil })); err == nil {
		t.Fatal("non-executable binary unexpectedly accepted")
	}
}

func TestValidateSocketPath103ByteBoundary(t *testing.T) {
	suffix := filepath.FromSlash(skySocketSuffix)
	for _, tc := range []struct {
		name    string
		length  int
		wantErr bool
	}{
		{name: "exact maximum", length: maxSocketPath},
		{name: "over maximum", length: maxSocketPath + 1, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			homeLen := tc.length - len(suffix) - 1
			home := "/" + strings.Repeat("h", homeLen-1)
			gotLen := len([]byte(filepath.Join(home, suffix)))
			if gotLen != tc.length {
				t.Fatalf("test path length=%d want=%d", gotLen, tc.length)
			}
			err := validateSocketPath(home)
			if (err != nil) != tc.wantErr {
				t.Fatalf("validateSocketPath error=%v wantErr=%v", err, tc.wantErr)
			}
		})
	}
}
