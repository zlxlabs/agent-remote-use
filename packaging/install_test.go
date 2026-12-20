package packaging

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestInstallScriptInstallsLockedAssetsAndIsIdempotent(t *testing.T) {
	fixture := newInstallFixture(t, false, false)
	binDir := filepath.Join(fixture.root, "install-bin")
	home := filepath.Join(fixture.root, "home")
	wantInstall := "install aru_0.4.0_darwin_arm64 agent-desktop"
	for run := 0; run < 2; run++ {
		output := runInstallScript(t, fixture, binDir, home)
		lines := strings.Split(strings.TrimSpace(output), "\n")
		if got := strings.TrimSpace(lines[len(lines)-1]); got != "Next step: aru join" {
			t.Fatalf("last installer output line = %q, want next-step prompt; full output: %q", got, output)
		}
		assertFileBytes(t, filepath.Join(binDir, "aru"), fixture.aruBytes)
		assertFileBytes(t, filepath.Join(binDir, "agent-desktop"), fixture.desktopBytes)
		// 假 signer 的调用序列即发布边界证据：每次安装都先 setup 再 install。
		wantCalls := make([]string, 0, (run+1)*2)
		for i := 0; i <= run; i++ {
			wantCalls = append(wantCalls, "setup", wantInstall)
		}
		assertSignerCalls(t, home, wantCalls)
		wantRequests := make([]string, 0, (run+1)*5)
		for i := 0; i <= run; i++ {
			wantRequests = append(wantRequests, fixture.releaseURL+"/upstream.lock.json", fixture.releaseURL+"/SHA256SUMS",
				fixture.releaseURL+"/aru_0.4.0_darwin_arm64",
				"file://"+filepath.ToSlash(filepath.Join(fixture.root, "release", "agent-desktop.tar.gz")),
				fixture.releaseURL+"/aru-signing.zsh")
		}
		assertCurlRequests(t, home, wantRequests)
		t.Logf("run %d signer calls: %q", run, readSignerCalls(t, home))
		assertFileBytes(t, filepath.Join(home, ".aru-signing", "bin", "aru-node"), fixture.aruBytes)
		assertFileBytes(t, filepath.Join(home, ".aru-signing", "bin", "agent-desktop"), fixture.desktopBytes)
		for _, name := range []string{"aru", "agent-desktop"} {
			info, err := os.Stat(filepath.Join(binDir, name))
			if err != nil {
				t.Fatal(err)
			}
			if info.Mode().Perm()&0111 == 0 {
				t.Errorf("%s is not executable: mode %v", name, info.Mode().Perm())
			}
		}
	}
}

func TestInstallScriptControlRoleSkipsDesktopAndSigningRequests(t *testing.T) {
	fixture := newInstallFixture(t, false, false)
	binDir := filepath.Join(fixture.root, "install-bin")
	home := filepath.Join(fixture.root, "home")

	output, err := runInstallScriptResultEnv(fixture, binDir, home, []string{"ARU_ROLE=control"})
	if err != nil {
		t.Fatalf("control installer failed: %v: %s", err, output)
	}
	if output != "Next step: aru up --install\n" {
		t.Fatalf("control next-step output = %q, want %q", output, "Next step: aru up --install\n")
	}
	assertFileBytes(t, filepath.Join(binDir, "aru"), fixture.aruBytes)
	if _, err := os.Stat(filepath.Join(binDir, "agent-desktop")); !os.IsNotExist(err) {
		t.Fatalf("control install agent-desktop stat error = %v, want not-exist", err)
	}
	assertSignerCalls(t, home, nil)
	assertCurlRequests(t, home, []string{
		fixture.releaseURL + "/upstream.lock.json",
		fixture.releaseURL + "/SHA256SUMS",
		fixture.releaseURL + "/aru_0.4.0_darwin_arm64",
	})
}

func TestInstallScriptClientRoleSkipsDesktopAndSigningRequests(t *testing.T) {
	fixture := newInstallFixture(t, false, false)
	binDir := filepath.Join(fixture.root, "install-bin")
	home := filepath.Join(fixture.root, "home")
	output, err := runInstallScriptResultEnv(fixture, binDir, home, []string{"ARU_ROLE=client"})
	if err != nil {
		t.Fatalf("client installer failed: %v: %s", err, output)
	}
	if output != "Next step: aru join\n" {
		t.Fatalf("client next-step output = %q, want %q", output, "Next step: aru join\n")
	}
	assertFileBytes(t, filepath.Join(binDir, "aru"), fixture.aruBytes)
	if _, err := os.Stat(filepath.Join(binDir, "agent-desktop")); !os.IsNotExist(err) {
		t.Fatalf("client install agent-desktop stat error = %v, want not-exist", err)
	}
	assertSignerCalls(t, home, nil)
	assertCurlRequests(t, home, []string{
		fixture.releaseURL + "/SHA256SUMS",
		fixture.releaseURL + "/aru_0.4.0_darwin_arm64",
	})
}

func TestInstallScriptLinuxClientSkipsUpstreamLock(t *testing.T) {
	fixture := newInstallFixture(t, false, false)
	binDir := filepath.Join(fixture.root, "install-bin")
	home := filepath.Join(fixture.root, "home")
	output, err := runInstallScriptResultEnv(fixture, binDir, home, []string{
		"ARU_ROLE=client", "ARU_FAKE_UNAME_OS=Linux", "ARU_FAKE_UNAME_ARCH=x86_64",
	})
	if err != nil {
		t.Fatalf("Linux client installer failed: %v: %s", err, output)
	}
	assertFileBytes(t, filepath.Join(binDir, "aru"), fixture.linuxBytes)
	assertCurlRequests(t, home, []string{
		fixture.releaseURL + "/SHA256SUMS",
		fixture.releaseURL + "/aru_0.4.0_linux_amd64",
	})
	assertSignerCalls(t, home, nil)
}

func TestInstallScriptLinuxUsesRepositoryLockForNodeAndControl(t *testing.T) {
	locked, err := os.ReadFile("upstream.lock.json")
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name     string
		extraEnv []string
		nextStep string
	}{
		{
			name:     "node",
			extraEnv: []string{"ARU_FAKE_UNAME_OS=Linux", "ARU_FAKE_UNAME_ARCH=x86_64"},
			nextStep: "Next step: aru join\n",
		},
		{
			name:     "control",
			extraEnv: []string{"ARU_ROLE=control", "ARU_FAKE_UNAME_OS=Linux", "ARU_FAKE_UNAME_ARCH=x86_64"},
			nextStep: "Next step: aru up --install\n",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := newInstallFixture(t, false, false)
			lockPath := filepath.Join(fixture.root, "release", "upstream.lock.json")
			if err := os.WriteFile(lockPath, locked, 0600); err != nil {
				t.Fatal(err)
			}
			publishedLock, err := os.ReadFile(lockPath)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(publishedLock, locked) {
				t.Fatal("Linux release fixture does not contain the repository upstream.lock.json bytes")
			}

			binDir := filepath.Join(fixture.root, "install-bin")
			home := filepath.Join(fixture.root, "home")
			output, err := runInstallScriptResultEnv(fixture, binDir, home, test.extraEnv)
			if err != nil {
				t.Fatalf("Linux installer failed: %v: %s", err, output)
			}
			if output != test.nextStep {
				t.Fatalf("Linux next-step output = %q, want %q", output, test.nextStep)
			}
			assertFileBytes(t, filepath.Join(binDir, "aru"), fixture.linuxBytes)
			if entries, err := os.ReadDir(binDir); err != nil {
				t.Fatal(err)
			} else if len(entries) != 1 || entries[0].Name() != "aru" {
				t.Fatalf("Linux installed files = %v, want only aru", entries)
			}
			assertSignerCalls(t, home, nil)
			assertCurlRequests(t, home, []string{
				fixture.releaseURL + "/upstream.lock.json",
				fixture.releaseURL + "/SHA256SUMS",
				fixture.releaseURL + "/aru_0.4.0_linux_amd64",
			})
		})
	}
}

func TestInstallScriptDarwinNodeReportsMissingLockEntry(t *testing.T) {
	fixture := newInstallFixture(t, false, false)
	lock := []byte("{\n  \"platforms\": {\n    \"windows-amd64\": {}\n  }\n}\n")
	if err := os.WriteFile(filepath.Join(fixture.root, "release", "upstream.lock.json"), lock, 0600); err != nil {
		t.Fatal(err)
	}
	binDir := filepath.Join(fixture.root, "install-bin")
	home := filepath.Join(fixture.root, "home")
	stdout, stderr, err := runInstallScriptOutputEnv(fixture, binDir, home, nil)
	if err == nil {
		t.Fatalf("installer accepted a missing darwin lock entry; stdout=%q stderr=%q", stdout, stderr)
	}
	exitErr, ok := err.(*exec.ExitError)
	if !ok || exitErr.ExitCode() != 1 {
		t.Fatalf("missing darwin lock entry exit = %v, want exit code 1", err)
	}
	if stdout != "" {
		t.Fatalf("missing-lock stdout = %q, want empty", stdout)
	}
	if !strings.Contains(stderr, "invalid-upstream-lock-entry: darwin-arm64") {
		t.Fatalf("missing-lock stderr = %q, want invalid-upstream-lock-entry for darwin-arm64", stderr)
	}
	assertCurlRequests(t, home, []string{
		fixture.releaseURL + "/upstream.lock.json",
		fixture.releaseURL + "/SHA256SUMS",
	})
}

func TestInstallScriptRejectsUnsupportedRole(t *testing.T) {
	fixture := newInstallFixture(t, false, false)
	home := filepath.Join(fixture.root, "home")
	output, err := runInstallScriptResultEnv(fixture, filepath.Join(fixture.root, "install-bin"), home, []string{"ARU_ROLE=operator"})
	if err == nil {
		t.Fatalf("installer accepted unsupported role; output: %q", output)
	}
	exitErr, ok := err.(*exec.ExitError)
	if !ok || exitErr.ExitCode() != 2 {
		t.Fatalf("unsupported role exit = %v, want exit code 2", err)
	}
	if output != "install-unsupported-role: operator\n" {
		t.Fatalf("unsupported-role output = %q", output)
	}
	assertCurlRequests(t, home, nil)
}

// 首装时签名 setup 失败必须 fail loud：安装脚本以 install-signing-setup-failed
// 非零退出，install 不被调用，已有安装字节不变。
func TestInstallScriptSetupFailureKeepsExistingInstall(t *testing.T) {
	fixture := newInstallFixture(t, false, false)
	binDir := filepath.Join(fixture.root, "install-bin")
	home := filepath.Join(fixture.root, "home")
	if err := os.MkdirAll(binDir, 0755); err != nil {
		t.Fatal(err)
	}
	oldAru := []byte("previous aru installation")
	oldDesktop := []byte("previous desktop installation")
	if err := os.WriteFile(filepath.Join(binDir, "aru"), oldAru, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(binDir, "agent-desktop"), oldDesktop, 0755); err != nil {
		t.Fatal(err)
	}
	output, err := runInstallScriptResultEnv(fixture, binDir, home, []string{"ARU_FAKE_SIGNER_SETUP_FAIL=1"})
	if err == nil {
		t.Fatalf("installer succeeded despite a failed signing setup; output: %q", output)
	}
	if !strings.Contains(output, "install-signing-setup-failed") {
		t.Fatalf("missing setup-failure code in output %q", output)
	}
	if !strings.Contains(output, "the signing certificate must be trusted from a desktop Terminal session; re-run this installer in Terminal on the Mac and approve the dialog") {
		t.Fatalf("missing desktop Terminal recovery guidance in output %q", output)
	}
	assertFileBytes(t, filepath.Join(binDir, "aru"), oldAru)
	assertFileBytes(t, filepath.Join(binDir, "agent-desktop"), oldDesktop)
	assertSignerCalls(t, home, []string{"setup"})
}

func TestInstallScriptRerunsSetupForExistingSigningFiles(t *testing.T) {
	fixture := newInstallFixture(t, false, false)
	binDir := filepath.Join(fixture.root, "install-bin")
	home := filepath.Join(fixture.root, "home")
	signingDir := filepath.Join(home, ".aru-signing")
	if err := os.MkdirAll(signingDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(signingDir, "keychain.pass"), []byte("partial setup passphrase"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(signingDir, "signing.keychain-db"), []byte("partial setup keychain"), 0600); err != nil {
		t.Fatal(err)
	}

	output, err := runInstallScriptResult(fixture, binDir, home)
	if err != nil {
		t.Fatalf("installer failed with existing signing files: %v: %s", err, output)
	}
	assertSignerCalls(t, home, []string{"setup", "install aru_0.4.0_darwin_arm64 agent-desktop"})
	assertFileBytes(t, filepath.Join(binDir, "aru"), fixture.aruBytes)
	assertFileBytes(t, filepath.Join(binDir, "agent-desktop"), fixture.desktopBytes)
}

// assertCurlRequests 断言假 curl 的完整实际请求序列。
func assertCurlRequests(t *testing.T, home string, want []string) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(home, "curl-requests.log"))
	if os.IsNotExist(err) {
		if len(want) == 0 {
			return
		}
		t.Fatalf("curl request log is missing; want %q", want)
	}
	if err != nil {
		t.Fatal(err)
	}
	got := strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
	if len(want) == 0 && len(data) == 0 {
		got = nil
	}
	if len(got) != len(want) {
		t.Fatalf("installer curl requests = %q, want %q", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("installer curl request %d = %q, want %q (all requests %q)", i, got[i], want[i], got)
		}
	}
}

func assertSignerCalls(t *testing.T, home string, want []string) {
	t.Helper()
	got := readSignerCalls(t, home)
	if len(got) != len(want) {
		t.Fatalf("signer calls = %q, want %q", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("signer call %d = %q, want %q (full sequence %q)", i, got[i], want[i], got)
		}
	}
}

func readSignerCalls(t *testing.T, home string) []string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(home, "signing-argv.log"))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	var calls []string
	for _, line := range strings.Split(string(data), "\n") {
		if line != "" {
			calls = append(calls, line)
		}
	}
	return calls
}

func TestInstallScriptChecksumFailuresPreserveExistingInstall(t *testing.T) {
	for _, test := range []struct {
		name       string
		badSums    bool
		badLockSum bool
	}{
		{name: "release SHA256SUMS mismatch", badSums: true},
		{name: "locked upstream checksum mismatch", badLockSum: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := newInstallFixture(t, test.badSums, test.badLockSum)
			binDir := filepath.Join(fixture.root, "install-bin")
			home := filepath.Join(fixture.root, "home")
			if err := os.MkdirAll(binDir, 0755); err != nil {
				t.Fatal(err)
			}
			oldAru := []byte("previous aru installation")
			oldDesktop := []byte("previous desktop installation")
			if err := os.WriteFile(filepath.Join(binDir, "aru"), oldAru, 0755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(binDir, "agent-desktop"), oldDesktop, 0755); err != nil {
				t.Fatal(err)
			}
			output, err := runInstallScriptResult(fixture, binDir, home)
			if err == nil {
				t.Fatalf("installer succeeded with a bad checksum; output: %q", output)
			}
			if !strings.Contains(output, "install-checksum-mismatch") {
				t.Fatalf("missing checksum failure code in output %q", output)
			}
			assertFileBytes(t, filepath.Join(binDir, "aru"), oldAru)
			assertFileBytes(t, filepath.Join(binDir, "agent-desktop"), oldDesktop)
		})
	}
}

func TestInstallPowerShellContract(t *testing.T) {
	script, err := os.ReadFile("install.ps1")
	if err != nil {
		t.Fatal(err)
	}
	text := string(script)
	for _, required := range []string{
		"$ProgressPreference = 'SilentlyContinue'",
		"Get-FileHash -LiteralPath $Path -Algorithm SHA256",
		"Join-Path ([System.IO.Path]::GetTempPath())",
		"Invoke-WebRequest",
		"[System.IO.File]::Replace($Stage, $Destination, [System.Management.Automation.Language.NullString]::Value)",
		"[System.IO.File]::Move($Stage, $Destination)",
		"[Environment]::SetEnvironmentVariable('Path', ($pathEntries -join ';'), 'User')",
	} {
		if !strings.Contains(text, required) {
			t.Errorf("install.ps1 is missing required contract %q", required)
		}
	}
	if strings.Contains(text, "[System.IO.File]::Replace($Stage, $Destination, $null)") {
		t.Error("install.ps1 must not pass $null to File::Replace")
	}
	if strings.Contains(strings.ToLower(text), "token") {
		t.Error("install.ps1 must not accept, print, or persist a token")
	}
	if strings.Contains(text, "'Machine'") || strings.Contains(text, "'Machine\"") {
		t.Error("install.ps1 must not modify machine PATH")
	}
	if !strings.Contains(text, "[ValidateSet('node', 'control', 'client')]") || !strings.Contains(text, "$Role = 'node'") || !strings.Contains(text, "if ($Role -ne 'client')") {
		t.Error("install.ps1 must expose client role while keeping node as default")
	}
	if strings.Contains(text, "aru-signing.zsh") {
		t.Error("install.ps1 client/node flow must not include macOS signing")
	}
	checksumCheck := strings.Index(text, "Assert-Checksum -Path $desktopArchive")
	replacement := strings.Index(text, "Install-AtomicFile -Stage $aruStage")
	if checksumCheck < 0 || replacement < 0 || checksumCheck > replacement {
		t.Error("install.ps1 must validate the locked archive before replacing installed binaries")
	}
}

func TestRenderFormulaMatchesGolden(t *testing.T) {
	root := t.TempDir()
	sums := filepath.Join(root, "SHA256SUMS")
	arm64 := strings.Repeat("a", 64)
	amd64 := strings.Repeat("b", 64)
	contents := fmt.Sprintf("%s  aru_0.4.0_darwin_arm64\n%s  aru_0.4.0_darwin_amd64\n", arm64, amd64)
	if err := os.WriteFile(sums, []byte(contents), 0600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("sh", "render_formula.sh", "0.4.0", sums)
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("render_formula.sh failed: %v: %s", err, output)
	}
	golden := fmt.Sprintf(`class Aru < Formula
  desc "Thin gateway for safely sharing real devices with agents"
  homepage "https://github.com/zlxlabs/agent-remote-use"
  version "0.4.0"
  license "FSL-1.1-MIT"

  on_macos do
    on_arm do
      url "https://github.com/zlxlabs/agent-remote-use/releases/download/v#{version}/aru_#{version}_darwin_arm64"
      sha256 "%s"
    end

    on_intel do
      url "https://github.com/zlxlabs/agent-remote-use/releases/download/v#{version}/aru_#{version}_darwin_amd64"
      sha256 "%s"
    end
  end

  def install
    if Hardware::CPU.arm?
      bin.install "aru_#{version}_darwin_arm64" => "aru"
    else
      bin.install "aru_#{version}_darwin_amd64" => "aru"
    end
  end
end
`, arm64, amd64)
	if string(output) != golden {
		t.Fatalf("rendered formula differs from golden:\n--- got ---\n%s\n--- want ---\n%s", output, golden)
	}
}

type installFixture struct {
	root         string
	releaseURL   string
	aruBytes     []byte
	linuxBytes   []byte
	desktopBytes []byte
	fakeBin      string
}

func newInstallFixture(t *testing.T, badSums, badLockSum bool) installFixture {
	t.Helper()
	root := t.TempDir()
	release := filepath.Join(root, "release")
	if err := os.MkdirAll(release, 0755); err != nil {
		t.Fatal(err)
	}
	aruAsset := "aru_0.4.0_darwin_arm64"
	aruBytes := []byte("release aru bytes\x00\x01")
	if err := os.WriteFile(filepath.Join(release, aruAsset), aruBytes, 0755); err != nil {
		t.Fatal(err)
	}
	linuxAsset := "aru_0.4.0_linux_amd64"
	linuxBytes := []byte("Linux release aru bytes\x00\x03")
	if err := os.WriteFile(filepath.Join(release, linuxAsset), linuxBytes, 0755); err != nil {
		t.Fatal(err)
	}
	archiveDir := filepath.Join(root, "archive")
	if err := os.MkdirAll(archiveDir, 0755); err != nil {
		t.Fatal(err)
	}
	desktopBytes := []byte("locked upstream desktop bytes\x00\x02")
	if err := os.WriteFile(filepath.Join(archiveDir, "agent-desktop"), desktopBytes, 0755); err != nil {
		t.Fatal(err)
	}
	archivePath := filepath.Join(release, "agent-desktop.tar.gz")
	archiveCmd := exec.Command("tar", "-czf", archivePath, "-C", archiveDir, "agent-desktop")
	if output, err := archiveCmd.CombinedOutput(); err != nil {
		t.Fatalf("create local desktop fixture archive: %v: %s", err, output)
	}
	archiveBytes, err := os.ReadFile(archivePath)
	if err != nil {
		t.Fatal(err)
	}
	archiveHash := sha256Hex(archiveBytes)
	if badLockSum {
		archiveHash = strings.Repeat("0", 64)
	}
	archiveURL := "file://" + filepath.ToSlash(archivePath)
	lock := fmt.Sprintf("{\n  \"version\": \"1.0.2\",\n  \"platforms\": {\n    \"darwin-arm64\": {\"url\": %q, \"sha256\": %q, \"archive\": \"tar.gz\", \"binary\": \"agent-desktop\"}\n  }\n}\n", archiveURL, archiveHash)
	if err := os.WriteFile(filepath.Join(release, "upstream.lock.json"), []byte(lock), 0600); err != nil {
		t.Fatal(err)
	}
	aruHash := sha256Hex(aruBytes)
	if badSums {
		aruHash = strings.Repeat("0", 64)
	}
	linuxHash := sha256Hex(linuxBytes)
	if err := os.WriteFile(filepath.Join(release, "SHA256SUMS"), []byte(fmt.Sprintf("%s  %s\n%s  %s\n", aruHash, aruAsset, linuxHash, linuxAsset)), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(release, "aru-signing.zsh"), []byte("fixture signer invocation\n"), 0600); err != nil {
		t.Fatal(err)
	}
	fakeBin := filepath.Join(root, "fake-bin")
	if err := os.MkdirAll(fakeBin, 0755); err != nil {
		t.Fatal(err)
	}
	curlPath, err := exec.LookPath("curl")
	if err != nil {
		t.Fatal(err)
	}
	writeExecutable(t, fakeBin, "curl", fmt.Sprintf("#!/bin/sh\nmkdir -p \"$HOME\"\nprintf '%%s\\n' \"$2\" >> \"$HOME/curl-requests.log\"\nexec %q \"$@\"\n", curlPath))
	writeExecutable(t, fakeBin, "uname", "#!/bin/sh\ncase \"$1\" in -s) printf '%s\\n' \"${ARU_FAKE_UNAME_OS:-Darwin}\" ;; -m) printf '%s\\n' \"${ARU_FAKE_UNAME_ARCH:-arm64}\" ;; *) exit 1 ;; esac\n")
	writeExecutable(t, fakeBin, "shasum", "#!/bin/sh\n[ \"$1\" = -a ] && [ \"$2\" = 256 ] || exit 2\nexec sha256sum \"$3\"\n")
	writeExecutable(t, fakeBin, "zsh", `#!/bin/sh
mkdir -p "$HOME"
log="$HOME/signing-argv.log"
if [ "$2" = setup ]; then
  printf '%s\n' "setup" >> "$log"
  if [ "$ARU_FAKE_SIGNER_SETUP_FAIL" = "1" ]; then
    printf '%s\n' 'error: fake signing setup failure' >&2
    exit 1
  fi
  mkdir -p "$HOME/.aru-signing"
  printf 'fixture-pass\n' > "$HOME/.aru-signing/keychain.pass"
  : > "$HOME/.aru-signing/signing.keychain-db"
  exit 0
fi
if [ "$2" = install ] && [ "$(basename "$1")" = aru-signing.zsh ]; then
  printf '%s\n' "install $(basename "$3") $(basename "$4")" >> "$log"
  [ -f "$HOME/.aru-signing/keychain.pass" ] && [ -f "$HOME/.aru-signing/signing.keychain-db" ] || {
    printf '%s\n' 'error: run setup first' >&2
    exit 1
  }
  mkdir -p "$HOME/.aru-signing/bin"
  cp "$3" "$HOME/.aru-signing/bin/aru-node"
  cp "$4" "$HOME/.aru-signing/bin/agent-desktop"
  exit 0
fi
exit 2
`)
	return installFixture{
		root: root, releaseURL: "file://" + filepath.ToSlash(release),
		aruBytes: aruBytes, linuxBytes: linuxBytes, desktopBytes: desktopBytes, fakeBin: fakeBin,
	}
}

func runInstallScript(t *testing.T, fixture installFixture, binDir, home string) string {
	t.Helper()
	output, err := runInstallScriptResult(fixture, binDir, home)
	if err != nil {
		t.Fatalf("install.sh failed: %v: %s", err, output)
	}
	return output
}

func runInstallScriptResult(fixture installFixture, binDir, home string) (string, error) {
	return runInstallScriptResultEnv(fixture, binDir, home, nil)
}

func runInstallScriptResultEnv(fixture installFixture, binDir, home string, extraEnv []string) (string, error) {
	stdout, stderr, err := runInstallScriptOutputEnv(fixture, binDir, home, extraEnv)
	return stdout + stderr, err
}

func runInstallScriptOutputEnv(fixture installFixture, binDir, home string, extraEnv []string) (string, string, error) {
	path := fixture.fakeBin + string(os.PathListSeparator) + os.Getenv("PATH")
	cmd := exec.Command("sh", "install.sh")
	baseEnv := make([]string, 0, len(os.Environ()))
	for _, item := range os.Environ() {
		key, _, _ := strings.Cut(item, "=")
		if key != "ARU_ROLE" && key != "ARU_FAKE_UNAME_OS" && key != "ARU_FAKE_UNAME_ARCH" {
			baseEnv = append(baseEnv, item)
		}
	}
	cmd.Env = withEnv(baseEnv, map[string]string{
		"ARU_INSTALL_DIR": binDir,
		"ARU_RELEASE_URL": fixture.releaseURL,
		"HOME":            home,
		"PATH":            path,
	})
	for _, item := range extraEnv {
		cmd.Env = append(cmd.Env, item)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdout, err := cmd.Output()
	return string(stdout), stderr.String(), err
}

func withEnv(environment []string, values map[string]string) []string {
	result := make([]string, 0, len(environment)+len(values))
	for _, item := range environment {
		key, _, _ := strings.Cut(item, "=")
		if _, replaced := values[key]; !replaced {
			result = append(result, item)
		}
	}
	for key, value := range values {
		result = append(result, key+"="+value)
	}
	return result
}

func writeExecutable(t *testing.T, directory, name, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(directory, name), []byte(content), 0755); err != nil {
		t.Fatal(err)
	}
}

func sha256Hex(data []byte) string {
	hash := sha256.Sum256(data)
	return hex.EncodeToString(hash[:])
}

func assertFileBytes(t *testing.T, path string, want []byte) {
	t.Helper()
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read installed file %s: %v", path, err)
	}
	if string(got) != string(want) {
		t.Errorf("installed bytes at %s differ: got %q want %q", path, got, want)
	}
}
