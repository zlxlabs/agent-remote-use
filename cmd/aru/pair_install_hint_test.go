package main

import (
	"bytes"
	"strings"
	"testing"
)

func TestPrintPairInstallHintsPinsBothTargetPlatforms(t *testing.T) {
	const releaseVersion = "0.4.0-rc.17"
	const releaseURL = "https://github.com/zlxlabs/agent-remote-use/releases/download/v0.4.0-rc.17"
	var output bytes.Buffer

	printPairInstallHints(&output, releaseVersion)

	want := strings.Join([]string{
		"macOS:",
		"curl -fsSL " + releaseURL + "/install.sh | ARU_RELEASE_URL=" + releaseURL + " sh",
		"Windows（PowerShell）:",
		"$env:ARU_RELEASE_URL='" + releaseURL + "'; irm \"$env:ARU_RELEASE_URL/install.ps1\" | iex",
		"目标机执行 aru join 并粘贴下面的邀请串。",
		"",
	}, "\n")
	if got := output.String(); got != want {
		t.Fatalf("pair install hints = %q, want %q", got, want)
	}
}

func TestPrintPairInstallHintsForDevOnlyShowsREADMEInstruction(t *testing.T) {
	var output bytes.Buffer

	printPairInstallHints(&output, "dev")

	const want = "dev 构建，请按 README 安装同一版本\n"
	if got := output.String(); got != want {
		t.Fatalf("dev pair install hint = %q, want %q", got, want)
	}
}
