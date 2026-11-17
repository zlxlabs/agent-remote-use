// Package gatequality decides whether a pull request may skip the full lint
// and test suite because every changed file is a Markdown document that no
// test or go:embed directive reads, runs the suite otherwise, and writes the
// result file consumed by gate-v2.
package gatequality

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

const (
	modeDocsOnly = "docs-only"
	modeFull     = "full"
	resultSchema = "gate-quality-result/v1"
	resultFile   = "gate-quality-result.json"
)

// documentBlacklist holds .md basenames that tests reference as string
// literals or that go:embed directives pull in; basename matching mirrors how
// tests build document paths with filepath.Join. The guard in
// blacklist_guard_test.go keeps this list complete.
var documentBlacklist = []string{
	"README.md",
	"README.zh-CN.md",
	"deploy.md",
	"deploy.zh-CN.md",
}

// Decision is the shortcut verdict for one pull request.
type Decision struct {
	Mode   string
	Reason string
	Head   string
}

// Result is the gate-quality-result/v1 file read by gate-v2; the field order
// is pinned by byte-exact tests.
type Result struct {
	Schema        string   `json:"schema"`
	Mode          string   `json:"mode"`
	Stage         string   `json:"stage"`
	Outcome       string   `json:"outcome"`
	Evidence      string   `json:"evidence"`
	FlakeSignal   string   `json:"flake_signal"`
	FailedNodeIDs []string `json:"failed_nodeids"`
}

// Config carries the runtime inputs; Decide and RunMake are injectable so
// tests never execute git or make.
type Config struct {
	RepoRoot    string
	EventName   string
	EventPath   string
	ArtifactDir string
	Stdout      io.Writer
	Stderr      io.Writer
	Decide      func() Decision
	RunMake     func(target string) int
}

var shaPattern = regexp.MustCompile(`^[0-9a-f]{40}$`)

// Run decides, runs lint and tests in full mode, writes the result file when
// an artifact directory is configured, and returns the process exit code.
func Run(config Config) int {
	var decision Decision
	if config.Decide != nil {
		decision = config.Decide()
	} else {
		decision = Decide(config.RepoRoot, config.EventName, config.EventPath)
	}
	if decision.Mode == modeDocsOnly {
		if !persistResult(config, newResult(modeDocsOnly, "tests", "not_started")) {
			return 1
		}
		fmt.Fprintf(config.Stdout, "GATE-QUALITY-DOCS-ONLY sha=%s\n", decision.Head)
		return 0
	}
	fmt.Fprintf(config.Stdout, "gate-quality: mode=full reason=%s\n", decision.Reason)
	if status := runMake(config, "lint"); status != 0 {
		persistResult(config, newResult(modeFull, "lint", "failed"))
		return status
	}
	status := runMake(config, "test")
	outcome := "passed"
	if status != 0 {
		outcome = "failed"
	}
	if !persistResult(config, newResult(modeFull, "tests", outcome)) {
		return 1
	}
	return status
}

// newResult fills the gate-v2 contract fields; failed_nodeids stays JSON null.
func newResult(mode, stage, outcome string) Result {
	return Result{
		Schema:      resultSchema,
		Mode:        mode,
		Stage:       stage,
		Outcome:     outcome,
		Evidence:    "not_applicable",
		FlakeSignal: "undetermined",
	}
}

// persistResult writes the result file and reports whether the consumer
// contract is satisfied; write failures are logged, never swallowed.
func persistResult(config Config, result Result) bool {
	if config.ArtifactDir == "" {
		return true
	}
	data, err := json.Marshal(result)
	if err == nil {
		err = os.WriteFile(filepath.Join(config.ArtifactDir, resultFile), append(data, '\n'), 0o644)
	}
	if err != nil {
		fmt.Fprintf(config.Stderr, "gate-quality: write result: %v\n", err)
	}
	return err == nil
}

// Decide reads the pull_request event payload and diffs base...head. Any
// unavailable or malformed input is a full-suite decision, never a shortcut.
func Decide(repoRoot, eventName, eventPath string) Decision {
	if eventName != "pull_request" {
		return Decision{Mode: modeFull, Reason: "event_not_pull_request"}
	}
	if eventPath == "" {
		return Decision{Mode: modeFull, Reason: "event_payload_missing"}
	}
	raw, err := os.ReadFile(eventPath)
	if err != nil {
		return Decision{Mode: modeFull, Reason: "event_payload_missing"}
	}
	var payload struct {
		PullRequest struct {
			Base, Head struct {
				SHA string `json:"sha"`
			}
		} `json:"pull_request"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil ||
		!shaPattern.MatchString(payload.PullRequest.Base.SHA) ||
		!shaPattern.MatchString(payload.PullRequest.Head.SHA) {
		return Decision{Mode: modeFull, Reason: "event_payload_invalid"}
	}
	paths, reason := changedPaths(repoRoot, payload.PullRequest.Base.SHA, payload.PullRequest.Head.SHA)
	if reason != "" {
		return Decision{Mode: modeFull, Reason: reason}
	}
	decision := ClassifyPaths(paths, documentBlacklist)
	decision.Head = payload.PullRequest.Head.SHA
	return decision
}

// changedPaths diffs the pull request merge base; missing commits are fetched
// once. A non-empty reason marks the list as unavailable.
func changedPaths(repoRoot, baseSHA, headSHA string) ([]string, string) {
	for _, sha := range []string{baseSHA, headSHA} {
		if commitPresent(repoRoot, sha) {
			continue
		}
		fetch := exec.Command("git", "fetch", "--no-tags", "origin", sha)
		fetch.Dir = repoRoot
		if err := fetch.Run(); err != nil || !commitPresent(repoRoot, sha) {
			return nil, "git_fetch_failed"
		}
	}
	diff := exec.Command("git", "diff", "--no-renames", "--name-only", "-z", baseSHA+"..."+headSHA)
	diff.Dir = repoRoot
	var output bytes.Buffer
	diff.Stdout = &output
	if err := diff.Run(); err != nil {
		return nil, "git_diff_failed"
	}
	var paths []string
	for _, entry := range bytes.Split(output.Bytes(), []byte{0}) {
		if len(entry) != 0 {
			paths = append(paths, string(entry))
		}
	}
	if len(paths) == 0 {
		return nil, "git_diff_empty"
	}
	return paths, ""
}

func commitPresent(repoRoot, sha string) bool {
	probe := exec.Command("git", "cat-file", "-e", sha+"^{commit}")
	probe.Dir = repoRoot
	return probe.Run() == nil
}

// ClassifyPaths grants the shortcut only when every changed path is a
// Markdown document outside any testdata/ or skills/ directory whose basename
// is not blacklisted.
func ClassifyPaths(paths []string, blacklist []string) Decision {
	if len(paths) == 0 {
		return Decision{Mode: modeFull, Reason: "git_diff_empty"}
	}
	for _, changed := range paths {
		if hasExcludedDir(changed) {
			return Decision{Mode: modeFull, Reason: "changed_path_excluded_dir"}
		}
		if !strings.HasSuffix(changed, ".md") {
			return Decision{Mode: modeFull, Reason: "changed_path_not_markdown"}
		}
		if slices.Contains(blacklist, path.Base(changed)) {
			return Decision{Mode: modeFull, Reason: "changed_path_tested_document"}
		}
	}
	return Decision{Mode: modeDocsOnly}
}

// hasExcludedDir reports whether any directory segment is testdata or skills.
func hasExcludedDir(changed string) bool {
	segments := strings.Split(changed, "/")
	for _, segment := range segments[:len(segments)-1] {
		if segment == "testdata" || segment == "skills" {
			return true
		}
	}
	return false
}

func runMake(config Config, target string) int {
	if config.RunMake != nil {
		return config.RunMake(target)
	}
	command := exec.Command("make", target)
	command.Dir = config.RepoRoot
	command.Stdout = config.Stdout
	command.Stderr = config.Stderr
	if err := command.Run(); err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return exitErr.ExitCode()
		}
		fmt.Fprintf(config.Stderr, "gate-quality: run make %s: %v\n", target, err)
		return 1
	}
	return 0
}
