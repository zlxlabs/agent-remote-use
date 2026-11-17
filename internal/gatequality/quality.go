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
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"io/fs"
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

// documentBlacklist holds .md basenames that tests or go:embed directives
// reference. Basename matching mirrors how tests build document paths with
// filepath.Join, so any change to one of these documents runs the full suite.
// The guard TestBlacklistCoversReferencedDocuments keeps this list complete.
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

// Result is the gate-quality-result/v1 file read by gate-v2. The field order
// is pinned by tests that compare the written bytes against the contract.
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
		if err := writeResult(config.ArtifactDir, docsOnlyResult()); err != nil {
			fmt.Fprintf(config.Stderr, "gate-quality: write result: %v\n", err)
			return 1
		}
		fmt.Fprintf(config.Stdout, "GATE-QUALITY-DOCS-ONLY sha=%s\n", decision.Head)
		return 0
	}
	fmt.Fprintf(config.Stdout, "gate-quality: mode=full reason=%s\n", decision.Reason)
	if status := runMake(config, "lint"); status != 0 {
		return persistResult(config, fullResult("lint", "failed"), status)
	}
	status := runMake(config, "test")
	outcome := "passed"
	if status != 0 {
		outcome = "failed"
	}
	return persistResult(config, fullResult("tests", outcome), status)
}

func persistResult(config Config, result Result, status int) int {
	if err := writeResult(config.ArtifactDir, result); err != nil {
		fmt.Fprintf(config.Stderr, "gate-quality: write result: %v\n", err)
		return 1
	}
	return status
}

func docsOnlyResult() Result {
	return Result{
		Schema:      resultSchema,
		Mode:        modeDocsOnly,
		Stage:       "tests",
		Outcome:     "not_started",
		Evidence:    "not_applicable",
		FlakeSignal: "undetermined",
	}
}

func fullResult(stage, outcome string) Result {
	return Result{
		Schema:      resultSchema,
		Mode:        modeFull,
		Stage:       stage,
		Outcome:     outcome,
		Evidence:    "not_applicable",
		FlakeSignal: "undetermined",
	}
}

func writeResult(artifactDir string, result Result) error {
	if artifactDir == "" {
		return nil
	}
	data, err := json.Marshal(result)
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(artifactDir, resultFile), append(data, '\n'), 0o644)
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
	var payload eventPayload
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
// once. A non-empty reason marks the list as unavailable and the caller falls
// back to full mode.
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
// is not blacklisted; documents under docs/ that tests read are blacklisted.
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

func hasExcludedDir(changed string) bool {
	segments := strings.Split(changed, "/")
	for _, segment := range segments[:len(segments)-1] {
		if segment == "testdata" || segment == "skills" {
			return true
		}
	}
	return false
}

// CheckBlacklist verifies the blacklist against the repository: every .md
// file whose basename appears in a _test.go string literal or a //go:embed
// directive (wildcard embeds cover every matching document) must be listed.
// The guard's own package directory is excluded from the scan to avoid
// matching its fixtures.
func CheckBlacklist(repoRoot string, blacklist []string) error {
	referenced, err := scanDocumentReferences(repoRoot)
	if err != nil {
		return err
	}
	names := make([]string, 0, len(referenced))
	for name := range referenced {
		names = append(names, name)
	}
	slices.Sort(names)
	var missing []string
	for _, name := range names {
		if !slices.Contains(blacklist, name) {
			missing = append(missing, name)
		}
	}
	if len(missing) != 0 {
		return fmt.Errorf("documents referenced by tests or go:embed but missing from the blacklist: %s", strings.Join(missing, ", "))
	}
	return nil
}

// scanDocumentReferences collects the basenames of repository documents that
// test code or embed directives reference. String literals are only scanned
// in _test.go files; embed directives are scanned in every Go file.
func scanDocumentReferences(repoRoot string) (map[string]bool, error) {
	var docs []string
	literalTexts := map[string]bool{}
	var embedPatterns []string
	err := filepath.WalkDir(repoRoot, func(file string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(repoRoot, file)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if entry.IsDir() {
			if rel == ".git" || rel == "internal/gatequality" {
				return filepath.SkipDir
			}
			return nil
		}
		switch {
		case strings.HasSuffix(rel, ".md"):
			docs = append(docs, rel)
		case strings.HasSuffix(rel, ".go"):
			literals, patterns, err := scanGoFile(file, strings.HasSuffix(rel, "_test.go"))
			if err != nil {
				return err
			}
			for _, literal := range literals {
				literalTexts[literal] = true
			}
			embedPatterns = append(embedPatterns, patterns...)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	referenced := map[string]bool{}
	for _, doc := range docs {
		base := path.Base(doc)
		for literal := range literalTexts {
			if strings.Contains(literal, base) {
				referenced[base] = true
				break
			}
		}
		if referenced[base] {
			continue
		}
		for _, pattern := range embedPatterns {
			if matched, _ := path.Match(pattern, doc); matched {
				referenced[base] = true
				break
			}
			if matched, _ := path.Match(pattern, base); matched {
				referenced[base] = true
				break
			}
		}
	}
	return referenced, nil
}

// scanGoFile parses one Go file and returns its string literal texts (test
// files only) and go:embed directive patterns (any Go file). Files without a
// potential embed directive are not parsed.
func scanGoFile(file string, isTest bool) (literals []string, embeds []string, err error) {
	raw, err := os.ReadFile(file)
	if err != nil {
		return nil, nil, err
	}
	if !isTest && !bytes.Contains(raw, []byte("//go:embed")) {
		return nil, nil, nil
	}
	parsed, err := parser.ParseFile(token.NewFileSet(), file, raw, parser.ParseComments)
	if err != nil {
		return nil, nil, err
	}
	if isTest {
		ast.Inspect(parsed, func(node ast.Node) bool {
			if lit, ok := node.(*ast.BasicLit); ok && lit.Kind == token.STRING {
				literals = append(literals, lit.Value)
			}
			return true
		})
	}
	for _, group := range parsed.Comments {
		for _, comment := range group.List {
			directive, ok := strings.CutPrefix(comment.Text, "//go:embed")
			if !ok {
				continue
			}
			for _, field := range strings.Fields(directive) {
				field = strings.Trim(field, `"`)
				embeds = append(embeds, strings.TrimPrefix(field, "all:"))
			}
		}
	}
	return literals, embeds, nil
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
