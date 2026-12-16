package fs

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

const ConfigFile = "fs.json"

type Config struct {
	Roots []string `json:"roots"`
}

// LoadConfig reads the human-owned filesystem policy. Only an absent file means
// no policy; a dangling link or an unreadable file must not widen access.
func LoadConfig(dataDir string) (*Config, error) {
	if dataDir == "" {
		return nil, nil
	}
	path := filepath.Join(dataDir, ConfigFile)
	b, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			if _, statErr := os.Lstat(path); os.IsNotExist(statErr) {
				return nil, nil
			} else if statErr != nil {
				return nil, fmt.Errorf("read %s: %w", path, statErr)
			}
		}
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	var cfg Config
	dec := json.NewDecoder(bytes.NewReader(b))
	open, err := dec.Token()
	if err != nil || open != json.Delim('{') {
		return nil, fmt.Errorf("%s must be an object containing exactly one roots key", path)
	}
	seen := false
	for dec.More() {
		start := dec.InputOffset()
		key, err := dec.Token()
		if err != nil {
			return nil, fmt.Errorf("decode %s: %w", path, err)
		}
		literal := strings.TrimSpace(string(b[start:dec.InputOffset()]))
		literal = strings.TrimSpace(strings.TrimPrefix(literal, ","))
		if key != "roots" || literal != `"roots"` || seen {
			return nil, fmt.Errorf("%s must contain exactly one roots key", path)
		}
		seen = true
		if err := dec.Decode(&cfg.Roots); err != nil {
			return nil, fmt.Errorf("decode %s: %w", path, err)
		}
	}
	if _, err := dec.Token(); err != nil {
		return nil, fmt.Errorf("decode %s: %w", path, err)
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return nil, fmt.Errorf("%s has trailing content", path)
	}
	if len(cfg.Roots) == 0 {
		return nil, fmt.Errorf("%s roots must not be empty", path)
	}
	for _, root := range cfg.Roots {
		if !filepath.IsAbs(root) {
			return nil, fmt.Errorf("%s roots must contain only absolute paths", path)
		}
	}
	return &cfg, nil
}
