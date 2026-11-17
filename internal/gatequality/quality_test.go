package gatequality

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

type selectorCase struct {
	Name   string   `json:"name"`
	Paths  []string `json:"paths"`
	Mode   string   `json:"mode"`
	Reason string   `json:"reason"`
}

func TestClassifyPaths(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("testdata", "selector-cases.json"))
	if err != nil {
		t.Fatal(err)
	}
	var cases []selectorCase
	if err := json.Unmarshal(data, &cases); err != nil {
		t.Fatal(err)
	}
	for _, tc := range cases {
		t.Run(tc.Name, func(t *testing.T) {
			decision := ClassifyPaths(tc.Paths)
			if decision.Mode != tc.Mode || decision.Reason != tc.Reason {
				t.Fatalf("ClassifyPaths(%q) = mode %q reason %q, want mode %q reason %q", tc.Paths, decision.Mode, decision.Reason, tc.Mode, tc.Reason)
			}
		})
	}
}

func TestDecideRequiresPullRequestEventAndUsableDiff(t *testing.T) {
	root := t.TempDir()
	if decision := Decide(root, "", ""); decision.Mode != "full" || decision.Reason != "event_not_pull_request" {
		t.Fatalf("missing event name decision = %+v", decision)
	}
	if decision := Decide(root, "pull_request", ""); decision.Mode != "full" || decision.Reason != "missing_event_path" {
		t.Fatalf("missing event path decision = %+v", decision)
	}
	eventPath := writePullRequestEvent(t, root, strings.Repeat("a", 40), strings.Repeat("b", 40))
	if decision := Decide(root, "push", eventPath); decision.Mode != "full" || decision.Reason != "event_not_pull_request" {
		t.Fatalf("push decision = %+v", decision)
	}
	if decision := Decide(root, "pull_request", filepath.Join(root, "missing-event.json")); decision.Mode != "full" || decision.Reason != "event_unavailable" {
		t.Fatalf("unavailable event decision = %+v", decision)
	}
	invalidEvent := filepath.Join(root, "invalid-event.json")
	if err := os.WriteFile(invalidEvent, []byte(`{"pull_request":{"base":{"sha":"bad"},"head":{"sha":"bad"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if decision := Decide(root, "pull_request", invalidEvent); decision.Mode != "full" || decision.Reason != "invalid_event_payload" {
		t.Fatalf("invalid event decision = %+v", decision)
	}
	if decision := Decide(root, "pull_request", eventPath); decision.Mode != "full" || !strings.HasPrefix(decision.Reason, "git_fetch_") {
		t.Fatalf("unavailable diff decision = %+v", decision)
	}
}

func TestDecideUsesBaseAndHeadDiff(t *testing.T) {
	fixture, err := os.ReadFile(filepath.Join("testdata", "selector-cases.json"))
	if err != nil {
		t.Fatal(err)
	}
	var cases []selectorCase
	if err := json.Unmarshal(fixture, &cases); err != nil {
		t.Fatal(err)
	}
	documentPath := cases[0].Paths[0]
	root := t.TempDir()
	runGit(t, root, "init", "-q")
	runGit(t, root, "config", "user.email", "gate-quality@example.invalid")
	runGit(t, root, "config", "user.name", "gate-quality test")
	file := filepath.Join(root, filepath.FromSlash(documentPath))
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte("before\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, root, "add", "--all")
	runGit(t, root, "commit", "-q", "-m", "base")
	base := strings.TrimSpace(string(runGit(t, root, "rev-parse", "HEAD")))
	if err := os.WriteFile(file, []byte("after\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, root, "add", "--all")
	runGit(t, root, "commit", "-q", "-m", "head")
	head := strings.TrimSpace(string(runGit(t, root, "rev-parse", "HEAD")))
	eventPath := writePullRequestEvent(t, root, base, head)
	decision := Decide(root, "pull_request", eventPath)
	if decision.Mode != "docs-only" || decision.Reason != "all_changes_document" || decision.Head != head {
		t.Fatalf("base/head selector decision = %+v", decision)
	}
}

func TestDecideFetchesMissingBaseCommit(t *testing.T) {
	fixture, err := os.ReadFile(filepath.Join("testdata", "selector-cases.json"))
	if err != nil {
		t.Fatal(err)
	}
	var cases []selectorCase
	if err := json.Unmarshal(fixture, &cases); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	remote := filepath.Join(root, "origin.git")
	source := filepath.Join(root, "source")
	clone := filepath.Join(root, "shallow")
	if err := os.Mkdir(source, 0o755); err != nil {
		t.Fatal(err)
	}
	runGit(t, root, "init", "-q", "--bare", "--initial-branch=main", remote)
	runGit(t, source, "init", "-q", "--initial-branch=main")
	runGit(t, source, "config", "user.email", "gate-quality@example.invalid")
	runGit(t, source, "config", "user.name", "gate-quality test")
	runGit(t, source, "remote", "add", "origin", remote)
	document := filepath.Join(source, filepath.FromSlash(cases[0].Paths[0]))
	if err := os.MkdirAll(filepath.Dir(document), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(document, []byte("base\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, source, "add", "--all")
	runGit(t, source, "commit", "-q", "-m", "base")
	base := strings.TrimSpace(string(runGit(t, source, "rev-parse", "HEAD")))
	if err := os.WriteFile(document, []byte("head\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, source, "add", "--all")
	runGit(t, source, "commit", "-q", "-m", "head")
	head := strings.TrimSpace(string(runGit(t, source, "rev-parse", "HEAD")))
	runGit(t, source, "push", "-q", "origin", "main")
	runGit(t, root, "clone", "-q", "--depth=1", "--branch", "main", "file://"+remote, clone)
	if err := exec.Command("git", "-C", clone, "cat-file", "-e", base+"^{commit}").Run(); err == nil {
		t.Fatal("shallow checkout unexpectedly contains the base commit")
	}
	eventPath := writePullRequestEvent(t, clone, base, head)
	decision := Decide(clone, "pull_request", eventPath)
	if decision.Mode != "docs-only" || decision.Head != head {
		t.Fatalf("selector did not fetch missing base commit: %+v", decision)
	}
}

func TestRunDocsOnlyWritesExactResultBytesWithoutJunit(t *testing.T) {
	artifactDir := t.TempDir()
	junitDir := filepath.Join(artifactDir, "junit")
	if err := os.MkdirAll(junitDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(artifactDir, "gate-quality-result.json"), []byte("stale"), 0o644); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	calledMake := false
	head := strings.Repeat("b", 40)
	status := Run(Config{
		ArtifactDir: artifactDir,
		Output:      &stdout,
		ErrorOutput: &stderr,
		Decide: func() Decision {
			return Decision{Mode: "docs-only", Reason: "all_changes_document", Head: head}
		},
		RunMake: func(string, map[string]string) int {
			calledMake = true
			return 99
		},
	})
	if status != 0 || calledMake {
		t.Fatalf("Run status=%d make-called=%t stderr=%s", status, calledMake, stderr.String())
	}
	want := `{"schema":"gate-quality-result/v1","mode":"docs-only","stage":"tests","outcome":"not_started","failed_nodeids":null,"evidence":"not_applicable","flake_signal":"undetermined"}` + "\n"
	got, err := os.ReadFile(filepath.Join(artifactDir, "gate-quality-result.json"))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != want {
		t.Fatalf("docs-only result bytes = %q, want %q", got, want)
	}
	if got := stdout.String(); got != "GATE-QUALITY-DOCS-ONLY sha="+head+"\n" {
		t.Fatalf("docs-only stdout = %q", got)
	}
	if _, err := os.Stat(junitDir); !os.IsNotExist(err) {
		t.Fatalf("docs-only branch left junit directory: stat err=%v", err)
	}
}

func TestRunFullWritesEntryResultAndEvidenceBytes(t *testing.T) {
	artifactDir := t.TempDir()
	var stdout, stderr bytes.Buffer
	head := strings.Repeat("b", 40)
	merge := strings.Repeat("c", 40)
	var targets []string
	status := Run(Config{
		RepoRoot:    t.TempDir(),
		EventName:   "pull_request",
		ArtifactDir: artifactDir,
		MergeSHA:    merge,
		Output:      &stdout,
		ErrorOutput: &stderr,
		Decide: func() Decision {
			return Decision{Mode: "full", Reason: "non_document_change", Head: head}
		},
		RunMake: func(target string, env map[string]string) int {
			targets = append(targets, target)
			if target == "lint" {
				return 0
			}
			if env["GATE_QUALITY_JUNIT"] != filepath.Join(artifactDir, "junit", "go-test.xml") || env["GATE_QUALITY_FAILED_NODEIDS"] == "" {
				t.Fatalf("test target env = %v", env)
			}
			if err := os.MkdirAll(filepath.Dir(env["GATE_QUALITY_JUNIT"]), 0o755); err != nil {
				t.Fatal(err)
			}
			junitXML := `<testsuite name="go test" tests="1" failures="0" errors="0" skipped="0"><testcase classname="example" name="TestPass" time="0.001"></testcase></testsuite>` + "\n"
			if err := os.WriteFile(env["GATE_QUALITY_JUNIT"], []byte(junitXML), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(env["GATE_QUALITY_FAILED_NODEIDS"], []byte("[]\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			return 0
		},
	})
	if status != 0 || stderr.Len() != 0 {
		t.Fatalf("Run status=%d stderr=%s", status, stderr.String())
	}
	if strings.Join(targets, ",") != "lint,test" {
		t.Fatalf("make targets = %v", targets)
	}
	want := `{"schema":"gate-quality-result/v1","mode":"entry","stage":"tests","outcome":"passed","failed_nodeids":[],"evidence":"junit","flake_signal":"undetermined"}` + "\n"
	got, err := os.ReadFile(filepath.Join(artifactDir, "gate-quality-result.json"))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != want {
		t.Fatalf("full result bytes = %q, want %q", got, want)
	}
	if !strings.Contains(stdout.String(), "gate-quality: mode=full reason=non_document_change\n") || !strings.Contains(stdout.String(), "GATE-TESTED-EVIDENCE-V1 head_sha="+head+" merge_sha="+merge+" mode=entry\n") {
		t.Fatalf("full stdout missing mode/evidence: %q", stdout.String())
	}
}

func TestRunFullRecordsFailedNodeIDs(t *testing.T) {
	artifactDir := t.TempDir()
	var stdout, stderr bytes.Buffer
	status := Run(Config{
		ArtifactDir: artifactDir,
		Output:      &stdout,
		ErrorOutput: &stderr,
		Decide: func() Decision {
			return Decision{Mode: "full", Reason: "non_document_change"}
		},
		RunMake: func(target string, env map[string]string) int {
			if target == "lint" {
				return 0
			}
			if err := os.MkdirAll(filepath.Dir(env["GATE_QUALITY_JUNIT"]), 0o755); err != nil {
				t.Fatal(err)
			}
			junitXML := `<testsuite name="go test" tests="1" failures="1" errors="0" skipped="0"><testcase classname="example" name="TestBroken"><failure message="test failed">assertion</failure></testcase></testsuite>` + "\n"
			if err := os.WriteFile(env["GATE_QUALITY_JUNIT"], []byte(junitXML), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(env["GATE_QUALITY_FAILED_NODEIDS"], []byte(`["example::TestBroken"]`), 0o644); err != nil {
				t.Fatal(err)
			}
			return 1
		},
	})
	if status != 1 {
		t.Fatalf("Run status=%d, want 1", status)
	}
	want := `{"schema":"gate-quality-result/v1","mode":"entry","stage":"tests","outcome":"failed","failed_nodeids":["example::TestBroken"],"evidence":"junit","flake_signal":"undetermined"}` + "\n"
	got, err := os.ReadFile(filepath.Join(artifactDir, "gate-quality-result.json"))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != want {
		t.Fatalf("failed result bytes = %q, want %q", got, want)
	}
}

func TestRepositoryDocumentReferencesAreBlacklisted(t *testing.T) {
	root := filepath.Join("..", "..")
	if err := checkDocumentBlacklist(root, testedDocumentPaths); err != nil {
		t.Fatal(err)
	}
}

func TestDocumentBlacklistGuardFindsUnlistedFixtureRead(t *testing.T) {
	fixture, err := os.ReadFile(filepath.Join("testdata", "document_reader.go.txt"))
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "new_consumer_test.go"), fixture, 0o600); err != nil {
		t.Fatal(err)
	}
	err = checkDocumentBlacklist(root, nil)
	if err == nil || !strings.Contains(err.Error(), "docs/") || !strings.HasSuffix(err.Error(), ".md") {
		t.Fatalf("fixture guard error = %v, want it to fail on one unprotected docs path", err)
	}
}

func writePullRequestEvent(t *testing.T, root, base, head string) string {
	t.Helper()
	payload := map[string]any{
		"pull_request": map[string]any{
			"base": map[string]string{"sha": base},
			"head": map[string]string{"sha": head},
		},
	}
	data, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(root, "event.json")
	if err := os.WriteFile(file, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return file
}

func runGit(t *testing.T, directory string, args ...string) []byte {
	t.Helper()
	command := exec.Command("git", args...)
	command.Dir = directory
	output, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v: %s", args, err, output)
	}
	return output
}
