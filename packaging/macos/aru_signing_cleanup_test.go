package macos_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func assertSigningRecoveryAndLock(t *testing.T, home string, originals []string) {
	t.Helper()
	list, err := os.ReadFile(filepath.Join(home, "keychain-list"))
	if err != nil {
		t.Fatal(err)
	}
	if string(list) != strings.Join(originals, "\n")+"\n" {
		t.Fatalf("keychain list after ordinary failure = %q, want %q", list, originals)
	}
	argv, err := os.ReadFile(filepath.Join(home, "security.argv"))
	if err != nil {
		t.Fatal(err)
	}
	wantRestore := "list-keychains\t-d\tuser\t-s\t" + strings.Join(originals, "\t") + "\n"
	restoreAt := strings.Index(string(argv), wantRestore)
	lock := "lock-keychain\t" + filepath.Join(home, ".aru-signing", "signing.keychain-db") + "\n"
	lockAt := strings.Index(string(argv), lock)
	if restoreAt < 0 || lockAt < restoreAt {
		t.Fatalf("actual security argv must restore exactly before locking; restore=%d lock=%d argv:\n%s", restoreAt, lockAt, argv)
	}
}

func TestInstallOrdinaryCopyFailureRestoresAndLocks(t *testing.T) {
	requireZsh(t)
	if _, err := os.Stat("/dev/full"); err != nil {
		t.Fatal("Linux /dev/full is required for a real cp ENOSPC failure")
	}
	home := t.TempDir()
	prepareExistingSigningIdentity(t, home)
	bin := writeSigningCommandStubs(t, home)
	installBin := filepath.Join(home, ".aru-signing", "bin")
	if err := os.MkdirAll(installBin, 0o700); err != nil {
		t.Fatal(err)
	}
	old := map[string][]byte{"aru-node": []byte("old aru"), "agent-desktop": []byte("old desktop")}
	for name, data := range old {
		if err := os.WriteFile(filepath.Join(installBin, name), data, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	aruSrc, desktopSrc := filepath.Join(home, "new-aru"), filepath.Join(home, "new-desktop")
	for path, data := range map[string][]byte{aruSrc: []byte("new aru"), desktopSrc: []byte("new desktop")} {
		if err := os.WriteFile(path, data, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("/dev/full", filepath.Join(installBin, "aru-node.new")); err != nil {
		t.Fatal(err)
	}
	_, stderr, err := runSigningScript(t, home, bin, nil, "install", aruSrc, desktopSrc)
	exitErr, ok := err.(*exec.ExitError)
	if !ok || exitErr.ExitCode() != 1 {
		t.Fatalf("real cp failure exit = %v, want 1; stderr=%s", err, stderr)
	}
	codesign, err := os.ReadFile(filepath.Join(home, "codesign.argv"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(codesign), "CALL\n--verify\n") {
		t.Fatalf("install ordinary failure occurred before the successful probe: %s", codesign)
	}
	originals := []string{filepath.Join(home, "original.keychain-db")}
	assertSigningRecoveryAndLock(t, home, originals)
	for name, data := range old {
		got, err := os.ReadFile(filepath.Join(installBin, name))
		if err != nil || string(got) != string(data) {
			t.Fatalf("install changed old %s after cp failure: got=%q err=%v", name, got, err)
		}
	}
}

func TestSetupOrdinaryTrustFailureRestoresLocksAndCleansTemps(t *testing.T) {
	requireZsh(t)
	home := t.TempDir()
	bin := writeSigningCommandStubs(t, home)
	_, stderr, err := runSigningScript(t, home, bin, []string{"SECURITY_TRUST_EXIT=7"}, "setup")
	exitErr, ok := err.(*exec.ExitError)
	if !ok || exitErr.ExitCode() != 7 {
		t.Fatalf("add-trusted-cert failure exit = %v, want original status 7; stderr=%s", err, stderr)
	}
	assertSigningRecoveryAndLock(t, home, []string{filepath.Join(home, "original.keychain-db")})
	security, err := os.ReadFile(filepath.Join(home, "security.argv"))
	if err != nil || !strings.Contains(string(security), "add-trusted-cert\t-r\ttrustRoot\t-p\tcodeSign\t"+filepath.Join(home, ".aru-signing", "cert.pem")) {
		t.Fatalf("setup did not send the real trust argv before failure: %s (%v)", security, err)
	}
	for _, name := range []string{"key.pem", "signing.p12", "openssl.cnf"} {
		if _, err := os.Stat(filepath.Join(home, ".aru-signing", name)); !os.IsNotExist(err) {
			t.Fatalf("setup retained temporary signing file %s after trust failure: %v", name, err)
		}
	}
}
