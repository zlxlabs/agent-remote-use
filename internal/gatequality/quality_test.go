package gatequality

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// runGit runs one git command in dir and returns its trimmed stdout; any
// failure fails the test.
func runGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	command := exec.Command("git", args...)
	command.Dir = dir
	out, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

func eventFile(t *testing.T, base, head string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "event.json")
	writeFile(t, path, fmt.Sprintf(`{"pull_request":{"base":{"sha":%q},"head":{"sha":%q}}}`, base, head))
	return path
}

func TestClassifyPaths(t *testing.T) {
	cases := []struct {
		paths      []string
		wantMode   string
		wantReason string
	}{
		{[]string{"docs/designs/agent-remote-use.md"}, modeDocsOnly, ""},
		{[]string{"docs/sessions/x/design.md", "CONTRIBUTING.md"}, modeDocsOnly, ""},
		{[]string{"docs/deploy.md"}, modeFull, "changed_path_tested_document"},
		{[]string{"README.zh-CN.md"}, modeFull, "changed_path_tested_document"},
		{[]string{"docs/designs/arch.png"}, modeFull, "changed_path_not_markdown"},
		{[]string{"node/node.go"}, modeFull, "changed_path_not_markdown"},
		{[]string{"adapter/cua/testdata/README.md"}, modeFull, "changed_path_excluded_dir"},
		{[]string{"skills/aru/SKILL.md"}, modeFull, "changed_path_excluded_dir"},
		{nil, modeFull, "git_diff_empty"},
	}
	for _, tc := range cases {
		decision := ClassifyPaths(tc.paths, documentBlacklist)
		if decision.Mode != tc.wantMode || decision.Reason != tc.wantReason {
			t.Errorf("ClassifyPaths(%v) = mode=%s reason=%s, want mode=%s reason=%s",
				tc.paths, decision.Mode, decision.Reason, tc.wantMode, tc.wantReason)
		}
	}
}

func TestDecide(t *testing.T) {
	root := t.TempDir()
	runGit(t, root, "init", "-b", "main")
	runGit(t, root, "config", "user.email", "gate-quality@example.invalid")
	runGit(t, root, "config", "user.name", "gate-quality")
	writeFile(t, filepath.Join(root, "docs", "design.md"), "# design v1\n")
	writeFile(t, filepath.Join(root, "node", "node.go"), "package node\n")
	runGit(t, root, "add", ".")
	runGit(t, root, "commit", "-m", "base")
	base := runGit(t, root, "rev-parse", "HEAD")

	writeFile(t, filepath.Join(root, "docs", "design.md"), "# design v2\n")
	runGit(t, root, "commit", "-am", "docs only")
	docsHead := runGit(t, root, "rev-parse", "HEAD")

	writeFile(t, filepath.Join(root, "node", "node.go"), "package node // changed\n")
	runGit(t, root, "commit", "-am", "touch code")
	codeHead := runGit(t, root, "rev-parse", "HEAD")

	// Malformed payload and non-40-hex SHA share one reason.
	bad := filepath.Join(t.TempDir(), "event.json")
	writeFile(t, bad, "{not json")
	if d := Decide(root, "pull_request", bad); d.Mode != modeFull || d.Reason != "event_payload_invalid" {
		t.Errorf("malformed payload: mode=%s reason=%s", d.Mode, d.Reason)
	}
	if d := Decide(root, "pull_request", eventFile(t, "abc1234", docsHead)); d.Mode != modeFull || d.Reason != "event_payload_invalid" {
		t.Errorf("short sha: mode=%s reason=%s", d.Mode, d.Reason)
	}

	cases := []struct {
		name       string
		eventName  string
		eventPath  string
		wantMode   string
		wantReason string
		wantHead   string
	}{
		{"docs only diff", "pull_request", eventFile(t, base, docsHead), modeDocsOnly, "", docsHead},
		{"code change", "pull_request", eventFile(t, base, codeHead), modeFull, "changed_path_not_markdown", codeHead},
		{"empty diff", "pull_request", eventFile(t, docsHead, docsHead), modeFull, "git_diff_empty", ""},
		{"push event", "push", eventFile(t, base, docsHead), modeFull, "event_not_pull_request", ""},
		{"missing event file", "pull_request", filepath.Join(root, "missing.json"), modeFull, "event_payload_missing", ""},
		{"empty event path", "pull_request", "", modeFull, "event_payload_missing", ""},
		{"unfetchable base", "pull_request", eventFile(t, strings.Repeat("0", 40), docsHead), modeFull, "git_fetch_failed", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := Decide(root, tc.eventName, tc.eventPath)
			if d.Mode != tc.wantMode || d.Reason != tc.wantReason || d.Head != tc.wantHead {
				t.Fatalf("Decide = mode=%s reason=%s head=%s, want mode=%s reason=%s head=%s",
					d.Mode, d.Reason, d.Head, tc.wantMode, tc.wantReason, tc.wantHead)
			}
		})
	}
}

func TestRunWritesResultFile(t *testing.T) {
	const docsOnlyJSON = `{"schema":"gate-quality-result/v1","mode":"docs-only","stage":"tests","outcome":"not_started","evidence":"not_applicable","flake_signal":"undetermined","failed_nodeids":null}`
	const passedJSON = `{"schema":"gate-quality-result/v1","mode":"full","stage":"tests","outcome":"passed","evidence":"not_applicable","flake_signal":"undetermined","failed_nodeids":null}`
	const lintFailedJSON = `{"schema":"gate-quality-result/v1","mode":"full","stage":"lint","outcome":"failed","evidence":"not_applicable","flake_signal":"undetermined","failed_nodeids":null}`
	const testFailedJSON = `{"schema":"gate-quality-result/v1","mode":"full","stage":"tests","outcome":"failed","evidence":"not_applicable","flake_signal":"undetermined","failed_nodeids":null}`
	cases := []struct {
		name        string
		decision    Decision
		makeStatus  map[string]int
		wantCode    int
		wantJSON    string
		wantTargets []string
		wantStdout  string
	}{
		{"docs-only skips make", Decision{Mode: modeDocsOnly, Head: "abc"}, nil, 0, docsOnlyJSON, nil, "GATE-QUALITY-DOCS-ONLY sha=abc"},
		{"full passes lint then test", Decision{Mode: modeFull, Reason: "changed_path_not_markdown"}, map[string]int{"lint": 0, "test": 0}, 0, passedJSON, []string{"lint", "test"}, "gate-quality: mode=full reason=changed_path_not_markdown"},
		{"lint failure stops before test", Decision{Mode: modeFull, Reason: "x"}, map[string]int{"lint": 2}, 2, lintFailedJSON, []string{"lint"}, ""},
		{"test failure keeps stage tests", Decision{Mode: modeFull, Reason: "x"}, map[string]int{"lint": 0, "test": 1}, 1, testFailedJSON, []string{"lint", "test"}, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			artifactDir := t.TempDir()
			var stdout bytes.Buffer
			var targets []string
			code := Run(Config{
				RepoRoot: t.TempDir(), EventName: "pull_request", ArtifactDir: artifactDir,
				Stdout: &stdout, Stderr: &stdout,
				Decide: func() Decision { return tc.decision },
				RunMake: func(target string) int {
					targets = append(targets, target)
					return tc.makeStatus[target]
				},
			})
			if code != tc.wantCode {
				t.Fatalf("exit code = %d, want %d (stdout: %s)", code, tc.wantCode, stdout.String())
			}
			// Cross the publication boundary: gate-v2 reads these bytes.
			raw, err := os.ReadFile(filepath.Join(artifactDir, resultFile))
			if err != nil {
				t.Fatal(err)
			}
			if got := string(bytes.TrimRight(raw, "\n")); got != tc.wantJSON {
				t.Fatalf("result bytes:\n got: %s\nwant: %s", got, tc.wantJSON)
			}
			var decoded Result
			if err := json.Unmarshal(raw, &decoded); err != nil {
				t.Fatalf("consumer decode: %v", err)
			}
			if decoded.Schema != resultSchema || decoded.FlakeSignal != "undetermined" || decoded.Evidence != "not_applicable" {
				t.Fatalf("fields violate the gate-v2 contract: %+v", decoded)
			}
			if !reflect.DeepEqual(targets, tc.wantTargets) {
				t.Fatalf("make targets = %v, want %v", targets, tc.wantTargets)
			}
			if tc.wantStdout != "" && !strings.Contains(stdout.String(), tc.wantStdout) {
				t.Fatalf("stdout missing %q: %s", tc.wantStdout, stdout.String())
			}
		})
	}
}

func TestRunWithoutArtifactDirSkipsResultFile(t *testing.T) {
	packageDir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	leaked := filepath.Join(packageDir, resultFile)
	if err := os.Remove(leaked); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	var stdout bytes.Buffer
	code := Run(Config{RepoRoot: t.TempDir(), EventName: "pull_request", Stdout: &stdout, Stderr: &stdout,
		Decide: func() Decision { return Decision{Mode: modeDocsOnly, Head: "abc"} }})
	if code != 0 || !strings.Contains(stdout.String(), "GATE-QUALITY-DOCS-ONLY sha=abc") {
		t.Fatalf("docs-only without artifact dir: code=%d stdout=%s", code, stdout.String())
	}
	code = Run(Config{RepoRoot: t.TempDir(), EventName: "pull_request", Stdout: &stdout, Stderr: &stdout,
		Decide:  func() Decision { return Decision{Mode: modeFull, Reason: "changed_path_not_markdown"} },
		RunMake: func(string) int { return 0 }})
	if code != 0 {
		t.Fatalf("full pass without artifact dir: code=%d", code)
	}
	if _, err := os.Stat(leaked); !os.IsNotExist(err) {
		t.Fatalf("result file must not be written without an artifact dir: %v", err)
	}
}
