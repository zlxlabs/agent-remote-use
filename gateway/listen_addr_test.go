package gateway

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zlxlabs/agent-remote-use/proto"
)

func TestRunRejectsImplicitListenHost(t *testing.T) {
	// 哨兵阻止回归版本卡在 Serve；正确实现必须在打开存储之前拒绝地址。
	t.Setenv("ARU_CALL_TIMEOUT", "invalid")
	for _, tc := range []struct {
		name       string
		plain, tls []string
	}{
		{"empty", []string{""}, nil},
		{"port only", []string{":0"}, nil},
		{"TLS port only", nil, []string{":0"}},
		{"mixed", []string{"127.0.0.1:0"}, []string{""}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := filepath.Join(t.TempDir(), "gateway")
			err := Run(tc.plain, tc.tls, data, 0, false)
			if !proto.Is(err, proto.BAD_REQUEST) || !strings.Contains(err.Error(), "non-empty host") {
				t.Fatalf("Run(%q, %q) = %v, want explicit listen host error", tc.plain, tc.tls, err)
			}
			if _, err := os.Stat(data); !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("invalid listen opened gateway storage: %v", err)
			}
		})
	}
}
