package hostsvc

import (
	"strings"
	"testing"
)

func TestStripWindowsFinalPrefixOnlyAcceptsDefinedPrefixes(t *testing.T) {
	if _, err := stripWindowsFinalPrefix(`\\.\C:\x\node.json`); err == nil ||
		!strings.Contains(err.Error(), "windows-install-identity-invalid") {
		t.Fatalf("device prefix must be rejected, got %v", err)
	}
	got, err := stripWindowsFinalPrefix(`\\?\C:\x\node.json`)
	if err != nil || got != `C:\x\node.json` {
		t.Fatalf("drive prefix strip = %q, %v", got, err)
	}
	got, err = stripWindowsFinalPrefix(`\\?\UNC\server\share\node.json`)
	if err != nil || got != `\\server\share\node.json` {
		t.Fatalf("UNC prefix strip = %q, %v", got, err)
	}
}
