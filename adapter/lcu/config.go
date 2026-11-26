package lcu

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/zlxlabs/agent-remote-use/proto"
)

const (
	ConfigFile       = "lcu.json"
	DefaultTimeoutMS = 20000
	MaxTimeoutMS     = 30000
	maxSocketPath    = 103
	skySocketSuffix  = "Library/Group Containers/2DC432GLL2.com.openai.sky.CUAService/IPC/computeruse.sock"
)

type Config struct {
	Bin           string   `json:"bin"`
	Version       string   `json:"version"`
	AppApproval   string   `json:"app_approval"`
	DenyBundleIDs []string `json:"deny_bundle_ids,omitempty"`
	MaxTimeoutMS  int      `json:"max_timeout_ms,omitempty"`
}

func LoadConfig(dataDir string) (*Config, error) {
	if dataDir == "" {
		return nil, nil
	}
	path := filepath.Join(dataDir, ConfigFile)
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("read %s: %w", ConfigFile, err)
	}
	var cfg Config
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&cfg); err != nil {
		return nil, proto.NewError(proto.BAD_REQUEST, "invalid lcu.json: "+err.Error())
	}
	if err := dec.Decode(new(any)); err != io.EOF {
		return nil, proto.NewError(proto.BAD_REQUEST, "invalid lcu.json: trailing JSON data")
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return nil, proto.NewError(proto.BAD_REQUEST, "invalid lcu.json: "+err.Error())
	}
	if rawTimeout, exists := fields["max_timeout_ms"]; exists {
		var timeout int
		if err := json.Unmarshal(rawTimeout, &timeout); err != nil || timeout == 0 {
			return nil, proto.NewError(proto.BAD_REQUEST, "max_timeout_ms must be an integer between 1 and 30000")
		}
	} else {
		cfg.MaxTimeoutMS = DefaultTimeoutMS
	}
	if err := validateConfig(cfg); err != nil {
		return nil, err
	}
	return &cfg, nil
}

func validateConfig(cfg Config) error {
	if !filepath.IsAbs(cfg.Bin) {
		return proto.NewError(proto.BAD_REQUEST, "lcu bin must be an absolute path")
	}
	if strings.TrimSpace(cfg.Version) == "" {
		return proto.NewError(proto.BAD_REQUEST, "lcu version is required")
	}
	switch cfg.AppApproval {
	case "session", "cancel", "always":
	default:
		return proto.NewError(proto.BAD_REQUEST, "app_approval must be session, cancel, or always")
	}
	if cfg.MaxTimeoutMS < 1 || cfg.MaxTimeoutMS > MaxTimeoutMS {
		return proto.NewError(proto.BAD_REQUEST, fmt.Sprintf("max_timeout_ms must be between 1 and %d", MaxTimeoutMS))
	}
	for _, id := range cfg.DenyBundleIDs {
		if strings.TrimSpace(id) == "" {
			return proto.NewError(proto.BAD_REQUEST, "deny_bundle_ids entries must not be empty")
		}
	}
	return nil
}

func normalizeConfig(cfg Config) (Config, error) {
	if cfg.MaxTimeoutMS == 0 {
		cfg.MaxTimeoutMS = DefaultTimeoutMS
	}
	if err := validateConfig(cfg); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

func validateSocketPath(home string) error {
	if home == "" {
		return proto.NewError(proto.BAD_REQUEST, "home directory is required to validate the macOS LCU socket")
	}
	path := filepath.Join(home, filepath.FromSlash(skySocketSuffix))
	if len([]byte(path)) > maxSocketPath {
		return proto.NewError(proto.BAD_REQUEST, fmt.Sprintf("LCU Sky socket path is %d bytes; maximum is %d", len([]byte(path)), maxSocketPath))
	}
	return nil
}
