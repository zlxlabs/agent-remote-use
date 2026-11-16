package agentdevice

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zlxlabs/agent-remote-use/adapter/agentdevice/decl"
	"github.com/zlxlabs/agent-remote-use/proto"
)

func TestLoadConfig(t *testing.T) {
	dir := t.TempDir()
	write := func(t *testing.T, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, ConfigFile), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	okBody := `{"bin":"/opt/agent-device","state_dir":"/var/state","claims_dir":"/var/claims","targets":[{"resource":"ios-sim","platform":"ios","udid":"UDID1"}]}`

	t.Run("absent means not enabled", func(t *testing.T) {
		cfg, err := LoadConfig(t.TempDir())
		if err != nil || cfg != nil {
			t.Fatalf("cfg=%v err=%v", cfg, err)
		}
	})
	t.Run("ok", func(t *testing.T) {
		write(t, okBody)
		cfg, err := LoadConfig(dir)
		if err != nil {
			t.Fatal(err)
		}
		if cfg.Bin != "/opt/agent-device" || cfg.StateDir != "/var/state" || cfg.ClaimsDir != "/var/claims" {
			t.Fatalf("cfg=%+v", cfg)
		}
		if len(cfg.Targets) != 1 || cfg.Targets[0].Resource != decl.ResourceIOSSim ||
			cfg.Targets[0].Platform != platformIOS || cfg.Targets[0].Udid != "UDID1" {
			t.Fatalf("targets=%+v", cfg.Targets)
		}
	})
	t.Run("old single-device shape mentions targets", func(t *testing.T) {
		write(t, `{"bin":"/opt/agent-device","udid":"UDID1","state_dir":"/var/state","claims_dir":"/var/claims"}`)
		err := mustBadRequest(t, dir)
		if !strings.Contains(err.Error(), "targets") {
			t.Fatalf("err=%v want mention of targets", err)
		}
	})
	t.Run("platform android on ios-sim is rejected", func(t *testing.T) {
		write(t, `{"bin":"/opt/agent-device","state_dir":"/var/state","claims_dir":"/var/claims","targets":[{"resource":"ios-sim","platform":"android","serial":"EMU1"}]}`)
		err := mustBadRequest(t, dir)
		if !strings.Contains(err.Error(), "ios") {
			t.Fatalf("err=%v want ios platform pairing", err)
		}
	})
	t.Run("android-emu ok", func(t *testing.T) {
		write(t, `{"bin":"/opt/agent-device","state_dir":"/var/state","claims_dir":"/var/claims","targets":[{"resource":"android-emu","platform":"android","serial":"EMU1"}]}`)
		cfg, err := LoadConfig(dir)
		if err != nil {
			t.Fatal(err)
		}
		if len(cfg.Targets) != 1 || cfg.Targets[0].Serial != "EMU1" || cfg.Targets[0].Platform != platformAndroid {
			t.Fatalf("targets=%+v", cfg.Targets)
		}
	})
	t.Run("android-phone requires allowed_apps", func(t *testing.T) {
		write(t, `{"bin":"/opt/agent-device","state_dir":"/var/state","claims_dir":"/var/claims","targets":[{"resource":"android-phone","platform":"android","serial":"PHONE1"}]}`)
		err := mustBadRequest(t, dir)
		if !strings.Contains(err.Error(), "allowed_apps") {
			t.Fatalf("err=%v want allowed_apps", err)
		}
	})
	t.Run("android target must not have udid", func(t *testing.T) {
		write(t, `{"bin":"/opt/agent-device","state_dir":"/var/state","claims_dir":"/var/claims","targets":[{"resource":"android-emu","platform":"android","serial":"EMU1","udid":"U"}]}`)
		err := mustBadRequest(t, dir)
		if !strings.Contains(err.Error(), "udid") {
			t.Fatalf("err=%v want udid rejected", err)
		}
	})
	t.Run("android target missing serial", func(t *testing.T) {
		write(t, `{"bin":"/opt/agent-device","state_dir":"/var/state","claims_dir":"/var/claims","targets":[{"resource":"android-emu","platform":"android"}]}`)
		err := mustBadRequest(t, dir)
		if !strings.Contains(err.Error(), "serial") {
			t.Fatalf("err=%v want serial required", err)
		}
	})
	t.Run("android-phone ok", func(t *testing.T) {
		write(t, `{"bin":"/opt/agent-device","state_dir":"/var/state","claims_dir":"/var/claims","targets":[{"resource":"android-phone","platform":"android","serial":"PHONE1","allowed_apps":["com.android.settings"]}]}`)
		cfg, err := LoadConfig(dir)
		if err != nil {
			t.Fatal(err)
		}
		if len(cfg.Targets[0].AllowedApps) != 1 || cfg.Targets[0].AllowedApps[0] != "com.android.settings" {
			t.Fatalf("targets=%+v", cfg.Targets)
		}
	})
	t.Run("android-phone allowed_apps star-only ok", func(t *testing.T) {
		write(t, `{"bin":"/opt/agent-device","state_dir":"/var/state","claims_dir":"/var/claims","targets":[{"resource":"android-phone","platform":"android","serial":"PHONE1","allowed_apps":["*"]}]}`)
		cfg, err := LoadConfig(dir)
		if err != nil {
			t.Fatal(err)
		}
		if len(cfg.Targets[0].AllowedApps) != 1 || cfg.Targets[0].AllowedApps[0] != "*" {
			t.Fatalf("targets=%+v", cfg.Targets)
		}
	})
	t.Run("android-emu allowed_apps star-only ok", func(t *testing.T) {
		write(t, `{"bin":"/opt/agent-device","state_dir":"/var/state","claims_dir":"/var/claims","targets":[{"resource":"android-emu","platform":"android","serial":"EMU1","allowed_apps":["*"]}]}`)
		cfg, err := LoadConfig(dir)
		if err != nil {
			t.Fatal(err)
		}
		if len(cfg.Targets[0].AllowedApps) != 1 || cfg.Targets[0].AllowedApps[0] != "*" {
			t.Fatalf("targets=%+v", cfg.Targets)
		}
	})
	t.Run("android allowed_apps rejected shapes", func(t *testing.T) {
		prefix := `{"bin":"/opt/agent-device","state_dir":"/var/state","claims_dir":"/var/claims","targets":[{"resource":`
		suffix := `,"platform":"android","serial":"S","allowed_apps":`
		cases := []struct {
			name, resource, apps, want string
		}{
			{"phone star mixed", "android-phone", `["*","com.android.settings"]`, `must be the only entry`},
			{"phone empty string", "android-phone", `[""]`, "package name"},
			{"phone empty list", "android-phone", `[]`, "allowed_apps"},
			{"emu star mixed", "android-emu", `["*","com.android.settings"]`, `must be the only entry`},
		}
		for _, c := range cases {
			t.Run(c.name, func(t *testing.T) {
				write(t, prefix+`"`+c.resource+`"`+suffix+c.apps+`}]}`)
				err := mustBadRequest(t, dir)
				if !strings.Contains(err.Error(), c.want) {
					t.Fatalf("err=%v want %s", err, c.want)
				}
			})
		}
	})
	t.Run("duplicate resource", func(t *testing.T) {
		write(t, `{"bin":"/opt/agent-device","state_dir":"/var/state","claims_dir":"/var/claims","targets":[{"resource":"ios-sim","platform":"ios","udid":"A"},{"resource":"ios-sim","platform":"ios","udid":"B"}]}`)
		err := mustBadRequest(t, dir)
		if !strings.Contains(err.Error(), "duplicate") {
			t.Fatalf("err=%v want duplicate", err)
		}
	})
	t.Run("undeclared resource", func(t *testing.T) {
		write(t, `{"bin":"/opt/agent-device","state_dir":"/var/state","claims_dir":"/var/claims","targets":[{"resource":"not-a-resource","platform":"ios","udid":"A"}]}`)
		err := mustBadRequest(t, dir)
		if !strings.Contains(err.Error(), "not-a-resource") {
			t.Fatalf("err=%v want undeclared resource name", err)
		}
	})
	t.Run("ios must not have serial", func(t *testing.T) {
		write(t, `{"bin":"/opt/agent-device","state_dir":"/var/state","claims_dir":"/var/claims","targets":[{"resource":"ios-sim","platform":"ios","udid":"A","serial":"S"}]}`)
		if err := mustBadRequest(t, dir); !strings.Contains(err.Error(), "serial") {
			t.Fatalf("err=%v want serial rejected", err)
		}
	})
	t.Run("empty targets", func(t *testing.T) {
		write(t, `{"bin":"/opt/agent-device","state_dir":"/var/state","claims_dir":"/var/claims","targets":[]}`)
		if err := mustBadRequest(t, dir); !strings.Contains(err.Error(), "targets") {
			t.Fatalf("err=%v want targets", err)
		}
	})
	t.Run("unknown field", func(t *testing.T) {
		write(t, `{"bin":"/opt/agent-device","state_dir":"/var/state","claims_dir":"/var/claims","targets":[{"resource":"ios-sim","platform":"ios","udid":"A"}],"extra":true}`)
		mustBadRequest(t, dir)
	})
	t.Run("relative bin", func(t *testing.T) {
		write(t, `{"bin":"./agent-device","state_dir":"/var/state","claims_dir":"/var/claims","targets":[{"resource":"ios-sim","platform":"ios","udid":"A"}]}`)
		mustBadRequest(t, dir)
	})
	t.Run("trailing json", func(t *testing.T) {
		write(t, okBody+` {}`)
		mustBadRequest(t, dir)
	})
}

func mustBadRequest(t *testing.T, dir string) error {
	t.Helper()
	_, err := LoadConfig(dir)
	if !proto.Is(err, proto.BAD_REQUEST) {
		t.Fatalf("err=%v want BAD_REQUEST", err)
	}
	return err
}
