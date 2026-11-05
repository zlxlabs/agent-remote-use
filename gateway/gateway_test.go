package gateway

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/zlxlabs/agent-remote-use/proto"
)

func TestRunRequiresListenAndDataDir(t *testing.T) {
	err := Run("", t.TempDir())
	if !proto.Is(err, proto.BAD_REQUEST) {
		t.Fatalf("missing listen: %v", err)
	}
	err = Run("127.0.0.1:0", "")
	if !proto.Is(err, proto.BAD_REQUEST) {
		t.Fatalf("missing data-dir: %v", err)
	}
}

func TestTokenNotStoredPlaintext(t *testing.T) {
	dir := t.TempDir()
	admin, err := Init(dir)
	if err != nil {
		t.Fatal(err)
	}
	if admin == "" {
		t.Fatal("empty admin token")
	}
	db := filepath.Join(dir, "aru.db")
	raw, err := os.ReadFile(db)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(raw, []byte(admin)) {
		t.Fatal("plaintext admin token present in sqlite file")
	}
	wal := filepath.Join(dir, "aru.db-wal")
	if b, err := os.ReadFile(wal); err == nil {
		if bytes.Contains(b, []byte(admin)) {
			t.Fatal("plaintext admin token present in wal")
		}
	}
}
