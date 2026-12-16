package macos_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestParseKeychainList(t *testing.T) {
	if _, err := exec.LookPath("zsh"); err != nil {
		t.Skip("zsh not found; skip parse_keychain_list (CI golang image has no zsh)")
	}
	_, thisFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed")
	}
	dir := filepath.Dir(thisFile)
	cases := []struct {
		name, input, want string
	}{
		{
			name:  "one",
			input: "    \"/Users/user/Library/Keychains/login.keychain-db\"\n",
			want:  "/Users/user/Library/Keychains/login.keychain-db\n",
		},
		{
			name: "two",
			input: "    \"/Users/user/Library/Keychains/login.keychain-db\"\n" +
				"    \"/Library/Keychains/System.keychain\"\n",
			want: "/Users/user/Library/Keychains/login.keychain-db\n/Library/Keychains/System.keychain\n",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cmd := exec.Command("zsh", "-c", `source ./aru-signing.zsh && parse_keychain_list`)
			cmd.Dir = dir
			cmd.Stdin = strings.NewReader(tc.input)
			out, err := cmd.Output()
			if err != nil {
				if ee, ok := err.(*exec.ExitError); ok {
					t.Fatalf("parse_keychain_list exit=%d stderr=%s stdout=%q", ee.ExitCode(), ee.Stderr, out)
				}
				t.Fatal(err)
			}
			got := string(out)
			if got != tc.want {
				t.Fatalf("parsed %q, want %q", got, tc.want)
			}
			for _, line := range strings.Split(strings.TrimSuffix(got, "\n"), "\n") {
				if strings.Contains(line, `"`) || strings.HasPrefix(line, " ") {
					t.Fatalf("path still has quotes or leading space: %q", line)
				}
			}
		})
	}
}

func packagingDir(t *testing.T) string {
	t.Helper()
	_, thisFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed")
	}
	return filepath.Dir(thisFile)
}

func signingScript(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(packagingDir(t), "aru-signing.zsh"))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func setupOpenSSLConfig(t *testing.T) string {
	t.Helper()
	const marker = "cat > \"$cnf\" <<'EOF'\n"
	body := signingScript(t)
	i := strings.Index(body, marker)
	if i < 0 {
		t.Fatal("aru-signing.zsh has no openssl.cnf heredoc")
	}
	rest := body[i+len(marker):]
	end := strings.Index(rest, "\nEOF\n")
	if end < 0 {
		t.Fatal("openssl.cnf heredoc is not closed")
	}
	return rest[:end]
}

func requireOpenSSL(t *testing.T) string {
	t.Helper()
	for _, bin := range []string{"/usr/bin/openssl", "openssl"} {
		if path, err := exec.LookPath(bin); err == nil {
			return path
		}
		if _, err := os.Stat(bin); err == nil {
			return bin
		}
	}
	t.Skip("openssl not found")
	return ""
}

func requireBash(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash not found")
	}
}

func writeExecutable(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
}

func makeCert(t *testing.T, openssl, cnf, out string) {
	t.Helper()
	key := out + ".key"
	cmd := exec.Command(openssl, "req", "-new", "-x509", "-days", "1", "-nodes",
		"-config", cnf, "-keyout", key, "-out", out)
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("openssl req: %v\n%s", err, b)
	}
}

func extractFunc(t *testing.T, src, name string) string {
	t.Helper()
	sig := name + "() {"
	i := strings.Index(src, sig)
	if i < 0 {
		t.Fatalf("function %s not found", name)
	}
	depth := 0
	for j := i; j < len(src); j++ {
		switch src[j] {
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return src[i : j+1]
			}
		}
	}
	t.Fatalf("function %s is not closed", name)
	return ""
}

func runExtracted(t *testing.T, home, extra string, extraEnv, funcs []string) (stdout, stderr string, err error) {
	t.Helper()
	requireBash(t)
	src := signingScript(t)
	var b strings.Builder
	b.WriteString("set -euo pipefail\n")
	b.WriteString("SIGN_DIR=\"$HOME/.aru-signing\"\n")
	b.WriteString("CERT=\"$SIGN_DIR/cert.pem\"\n")
	b.WriteString("KEYCHAIN=\"$SIGN_DIR/signing.keychain-db\"\n")
	b.WriteString("PASSFILE=\"$SIGN_DIR/keychain.pass\"\n")
	for _, name := range funcs {
		b.WriteString(extractFunc(t, src, name))
		b.WriteByte('\n')
	}
	b.WriteString(extra)
	b.WriteByte('\n')
	harness := filepath.Join(t.TempDir(), "harness.sh")
	if err := os.WriteFile(harness, []byte(b.String()), 0o700); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("bash", harness)
	cmd.Env = append(append([]string{
		"HOME=" + home,
		"PATH=" + os.Getenv("PATH"),
	}, extraEnv...), "TERM=dumb")
	var outBuf, errBuf strings.Builder
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	runErr := cmd.Run()
	return outBuf.String(), errBuf.String(), runErr
}

func TestSetupOpenSSLConfigHasCodeSigningExtensions(t *testing.T) {
	cnf := setupOpenSSLConfig(t)
	for _, line := range []string{
		"basicConstraints=critical,CA:FALSE",
		"keyUsage=critical,digitalSignature",
		"extendedKeyUsage=critical,codeSigning",
	} {
		if !strings.Contains(cnf, line) {
			t.Fatalf("openssl.cnf heredoc missing %q:\n%s", line, cnf)
		}
	}
	openssl := requireOpenSSL(t)
	dir := t.TempDir()
	cnfPath := filepath.Join(dir, "openssl.cnf")
	if err := os.WriteFile(cnfPath, []byte(cnf+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cert := filepath.Join(dir, "cert.pem")
	makeCert(t, openssl, cnfPath, cert)
	cmd := exec.Command(openssl, "x509", "-in", cert, "-noout", "-text")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("openssl x509: %v\n%s", err, out)
	}
	text := string(out)
	if !strings.Contains(text, "CA:FALSE") && !strings.Contains(text, "CA: FALSE") {
		t.Fatalf("generated cert missing basicConstraints CA:FALSE:\n%s", text)
	}
	if !strings.Contains(strings.ToLower(text), "digital signature") {
		t.Fatalf("generated cert missing keyUsage digitalSignature:\n%s", text)
	}
	if !strings.Contains(strings.ToLower(text), "code signing") {
		t.Fatalf("generated cert missing extendedKeyUsage codeSigning:\n%s", text)
	}
}

func TestIdentityValidRejectsInvalidKeyUsage(t *testing.T) {
	requireBash(t)
	// Shape from docs/sessions/261116-mba-onboard/deploy-deltas.md §1:
	// find-identity still prints "N valid identities found" plus
	// "Invalid Key Usage for policy".
	const prefix = "Policy: Code Signing\n  Matching identities\n  1) 0123456789ABCDEF0123456789ABCDEF01234567 \"aru local code signing\"\n"
	const found = "     1 valid identities found\n"
	for _, tc := range []struct {
		name, stdout string
		wantErr      bool
	}{
		{name: "invalid-key-usage", stdout: prefix + "     Invalid Key Usage for policy: Code Signing\n" + found, wantErr: true},
		{name: "clean", stdout: prefix + found, wantErr: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			signDir := filepath.Join(home, ".aru-signing")
			if err := os.MkdirAll(signDir, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(signDir, "signing.keychain-db"), []byte("kc"), 0o600); err != nil {
				t.Fatal(err)
			}
			bin := filepath.Join(t.TempDir(), "bin")
			writeExecutable(t, filepath.Join(bin, "security"), "#!/bin/sh\nif [ \"$1\" = find-identity ]; then\ncat <<'EOF'\n"+tc.stdout+"EOF\nexit 0\nfi\necho unexpected >&2\nexit 1\n")
			_, _, err := runExtracted(t, home, "identity_valid", []string{"PATH=" + bin + string(os.PathListSeparator) + os.Getenv("PATH")}, []string{"identity_valid"})
			if tc.wantErr && err == nil {
				t.Fatal("identity_valid must fail when find-identity reports Invalid Key Usage")
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("identity_valid must accept find-identity without Invalid Key Usage: %v", err)
			}
		})
	}
}

func TestIdentityValidLargeOutputPreservesInvalidKeyUsageDecision(t *testing.T) {
	requireBash(t)
	for _, tc := range []struct {
		name, prefix string
		invalid      bool
	}{
		{name: "invalid-key-usage", prefix: "Invalid Key Usage for policy: Code Signing\n     1 valid identities found\n", invalid: true},
		{name: "clean", prefix: "     1 valid identities found\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			signDir := filepath.Join(home, ".aru-signing")
			if err := os.MkdirAll(signDir, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(signDir, "signing.keychain-db"), []byte("kc"), 0o600); err != nil {
				t.Fatal(err)
			}
			bin := filepath.Join(t.TempDir(), "bin")
			line := ""
			if tc.invalid {
				line = "'Invalid Key Usage for policy: Code Signing' "
			}
			stub := "#!/bin/sh\nif [ \"$1\" = find-identity ]; then\n{\nprintf '%s\\n' " + line + "'     1 valid identities found'\ni=0\nwhile [ \"$i\" -lt 1024 ]; do\n  printf '%0256d\\n' 0\n  i=$((i + 1))\ndone\n} | tee \"$HOME/security-output\"\nexit 0\nfi\nexit 1\n"
			writeExecutable(t, filepath.Join(bin, "security"), stub)
			_, _, err := runExtracted(t, home, "identity_valid", []string{"PATH=" + bin + string(os.PathListSeparator) + os.Getenv("PATH")}, []string{"identity_valid"})
			if tc.invalid && err == nil {
				t.Fatal("identity_valid must reject Invalid Key Usage after the producer's large output")
			}
			if !tc.invalid && err != nil {
				t.Fatalf("identity_valid must accept a clean identity after the producer's large output: %v", err)
			}
			payload, err := os.ReadFile(filepath.Join(home, "security-output"))
			if err != nil {
				t.Fatal(err)
			}
			filler := strings.Repeat(strings.Repeat("0", 256)+"\n", 1024)
			if len(payload) <= 256*1024 || string(payload) != tc.prefix+filler {
				t.Fatalf("security producer emitted %d bytes, want exact prefix plus 1024 256-byte filler lines", len(payload))
			}
		})
	}
}

func TestCertHasCodeSigningExtensionsLargeOpenSSLOutput(t *testing.T) {
	requireBash(t)
	const openssl = "/usr/bin/openssl"
	if _, err := os.Stat(openssl); err != nil {
		t.Skip("/usr/bin/openssl not found; cert_has_code_signing_extensions uses this fixed path")
	}
	home := t.TempDir()
	signDir := filepath.Join(home, ".aru-signing")
	if err := os.MkdirAll(signDir, 0o700); err != nil {
		t.Fatal(err)
	}
	cnf := setupOpenSSLConfig(t) + "\n1.2.3.4=DER:04:83:04:00:00:" + strings.TrimSuffix(strings.Repeat("00:", 256*1024), ":") + "\n"
	cnfPath := filepath.Join(t.TempDir(), "large.cnf")
	if err := os.WriteFile(cnfPath, []byte(cnf), 0o600); err != nil {
		t.Fatal(err)
	}
	cert := filepath.Join(signDir, "cert.pem")
	makeCert(t, openssl, cnfPath, cert)
	producer := exec.Command(openssl, "x509", "-in", cert, "-noout", "-text")
	text, err := producer.CombinedOutput()
	if err != nil {
		t.Fatalf("openssl x509: %v", err)
	}
	ca, digital, padding := strings.Index(string(text), "CA:FALSE"), strings.Index(string(text), "Digital Signature"), strings.Index(string(text), "1.2.3.4")
	if len(text) <= 256*1024 || ca < 0 || digital < 0 || padding <= digital {
		t.Fatalf("openssl producer did not emit matching extensions before >256KB trailing output: bytes=%d CA=%d digital=%d padding=%d", len(text), ca, digital, padding)
	}
	_, _, err = runExtracted(t, home, "cert_has_code_signing_extensions", nil, []string{"cert_has_code_signing_extensions"})
	if err != nil {
		t.Fatalf("cert_has_code_signing_extensions rejected the valid certificate with large OpenSSL output: %v", err)
	}
}

// cert_has_code_signing_extensions used to declare `local path=`, and zsh ties
// lowercase path to the PATH array, so grep vanished inside the function
// ("command not found: grep") whenever cert.pem already existed. Regression:
// load the real script under zsh (bash does not bind path to PATH, so the
// extracted-function harness cannot catch this) and call the function on an
// existing cert carrying CA:FALSE + digitalSignature.
func TestCertHasCodeSigningExtensionsInRealZsh(t *testing.T) {
	if _, err := exec.LookPath("zsh"); err != nil {
		t.Skip("zsh not found; skip cert_has_code_signing_extensions regression (CI golang image has no zsh)")
	}
	const fixedOpenSSL = "/usr/bin/openssl"
	if _, err := os.Stat(fixedOpenSSL); err != nil {
		t.Skip("cert_has_code_signing_extensions invokes /usr/bin/openssl by fixed path; not present here")
	}
	dir := packagingDir(t)
	home := t.TempDir()
	signDir := filepath.Join(home, ".aru-signing")
	if err := os.MkdirAll(signDir, 0o700); err != nil {
		t.Fatal(err)
	}
	cnfPath := filepath.Join(t.TempDir(), "openssl.cnf")
	if err := os.WriteFile(cnfPath, []byte(setupOpenSSLConfig(t)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cert := filepath.Join(signDir, "cert.pem")
	makeCert(t, fixedOpenSSL, cnfPath, cert)
	// Confirm the producer fixture really carries both extensions, so a failure
	// below cannot be explained by a malformed fixture.
	text, err := exec.Command(fixedOpenSSL, "x509", "-in", cert, "-noout", "-text").CombinedOutput()
	if err != nil {
		t.Fatalf("openssl x509: %v\n%s", err, text)
	}
	lower := strings.ToLower(string(text))
	if !strings.Contains(lower, "ca:false") && !strings.Contains(lower, "ca: false") {
		t.Fatalf("fixture cert missing basicConstraints CA:FALSE:\n%s", text)
	}
	if !strings.Contains(lower, "digital signature") {
		t.Fatalf("fixture cert missing keyUsage digitalSignature:\n%s", text)
	}
	// The exact reproduction path: setup calls this function without arguments
	// once cert.pem exists; the function must find grep on PATH inside zsh.
	cmd := exec.Command("zsh", "-c", `source ./aru-signing.zsh && cert_has_code_signing_extensions`)
	cmd.Dir = dir
	cmd.Env = []string{"HOME=" + home, "PATH=" + os.Getenv("PATH")}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("cert_has_code_signing_extensions must accept an existing cert with CA:FALSE + digitalSignature under zsh: %v\n%s", err, out)
	}
	if strings.Contains(string(out), "command not found: grep") {
		t.Fatalf("PATH is clobbered inside cert_has_code_signing_extensions:\n%s", out)
	}
}

func TestSetupRefusesExistingCertMissingExtensions(t *testing.T) {
	requireBash(t)
	openssl := requireOpenSSL(t)
	home := t.TempDir()
	signDir := filepath.Join(home, ".aru-signing")
	if err := os.MkdirAll(signDir, 0o700); err != nil {
		t.Fatal(err)
	}
	cnfPath := filepath.Join(t.TempDir(), "old.cnf")
	old := "[req]\ndefault_bits = 2048\ndistinguished_name = dn\nx509_extensions = ext\nprompt = no\n[dn]\nCN = aru local code signing\n[ext]\nextendedKeyUsage=critical,codeSigning\n"
	if err := os.WriteFile(cnfPath, []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	cert := filepath.Join(signDir, "cert.pem")
	makeCert(t, openssl, cnfPath, cert)
	for _, name := range []string{"signing.keychain-db", "keychain.pass"} {
		if err := os.WriteFile(filepath.Join(signDir, name), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	_, stderr, err := runExtracted(t, home, "cmd_setup", nil, []string{
		"cert_has_code_signing_extensions",
		"report_existing_cert_missing_extensions",
		"cmd_setup",
	})
	if err == nil {
		t.Fatalf("cmd_setup must fail for an existing cert missing extensions; stderr=%s", stderr)
	}
	for _, want := range []string{
		"missing basicConstraints=CA:FALSE or keyUsage=digitalSignature",
		"fix: delete " + signDir,
		"re-grant Accessibility and Screen Recording",
	} {
		if !strings.Contains(stderr, want) {
			t.Fatalf("cmd_setup stderr missing %q:\n%s", want, stderr)
		}
	}
}

const signingTestIdentity = "0123456789ABCDEF0123456789ABCDEF01234567"

func TestRequestIsRejectedWithoutLaunchctl(t *testing.T) {
	requireZsh(t)
	home := t.TempDir()
	bin := t.TempDir()
	marker := filepath.Join(home, "launchctl-called")
	writeExecutable(t, filepath.Join(bin, "launchctl"), "#!/bin/sh\ntouch \"$HOME/launchctl-called\"\nexit 1\n")
	_, stderr, err := runSigningScript(t, home, bin, []string{"ARU_BIN=/tmp/aru", "ARU_DATA_DIR=/tmp/data"}, "request")
	if exitErr, ok := err.(*exec.ExitError); !ok || exitErr.ExitCode() != 2 {
		t.Fatalf("request error = %v, stderr = %q, want exit 2", err, stderr)
	}
	if !strings.Contains(stderr, "usage:") || strings.Contains(stderr, "request") {
		t.Fatalf("request stderr = %q, want usage without request", stderr)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("launchctl marker stat = %v, want absent", err)
	}
}

func requireZsh(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("zsh"); err != nil {
		t.Fatal("zsh is required to execute aru-signing.zsh tests")
	}
}

func writeSigningCommandStubs(t *testing.T, home string) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "bin")
	original := filepath.Join(home, "original.keychain-db")
	if err := os.WriteFile(original, []byte("original"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "keychain-list"), []byte(original+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	security := `#!/bin/sh
log_argv() {
  printf '%s' "$1"
  shift
  for arg in "$@"; do printf '\t%s' "$arg"; done
  printf '\n'
}
log_argv "$@" >> "$HOME/security.argv"
case "$1" in
list-keychains)
  if [ "$#" -eq 3 ]; then
    while IFS= read -r keychain; do printf '    "%s"\n' "$keychain"; done < "$HOME/keychain-list"
  else
    [ "$4" = -s ] || exit 2
    shift 4
    if [ "${SECURITY_RESTORE_FAIL:-0}" = 1 ] && [ "$1" != "$HOME/.aru-signing/signing.keychain-db" ]; then exit 1; fi
    printf '%s\n' "$@" > "$HOME/keychain-list"
  fi
  ;;
unlock-keychain|set-keychain-settings|set-key-partition-list|lock-keychain) exit 0 ;;
import) exit 0 ;;
create-keychain) : > "$4" ;;
find-identity)
  if [ -f "$HOME/identity-valid" ]; then
    printf '  1) ` + signingTestIdentity + ` "aru local code signing"\n     1 valid identities found\n'
  else
    printf '     0 valid identities found\n'
  fi
  ;;
add-trusted-cert) [ "${SECURITY_TRUST_EXIT:-0}" -eq 0 ] || exit "$SECURITY_TRUST_EXIT"; touch "$HOME/identity-valid" ;;
*) echo "unexpected security command: $*" >&2; exit 1 ;;
esac
`
	codesign := `#!/bin/sh
{
  printf 'CALL\n'
  printf '%s\n' "$@"
} >> "$HOME/codesign.argv"
if [ "$1" = --force ]; then
  keychain=
  for arg in "$@"; do
    if [ "$previous" = --keychain ]; then keychain=$arg; fi
    previous=$arg
  done
  grep -F -x -q "$keychain" "$HOME/keychain-list" || { echo 'simulated keychain not listed' >&2; exit 1; }
  if [ -f "$HOME/codesign-fail" ]; then exit 1; fi
  target=
  for arg in "$@"; do target=$arg; done
  : > "$target.signed"
else
  [ -f "$2.signed" ] || exit 1
fi
`
	launchctl := `#!/bin/sh
if [ "$1" = managername ]; then printf '%s\n' "${LAUNCHCTL_MANAGER:-Aqua}"; exit 0; fi
echo "unexpected launchctl command: $*" >&2
exit 1
`
	writeExecutable(t, filepath.Join(bin, "security"), security)
	writeExecutable(t, filepath.Join(bin, "codesign"), codesign)
	writeExecutable(t, filepath.Join(bin, "launchctl"), launchctl)
	return bin
}

func runSigningScript(t *testing.T, home, bin string, extraEnv []string, args ...string) (string, string, error) {
	t.Helper()
	cmdArgs := append([]string{filepath.Join(packagingDir(t), "aru-signing.zsh")}, args...)
	cmd := exec.Command("zsh", cmdArgs...)
	cmd.Env = []string{
		"HOME=" + home,
		"PATH=" + bin + string(os.PathListSeparator) + os.Getenv("PATH"),
		"TMPDIR=" + os.TempDir(),
	}
	cmd.Env = append(cmd.Env, extraEnv...)
	var stdout, stderr strings.Builder
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	return stdout.String(), stderr.String(), err
}

func prepareExistingSigningIdentity(t *testing.T, home string) {
	t.Helper()
	signDir := filepath.Join(home, ".aru-signing")
	if err := os.MkdirAll(signDir, 0o700); err != nil {
		t.Fatal(err)
	}
	cnfPath := filepath.Join(t.TempDir(), "openssl.cnf")
	if err := os.WriteFile(cnfPath, []byte(setupOpenSSLConfig(t)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	makeCert(t, requireOpenSSL(t), cnfPath, filepath.Join(signDir, "cert.pem"))
	for name, data := range map[string]string{
		"signing.keychain-db": "keychain",
		"keychain.pass":       "passphrase",
	} {
		if err := os.WriteFile(filepath.Join(signDir, name), []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(home, "identity-valid"), []byte("valid"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestSetupUsesOneSigningKeychainWorkPeriod(t *testing.T) {
	requireZsh(t)
	for _, tc := range []struct {
		name     string
		existing bool
		extra    bool
	}{
		{name: "new identity and ordered two-item list", extra: true},
		{name: "existing identity and one-item list", existing: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			if tc.existing {
				prepareExistingSigningIdentity(t, home)
			} else if err := os.Mkdir(filepath.Join(home, ".aru-signing"), 0o700); err != nil {
				t.Fatal(err)
			}
			bin := writeSigningCommandStubs(t, home)
			originals := []string{filepath.Join(home, "original.keychain-db")}
			if tc.extra {
				second := filepath.Join(home, "second keychain.keychain-db")
				if err := os.WriteFile(second, []byte("second"), 0o600); err != nil {
					t.Fatal(err)
				}
				originals = append(originals, second)
				if err := os.WriteFile(filepath.Join(home, "keychain-list"), []byte(strings.Join(originals, "\n")+"\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			_, stderr, err := runSigningScript(t, home, bin, nil, "setup")
			if err != nil {
				t.Fatalf("setup failed: %v: %s", err, stderr)
			}
			keychain := filepath.Join(home, ".aru-signing", "signing.keychain-db")
			wantCalls := []string{
				"list-keychains\t-d\tuser",
				"list-keychains\t-d\tuser\t-s\t" + keychain + "\t" + strings.Join(originals, "\t"),
				"list-keychains\t-d\tuser\t-s\t" + strings.Join(originals, "\t"),
			}
			data, err := os.ReadFile(filepath.Join(home, "security.argv"))
			if err != nil {
				t.Fatal(err)
			}
			var gotCalls []string
			for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
				if strings.HasPrefix(line, "list-keychains\t") {
					gotCalls = append(gotCalls, line)
				}
			}
			if strings.Join(gotCalls, "\n") != strings.Join(wantCalls, "\n") {
				t.Fatalf("actual security list-keychains argv = %q, want %q", gotCalls, wantCalls)
			}
			gotList, err := os.ReadFile(filepath.Join(home, "keychain-list"))
			if err != nil {
				t.Fatal(err)
			}
			if string(gotList) != strings.Join(originals, "\n")+"\n" {
				t.Fatalf("restored keychain list = %q, want original order %q", gotList, originals)
			}
			codesignArgv, err := os.ReadFile(filepath.Join(home, "codesign.argv"))
			if err != nil {
				t.Fatal(err)
			}
			wantProbe := "CALL\n--force\n--sign\n" + signingTestIdentity + "\n--keychain\n" + keychain + "\n"
			if !strings.Contains(string(codesignArgv), wantProbe) || !strings.Contains(string(codesignArgv), "CALL\n--verify\n") {
				t.Fatalf("actual codesign probe argv lacks sign/keychain/verify arguments: %s", codesignArgv)
			}
		})
	}
}

func TestSetupProbeFailureRestoresKeychainsAndPreservesInstalledBinary(t *testing.T) {
	requireZsh(t)
	home := t.TempDir()
	prepareExistingSigningIdentity(t, home)
	bin := writeSigningCommandStubs(t, home)
	if err := os.WriteFile(filepath.Join(home, "codesign-fail"), []byte("fail"), 0o600); err != nil {
		t.Fatal(err)
	}
	installed := filepath.Join(home, ".aru-signing", "bin", "aru-node")
	if err := os.MkdirAll(filepath.Dir(installed), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(installed, []byte("old binary"), 0o755); err != nil {
		t.Fatal(err)
	}
	_, stderr, err := runSigningScript(t, home, bin, nil, "setup")
	if err == nil {
		t.Fatalf("codesign probe failure returned success; stderr=%q", stderr)
	}
	for _, want := range []string{"codesign probe failed", "keep the existing signing certificate and keychain"} {
		if !strings.Contains(stderr, want) {
			t.Fatalf("setup stderr missing non-destructive failure guidance %q: %s", want, stderr)
		}
	}
	gotBinary, readErr := os.ReadFile(installed)
	if readErr != nil {
		t.Fatal(readErr)
	}
	if string(gotBinary) != "old binary" {
		t.Fatalf("setup changed installed binary after probe failure: %q", gotBinary)
	}
	gotList, err := os.ReadFile(filepath.Join(home, "keychain-list"))
	if err != nil {
		t.Fatal(err)
	}
	if string(gotList) != filepath.Join(home, "original.keychain-db")+"\n" {
		t.Fatalf("probe failure left altered keychain list: %q", gotList)
	}
}

func TestSetupRestoreFailureCannotReportSuccess(t *testing.T) {
	requireZsh(t)
	home := t.TempDir()
	prepareExistingSigningIdentity(t, home)
	bin := writeSigningCommandStubs(t, home)
	_, stderr, err := runSigningScript(t, home, bin, []string{"SECURITY_RESTORE_FAIL=1"}, "setup")
	if err == nil {
		t.Fatalf("setup reported success although restoring the original keychain list failed; stderr=%q", stderr)
	}
	argv, readErr := os.ReadFile(filepath.Join(home, "codesign.argv"))
	if readErr != nil {
		t.Fatal(readErr)
	}
	if !strings.Contains(string(argv), "CALL\n--verify\n") {
		t.Fatalf("setup did not complete the successful signing probe before restore failure: %s", argv)
	}
	list, readErr := os.ReadFile(filepath.Join(home, "keychain-list"))
	if readErr != nil || !strings.Contains(string(list), filepath.Join(home, ".aru-signing", "signing.keychain-db")) {
		t.Fatalf("restore-failure fixture did not retain its altered list: %q (%v)", list, readErr)
	}
}

func TestInstallProbeFailurePreservesInstalledBinaries(t *testing.T) {
	requireZsh(t)
	home := t.TempDir()
	prepareExistingSigningIdentity(t, home)
	bin := writeSigningCommandStubs(t, home)
	if err := os.WriteFile(filepath.Join(home, "codesign-fail"), []byte("fail"), 0o600); err != nil {
		t.Fatal(err)
	}
	signDir := filepath.Join(home, ".aru-signing")
	installedDir := filepath.Join(signDir, "bin")
	if err := os.MkdirAll(installedDir, 0o700); err != nil {
		t.Fatal(err)
	}
	for name, data := range map[string]string{"aru-node": "old-node", "agent-desktop": "old-desktop"} {
		if err := os.WriteFile(filepath.Join(installedDir, name), []byte(data), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	aruSrc, desktopSrc := filepath.Join(home, "new-aru"), filepath.Join(home, "new-desktop")
	for path, data := range map[string]string{aruSrc: "new-node", desktopSrc: "new-desktop"} {
		if err := os.WriteFile(path, []byte(data), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	_, stderr, err := runSigningScript(t, home, bin, nil, "install", aruSrc, desktopSrc)
	if err == nil {
		t.Fatal("install succeeded although the identity probe failed")
	}
	if !strings.Contains(stderr, "codesign probe failed") {
		t.Fatalf("install stderr missing probe failure: %s", stderr)
	}
	for name, want := range map[string]string{"aru-node": "old-node", "agent-desktop": "old-desktop"} {
		got, readErr := os.ReadFile(filepath.Join(installedDir, name))
		if readErr != nil {
			t.Fatal(readErr)
		}
		if string(got) != want {
			t.Fatalf("install changed %s after probe failure: got %q, want %q", name, got, want)
		}
	}
}

func TestSetupRejectsNonDesktopSessionBeforeTrust(t *testing.T) {
	requireZsh(t)
	for _, tc := range []struct {
		name    string
		env     []string
		manager string
	}{
		{name: "ssh", env: []string{"SSH_CONNECTION=client server port port"}, manager: "Aqua"},
		{name: "non-aqua", manager: "Background"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			bin := writeSigningCommandStubs(t, home)
			env := append([]string(nil), tc.env...)
			env = append(env, "LAUNCHCTL_MANAGER="+tc.manager)
			_, stderr, err := runSigningScript(t, home, bin, env, "setup")
			if err == nil {
				t.Fatalf("setup must reject a non-desktop session before adding certificate trust; stderr=%q", stderr)
			}
			if !strings.Contains(stderr, "error: setup needs the desktop session (not SSH); run it from Terminal on the Mac") {
				t.Fatalf("setup stderr missing session error: %s", stderr)
			}
			calls, readErr := os.ReadFile(filepath.Join(home, "security.argv"))
			if readErr != nil {
				t.Fatal(readErr)
			}
			if strings.Contains(string(calls), "add-trusted-cert") {
				t.Fatalf("security received add-trusted-cert before session rejection:\n%s", calls)
			}
		})
	}
}

func TestInstallProbesAndSignsInSSHSessionWithKeychainIdentity(t *testing.T) {
	requireZsh(t)
	home := t.TempDir()
	prepareExistingSigningIdentity(t, home)
	bin := writeSigningCommandStubs(t, home)
	aruSrc, desktopSrc := filepath.Join(home, "source-aru"), filepath.Join(home, "source-desktop")
	for path, data := range map[string]string{aruSrc: "aru-payload", desktopSrc: "desktop-payload"} {
		if err := os.WriteFile(path, []byte(data), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	_, stderr, err := runSigningScript(t, home, bin, []string{"SSH_CONNECTION=client server port port"}, "install", aruSrc, desktopSrc)
	if err != nil {
		t.Fatalf("install must sign successfully from SSH when identity is usable: %v\n%s", err, stderr)
	}
	argv, err := os.ReadFile(filepath.Join(home, "codesign.argv"))
	if err != nil {
		t.Fatal(err)
	}
	calls := string(argv)
	wantProbe := "CALL\n--force\n--sign\n" + signingTestIdentity + "\n--keychain\n" + filepath.Join(home, ".aru-signing", "signing.keychain-db") + "\n"
	if !strings.Contains(calls, wantProbe) {
		t.Fatalf("codesign producer argv missing probe identity/keychain; actual argv:\n%s", calls)
	}
	if !strings.Contains(calls, "CALL\n--verify\n") {
		t.Fatalf("codesign producer argv missing probe verification:\n%s", calls)
	}
	for name, want := range map[string]string{"aru-node": "aru-payload", "agent-desktop": "desktop-payload"} {
		got, readErr := os.ReadFile(filepath.Join(home, ".aru-signing", "bin", name))
		if readErr != nil {
			t.Fatal(readErr)
		}
		if string(got) != want {
			t.Fatalf("installed %s payload %q, want %q", name, got, want)
		}
	}
}
