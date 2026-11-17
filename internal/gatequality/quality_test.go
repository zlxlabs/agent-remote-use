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

func runGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	command := exec.Command("git", args...)
	command.Dir = dir
	if out, err := command.CombinedOutput(); err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
}

func gitRevParse(t *testing.T, dir, ref string) string {
	t.Helper()
	command := exec.Command("git", "rev-parse", ref)
	command.Dir = dir
	out, err := command.Output()
	if err != nil {
		t.Fatalf("git rev-parse %s: %v", ref, err)
	}
	return strings.TrimSpace(string(out))
}

func eventFile(t *testing.T, base, head string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "event.json")
	payload := fmt.Sprintf(`{"pull_request":{"base":{"sha":%q},"head":{"sha":%q}}}`, base, head)
	writeFile(t, path, payload)
	return path
}

func TestClassifyPaths(t *testing.T) {
	cases := []struct {
		name   string
		paths  []string
		mode   string
		reason string
	}{
		{"design document", []string{"docs/designs/agent-remote-use.md"}, modeDocsOnly, ""},
		{"session note", []string{"docs/sessions/x/design.md", "CONTRIBUTING.md"}, modeDocsOnly, ""},
		{"blacklisted deploy guide", []string{"docs/deploy.md"}, modeFull, "changed_path_tested_document"},
		{"blacklisted readme", []string{"README.zh-CN.md"}, modeFull, "changed_path_tested_document"},
		{"image under docs", []string{"docs/designs/arch.png"}, modeFull, "changed_path_not_markdown"},
		{"source file", []string{"node/node.go"}, modeFull, "changed_path_not_markdown"},
		{"testdata at any depth", []string{"adapter/cua/testdata/README.md"}, modeFull, "changed_path_excluded_dir"},
		{"skills directory", []string{"skills/aru/SKILL.md"}, modeFull, "changed_path_excluded_dir"},
		{"empty list", nil, modeFull, "git_diff_empty"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			decision := ClassifyPaths(tc.paths, documentBlacklist)
			if decision.Mode != tc.mode || decision.Reason != tc.reason {
				t.Fatalf("ClassifyPaths(%v) = mode=%s reason=%s, want mode=%s reason=%s",
					tc.paths, decision.Mode, decision.Reason, tc.mode, tc.reason)
			}
		})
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
	base := gitRevParse(t, root, "HEAD")

	writeFile(t, filepath.Join(root, "docs", "design.md"), "# design v2\n")
	runGit(t, root, "commit", "-am", "docs only")
	docsHead := gitRevParse(t, root, "HEAD")

	writeFile(t, filepath.Join(root, "node", "node.go"), "package node // changed\n")
	runGit(t, root, "commit", "-am", "touch code")
	codeHead := gitRevParse(t, root, "HEAD")

	t.Run("malformed payload", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "event.json")
		writeFile(t, path, "{not json")
		decision := Decide(root, "pull_request", path)
		if decision.Mode != modeFull || decision.Reason != "event_payload_invalid" {
			t.Fatalf("mode=%s reason=%s, want full/event_payload_invalid", decision.Mode, decision.Reason)
		}
	})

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
		{"short sha", "pull_request", eventFile(t, "abc1234", docsHead), modeFull, "event_payload_invalid", ""},
		{"unfetchable base", "pull_request", eventFile(t, strings.Repeat("0", 40), docsHead), modeFull, "git_fetch_failed", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			decision := Decide(root, tc.eventName, tc.eventPath)
			if decision.Mode != tc.wantMode || decision.Reason != tc.wantReason || decision.Head != tc.wantHead {
				t.Fatalf("Decide = mode=%s reason=%s head=%s, want mode=%s reason=%s head=%s",
					decision.Mode, decision.Reason, decision.Head, tc.wantMode, tc.wantReason, tc.wantHead)
			}
		})
	}
}

func TestRunWritesResultFile(t *testing.T) {
	docsOnlyJSON := `{"schema":"gate-quality-result/v1","mode":"docs-only","stage":"tests","outcome":"not_started","evidence":"not_applicable","flake_signal":"undetermined","failed_nodeids":null}`
	passedJSON := `{"schema":"gate-quality-result/v1","mode":"full","stage":"tests","outcome":"passed","evidence":"not_applicable","flake_signal":"undetermined","failed_nodeids":null}`
	lintFailedJSON := `{"schema":"gate-quality-result/v1","mode":"full","stage":"lint","outcome":"failed","evidence":"not_applicable","flake_signal":"undetermined","failed_nodeids":null}`
	testFailedJSON := `{"schema":"gate-quality-result/v1","mode":"full","stage":"tests","outcome":"failed","evidence":"not_applicable","flake_signal":"undetermined","failed_nodeids":null}`

	cases := []struct {
		name        string
		decision    Decision
		makeStatus  map[string]int
		wantCode    int
		wantJSON    string
		wantTargets []string
		wantStdout  string
	}{
		{
			name:       "docs-only skips make",
			decision:   Decision{Mode: modeDocsOnly, Head: "e5f1a2b3c4d5e6f7a8b9c0d1e2f3a4b5c6d7e8f9"},
			wantCode:   0,
			wantJSON:   docsOnlyJSON,
			wantStdout: "GATE-QUALITY-DOCS-ONLY sha=e5f1a2b3c4d5e6f7a8b9c0d1e2f3a4b5c6d7e8f9",
		},
		{
			name:        "full passes lint then test",
			decision:    Decision{Mode: modeFull, Reason: "changed_path_not_markdown"},
			makeStatus:  map[string]int{"lint": 0, "test": 0},
			wantCode:    0,
			wantJSON:    passedJSON,
			wantTargets: []string{"lint", "test"},
			wantStdout:  "gate-quality: mode=full reason=changed_path_not_markdown",
		},
		{
			name:        "lint failure stops before test",
			decision:    Decision{Mode: modeFull, Reason: "changed_path_excluded_dir"},
			makeStatus:  map[string]int{"lint": 2},
			wantCode:    2,
			wantJSON:    lintFailedJSON,
			wantTargets: []string{"lint"},
		},
		{
			name:        "test failure keeps stage tests",
			decision:    Decision{Mode: modeFull, Reason: "git_diff_empty"},
			makeStatus:  map[string]int{"lint": 0, "test": 1},
			wantCode:    1,
			wantJSON:    testFailedJSON,
			wantTargets: []string{"lint", "test"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			artifactDir := t.TempDir()
			var stdout bytes.Buffer
			var targets []string
			code := Run(Config{
				RepoRoot:    t.TempDir(),
				EventName:   "pull_request",
				ArtifactDir: artifactDir,
				Stdout:      &stdout,
				Stderr:      &stdout,
				Decide:      func() Decision { return tc.decision },
				RunMake: func(target string) int {
					targets = append(targets, target)
					return tc.makeStatus[target]
				},
			})
			if code != tc.wantCode {
				t.Fatalf("exit code = %d, want %d (stdout: %s)", code, tc.wantCode, stdout.String())
			}
			raw, err := os.ReadFile(filepath.Join(artifactDir, resultFile))
			if err != nil {
				t.Fatal(err)
			}
			// Cross the publication boundary: assert the exact bytes the
			// consumer (gate-v2) reads, field by field including the JSON
			// null for failed_nodeids.
			if got := string(bytes.TrimRight(raw, "\n")); got != tc.wantJSON {
				t.Fatalf("result bytes:\n got: %s\nwant: %s", got, tc.wantJSON)
			}
			var decoded Result
			if err := json.Unmarshal(raw, &decoded); err != nil {
				t.Fatalf("consumer decode: %v", err)
			}
			if decoded.Schema != resultSchema || decoded.FlakeSignal != "undetermined" || decoded.Evidence != "not_applicable" {
				t.Fatalf("decoded fields do not satisfy the gate-v2 contract: %+v", decoded)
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
	code := Run(Config{
		RepoRoot:  t.TempDir(),
		EventName: "pull_request",
		Stdout:    &stdout,
		Stderr:    &stdout,
		Decide:    func() Decision { return Decision{Mode: modeDocsOnly, Head: "abc"} },
	})
	if code != 0 || !strings.Contains(stdout.String(), "GATE-QUALITY-DOCS-ONLY sha=abc") {
		t.Fatalf("docs-only without artifact dir: code=%d stdout=%s", code, stdout.String())
	}
	code = Run(Config{
		RepoRoot:  t.TempDir(),
		EventName: "pull_request",
		Stdout:    &stdout,
		Stderr:    &stdout,
		Decide:    func() Decision { return Decision{Mode: modeFull, Reason: "changed_path_not_markdown"} },
		RunMake:   func(string) int { return 0 },
	})
	if code != 0 {
		t.Fatalf("full pass without artifact dir: code=%d", code)
	}
	if _, err := os.Stat(leaked); !os.IsNotExist(err) {
		t.Fatalf("result file must not be written without an artifact dir: %v", err)
	}
}

func TestBlacklistCoversReferencedDocuments(t *testing.T) {
	packageDir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	repoRoot := filepath.Join(packageDir, "..", "..")
	if err := CheckBlacklist(repoRoot, documentBlacklist); err != nil {
		t.Fatalf("document blacklist is stale: %v", err)
	}
}

func TestCheckBlacklistScansFixtures(t *testing.T) {
	cases := []struct {
		name        string
		files       map[string]string
		blacklist   []string
		wantMissing string
	}{
		{
			name: "string literal reference is flagged",
			files: map[string]string{
				"x.md":          "# x\n",
				"pkg/a_test.go": "package pkg\n\nvar ref = \"x.md\"\n",
			},
			wantMissing: "x.md",
		},
		{
			name: "blacklisted literal passes",
			files: map[string]string{
				"x.md":          "# x\n",
				"pkg/a_test.go": "package pkg\n\nvar ref = \"x.md\"\n",
			},
			blacklist: []string{"x.md"},
		},
		{
			name: "comment mention is not a reference",
			files: map[string]string{
				"z.md":          "# z\n",
				"pkg/a_test.go": "package pkg\n\n// see z.md for details\nvar ref = \"other\"\n",
			},
		},
		{
			name: "wildcard embed covers matching documents",
			files: map[string]string{
				"docs/y.md": "# y\n",
				"e_test.go": "package e\n\n//go:embed *.md\nvar docs embed.FS\n",
			},
			wantMissing: "y.md",
		},
		{
			name: "directory glob embed covers documents",
			files: map[string]string{
				"docs/y.md": "# y\n",
				"e_test.go": "package e\n\n//go:embed docs/*.md\nvar docs embed.FS\n",
			},
			wantMissing: "y.md",
		},
		{
			name: "guard package directory is excluded on both sides",
			files: map[string]string{
				"internal/gatequality/testdata/skip.md": "# skip\n",
				"internal/gatequality/quality_test.go":  "package gatequality\n\nvar ref = \"skip.md\"\n",
				"real.md":                               "# real\n",
				"internal/gatequality/other_test.go":    "package gatequality\n\nvar ref = \"real.md\"\n",
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			for file, content := range tc.files {
				writeFile(t, filepath.Join(root, file), content)
			}
			err := CheckBlacklist(root, tc.blacklist)
			if tc.wantMissing == "" {
				if err != nil {
					t.Fatalf("unexpected guard failure: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantMissing) {
				t.Fatalf("guard error = %v, want it to name %s", err, tc.wantMissing)
			}
		})
	}
}
