package gatequality

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

const resultSchema = "gate-quality-result/v1"

// These paths are read or referenced by repository tests. Basename entries are
// suffix matches because some tests construct paths with filepath.Join.
var testedDocumentPaths = []string{
	"README.md",
	"README.zh-CN.md",
	"deploy.md",
	"deploy.zh-CN.md",
	"deploy-deltas.md",
	"m1-contract.md",
	"testdata/README.md",
}

type Decision struct {
	Mode   string
	Reason string
	Head   string
}

type eventPayload struct {
	PullRequest struct {
		Base struct {
			SHA string `json:"sha"`
		} `json:"base"`
		Head struct {
			SHA string `json:"sha"`
		} `json:"head"`
	} `json:"pull_request"`
}

var shaPattern = regexp.MustCompile(`^[0-9a-f]{40}$`)

// ClassifyPaths implements the only docs-only shortcut: every changed path
// must be documentation, and none may match a path read by a test.
func ClassifyPaths(changedPaths []string) Decision {
	if len(changedPaths) == 0 {
		return Decision{Mode: "full", Reason: "empty_changed_files"}
	}
	for _, changed := range changedPaths {
		if changed == "" || strings.HasPrefix(changed, "/") || strings.Contains(changed, "\\") || path.Clean(changed) != changed {
			return Decision{Mode: "full", Reason: "invalid_changed_path"}
		}
		if strings.HasPrefix(changed, "testdata/") || strings.HasPrefix(changed, "skills/") {
			return Decision{Mode: "full", Reason: "excluded_document_path"}
		}
		if isTestedDocument(changed) {
			return Decision{Mode: "full", Reason: "tested_document_change"}
		}
		if !strings.HasPrefix(changed, "docs/") && !strings.HasSuffix(changed, ".md") {
			return Decision{Mode: "full", Reason: "non_document_change"}
		}
	}
	return Decision{Mode: "docs-only", Reason: "all_changes_document"}
}

func isTestedDocument(candidate string) bool {
	return isProtected(candidate, testedDocumentPaths)
}

func isProtected(candidate string, blacklist []string) bool {
	for _, protected := range blacklist {
		if strings.ContainsAny(protected, "*?[") {
			matched, err := path.Match(protected, candidate)
			if err == nil && matched {
				return true
			}
			continue
		}
		if strings.Contains(protected, "/") {
			if candidate == protected {
				return true
			}
			continue
		}
		if path.Base(candidate) == protected {
			return true
		}
	}
	return false
}

// Decide reads the pull_request event and obtains the base-to-head changed paths.
// Any unavailable or malformed selector input is deliberately a full-suite decision.
func Decide(repoRoot, eventName, eventPath string) Decision {
	if eventName != "pull_request" {
		return Decision{Mode: "full", Reason: "event_not_pull_request"}
	}
	if eventPath == "" {
		return Decision{Mode: "full", Reason: "missing_event_path"}
	}
	raw, err := os.ReadFile(eventPath)
	if err != nil {
		return Decision{Mode: "full", Reason: "event_unavailable"}
	}
	var event eventPayload
	if err := json.Unmarshal(raw, &event); err != nil || !shaPattern.MatchString(event.PullRequest.Base.SHA) || !shaPattern.MatchString(event.PullRequest.Head.SHA) {
		return Decision{Mode: "full", Reason: "invalid_event_payload"}
	}
	changed, reason := gitChangedPaths(repoRoot, event.PullRequest.Base.SHA, event.PullRequest.Head.SHA)
	if reason != "" {
		return Decision{Mode: "full", Reason: reason}
	}
	decision := ClassifyPaths(changed)
	decision.Head = event.PullRequest.Head.SHA
	return decision
}

func gitChangedPaths(repoRoot, baseSHA, headSHA string) ([]string, string) {
	for _, commit := range []struct {
		sha   string
		label string
	}{{baseSHA, "base"}, {headSHA, "head"}} {
		probe := exec.Command("git", "cat-file", "-e", commit.sha+"^{commit}")
		probe.Dir = repoRoot
		probe.Stdout = io.Discard
		probe.Stderr = io.Discard
		if probe.Run() == nil {
			continue
		}
		fetch := exec.Command("git", "fetch", "--no-tags", "origin", commit.sha)
		fetch.Dir = repoRoot
		fetch.Stdout = io.Discard
		fetch.Stderr = io.Discard
		if err := fetch.Run(); err != nil {
			return nil, "git_fetch_" + commit.label + "_failed"
		}
		probe = exec.Command("git", "cat-file", "-e", commit.sha+"^{commit}")
		probe.Dir = repoRoot
		probe.Stdout = io.Discard
		probe.Stderr = io.Discard
		if err := probe.Run(); err != nil {
			return nil, "git_fetch_" + commit.label + "_failed"
		}
	}
	diff := exec.Command("git", "diff", "--no-renames", "--name-only", "-z", baseSHA, headSHA)
	diff.Dir = repoRoot
	var output bytes.Buffer
	diff.Stdout = &output
	diff.Stderr = io.Discard
	if err := diff.Run(); err != nil {
		return nil, "changed_files_unavailable"
	}
	parts := bytes.Split(output.Bytes(), []byte{0})
	changed := make([]string, 0, len(parts))
	for _, part := range parts {
		if len(part) != 0 {
			changed = append(changed, string(part))
		}
	}
	return changed, ""
}

type Result struct {
	Schema        string   `json:"schema"`
	Mode          string   `json:"mode"`
	Stage         string   `json:"stage"`
	Outcome       string   `json:"outcome"`
	FailedNodeIDs []string `json:"failed_nodeids"`
	Evidence      string   `json:"evidence"`
	FlakeSignal   string   `json:"flake_signal"`
}

type Config struct {
	RepoRoot    string
	EventName   string
	EventPath   string
	ArtifactDir string
	MergeSHA    string
	Output      io.Writer
	ErrorOutput io.Writer
	Decide      func() Decision
	RunMake     func(target string, env map[string]string) int
}

// Run is the producer entry used by the CLI and integration tests. It always
// writes the exact result artifact consumed by gate-v2 before returning.
func Run(config Config) int {
	out := config.Output
	if out == nil {
		out = os.Stdout
	}
	errOut := config.ErrorOutput
	if errOut == nil {
		errOut = os.Stderr
	}
	config.Output = out
	config.ErrorOutput = errOut
	if config.ArtifactDir == "" || !filepath.IsAbs(config.ArtifactDir) {
		fmt.Fprintln(errOut, "gate-quality: GATE_ARTIFACT_DIR must be an absolute path")
		return 1
	}
	if err := os.MkdirAll(config.ArtifactDir, 0o755); err != nil {
		fmt.Fprintf(errOut, "gate-quality: create artifact directory: %v\n", err)
		return 1
	}
	junitDir := filepath.Join(config.ArtifactDir, "junit")
	for _, stale := range []string{junitDir, filepath.Join(config.ArtifactDir, "gate-quality-result.json"), failedNodeIDsPath(config.ArtifactDir)} {
		if err := os.RemoveAll(stale); err != nil {
			fmt.Fprintf(errOut, "gate-quality: remove stale artifact %s: %v\n", stale, err)
			return 1
		}
	}

	decision := Decision{}
	if config.Decide != nil {
		decision = config.Decide()
	} else {
		decision = Decide(config.RepoRoot, config.EventName, config.EventPath)
	}
	if decision.Mode == "docs-only" {
		result := Result{Schema: resultSchema, Mode: "docs-only", Stage: "tests", Outcome: "not_started", FailedNodeIDs: nil, Evidence: "not_applicable", FlakeSignal: "undetermined"}
		if err := writeResult(config.ArtifactDir, result); err != nil {
			fmt.Fprintf(errOut, "gate-quality: write result: %v\n", err)
			return 1
		}
		fmt.Fprintf(out, "GATE-QUALITY-DOCS-ONLY sha=%s\n", decision.Head)
		return 0
	}
	if decision.Reason == "" {
		decision.Reason = "selector_unavailable"
	}
	fmt.Fprintf(out, "gate-quality: mode=full reason=%s\n", decision.Reason)

	result := Result{Schema: resultSchema, Mode: "entry", Stage: "lint", Outcome: "not_started", FailedNodeIDs: nil, Evidence: "not_applicable", FlakeSignal: "undetermined"}
	status := runMake(config, "lint", nil)
	if status != 0 {
		result.Outcome = "failed"
		if err := writeResult(config.ArtifactDir, result); err != nil {
			fmt.Fprintf(errOut, "gate-quality: write result: %v\n", err)
			return 1
		}
		return status
	}

	result.Stage = "tests"
	result.Evidence = "junit_missing"
	if err := os.MkdirAll(junitDir, 0o755); err != nil {
		fmt.Fprintf(errOut, "gate-quality: create junit directory: %v\n", err)
		result.Outcome = "failed"
		if writeErr := writeResult(config.ArtifactDir, result); writeErr != nil {
			fmt.Fprintf(errOut, "gate-quality: write result: %v\n", writeErr)
		}
		return 1
	}
	junitPath := filepath.Join(junitDir, "go-test.xml")
	nodeIDsPath := failedNodeIDsPath(config.ArtifactDir)
	testEnv := map[string]string{
		"GATE_QUALITY_JUNIT":          junitPath,
		"GATE_QUALITY_FAILED_NODEIDS": nodeIDsPath,
	}
	status = runMake(config, "test", testEnv)
	junitInfo, junitErr := os.Stat(junitPath)
	junitExists := junitErr == nil && !junitInfo.IsDir()
	nodeIDs, nodeErr := readFailedNodeIDs(nodeIDsPath)
	result.Outcome = "failed"
	if junitExists {
		result.Evidence = "junit"
	}
	if nodeErr == nil {
		result.FailedNodeIDs = nodeIDs
	}
	if status == 0 && junitExists && nodeErr == nil && nodeIDs != nil && len(nodeIDs) == 0 {
		result.Outcome = "passed"
	} else if status == 0 {
		fmt.Fprintf(errOut, "gate-quality: mode=full reason=test_report_unqualified\n")
		status = 1
	}
	if err := writeResult(config.ArtifactDir, result); err != nil {
		fmt.Fprintf(errOut, "gate-quality: write result: %v\n", err)
		return 1
	}
	if result.Outcome == "passed" && config.EventName == "pull_request" && shaPattern.MatchString(decision.Head) && shaPattern.MatchString(config.MergeSHA) {
		fmt.Fprintf(out, "GATE-TESTED-EVIDENCE-V1 head_sha=%s merge_sha=%s mode=entry\n", decision.Head, config.MergeSHA)
	}
	return status
}

func runMake(config Config, target string, extra map[string]string) int {
	if config.RunMake != nil {
		return config.RunMake(target, extra)
	}
	command := exec.Command("make", target)
	command.Dir = config.RepoRoot
	command.Stdout = config.Output
	command.Stderr = config.ErrorOutput
	command.Env = os.Environ()
	for name, value := range extra {
		command.Env = append(command.Env, name+"="+value)
	}
	if err := command.Run(); err != nil {
		var exitError *exec.ExitError
		if errors.As(err, &exitError) {
			return exitError.ExitCode()
		}
		fmt.Fprintf(config.ErrorOutput, "gate-quality: run make %s: %v\n", target, err)
		return 1
	}
	return 0
}

func failedNodeIDsPath(artifactDir string) string {
	return filepath.Join(artifactDir, "gate-quality-failed-nodeids.json")
}

func writeResult(artifactDir string, result Result) error {
	data, err := json.Marshal(result)
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(artifactDir, "gate-quality-result.json"), append(data, '\n'), 0o644)
}

func readFailedNodeIDs(file string) ([]string, error) {
	data, err := os.ReadFile(file)
	if err != nil {
		return nil, err
	}
	var ids []string
	if err := json.Unmarshal(data, &ids); err != nil {
		return nil, err
	}
	if ids == nil {
		return nil, errors.New("failed node ids must be a JSON array")
	}
	sort.Strings(ids)
	return ids, nil
}

var markdownPathReference = regexp.MustCompile(`(?:docs/[[:alnum:]_.*/-]+|(?:[[:alnum:]_.-]+/)*[[:alnum:]_.-]+\.md)`)
var embedDirective = regexp.MustCompile(`^\s*//go:embed\s+(.+)$`)

// findDocumentReferences scans every Go test source and every go:embed directive.
// The fixture-root parameter makes the guard testable against newly-added consumers.
func findDocumentReferences(root string) ([]string, error) {
	references := map[string]struct{}{}
	err := filepath.WalkDir(root, func(file string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() {
			if file != root && entry.Name() == ".git" {
				return filepath.SkipDir
			}
			return nil
		}
		name := entry.Name()
		isTest := strings.HasSuffix(name, "_test.go")
		isGo := strings.HasSuffix(name, ".go")
		if !isTest && !isGo {
			return nil
		}
		content, err := os.ReadFile(file)
		if err != nil {
			return err
		}
		if isTest {
			for _, match := range markdownPathReference.FindAll(content, -1) {
				references[filepath.ToSlash(strings.TrimPrefix(string(match), "./"))] = struct{}{}
			}
		}
		if isGo {
			for _, line := range strings.Split(string(content), "\n") {
				match := embedDirective.FindStringSubmatch(line)
				if len(match) != 2 {
					continue
				}
				for _, pattern := range strings.Fields(match[1]) {
					for _, reference := range markdownPathReference.FindAllString(pattern, -1) {
						references[filepath.ToSlash(reference)] = struct{}{}
					}
				}
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	result := make([]string, 0, len(references))
	for reference := range references {
		result = append(result, reference)
	}
	sort.Strings(result)
	return result, nil
}

func unblacklistedReferences(root string, blacklist []string) ([]string, error) {
	references, err := findDocumentReferences(root)
	if err != nil {
		return nil, err
	}
	var missing []string
	for _, reference := range references {
		if !isProtected(reference, blacklist) {
			missing = append(missing, reference)
		}
	}
	return missing, nil
}

func checkDocumentBlacklist(root string, blacklist []string) error {
	missing, err := unblacklistedReferences(root, blacklist)
	if err != nil {
		return err
	}
	if len(missing) != 0 {
		return fmt.Errorf("document references missing from blacklist: %s", strings.Join(missing, ", "))
	}
	return nil
}
