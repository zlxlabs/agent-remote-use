package gatequality

import (
	"bytes"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// Guard code lives only in _test.go per the task contract: it is never built
// into the entry binary.

// CheckBlacklist verifies the blacklist against the repository: every .md
// file whose basename appears in a _test.go string literal or a //go:embed
// directive (wildcard embeds cover every matching document) must be listed.
// The guard's own package directory is excluded to avoid matching its
// fixtures.
func CheckBlacklist(repoRoot string, blacklist []string) error {
	referenced, err := scanDocumentReferences(repoRoot)
	if err != nil {
		return err
	}
	var missing []string
	for _, name := range slices.Sorted(maps.Keys(referenced)) {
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
// test code or embed directives reference.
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
// files only) and go:embed directive patterns (any Go file).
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

func TestBlacklistCoversReferencedDocuments(t *testing.T) {
	packageDir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := CheckBlacklist(filepath.Join(packageDir, "..", ".."), documentBlacklist); err != nil {
		t.Fatalf("document blacklist is stale: %v", err)
	}
}

func TestCheckBlacklistScansFixtures(t *testing.T) {
	t.Run("string literal flagged until blacklisted", func(t *testing.T) {
		root := t.TempDir()
		writeFile(t, filepath.Join(root, "x.md"), "# x\n")
		writeFile(t, filepath.Join(root, "pkg", "a_test.go"), "package pkg\n\nvar ref = \"x.md\"\n")
		err := CheckBlacklist(root, nil)
		if err == nil || !strings.Contains(err.Error(), "x.md") {
			t.Fatalf("guard error = %v, want it to name x.md", err)
		}
		if err := CheckBlacklist(root, []string{"x.md"}); err != nil {
			t.Fatalf("blacklisted literal must pass: %v", err)
		}
	})
	t.Run("comment mention is not a reference", func(t *testing.T) {
		root := t.TempDir()
		writeFile(t, filepath.Join(root, "z.md"), "# z\n")
		writeFile(t, filepath.Join(root, "pkg", "a_test.go"), "package pkg\n\n// see z.md for details\nvar ref = \"other\"\n")
		if err := CheckBlacklist(root, nil); err != nil {
			t.Fatalf("comments must not trigger the guard: %v", err)
		}
	})
	t.Run("wildcard and directory glob embeds cover documents", func(t *testing.T) {
		root := t.TempDir()
		writeFile(t, filepath.Join(root, "docs", "y.md"), "# y\n")
		writeFile(t, filepath.Join(root, "docs", "w.md"), "# w\n")
		writeFile(t, filepath.Join(root, "e_test.go"), "package e\n\n//go:embed *.md\nvar docs embed.FS\n\n//go:embed docs/*.md\nvar more embed.FS\n")
		err := CheckBlacklist(root, nil)
		if err == nil || !strings.Contains(err.Error(), "y.md") || !strings.Contains(err.Error(), "w.md") {
			t.Fatalf("guard error = %v, want it to name y.md and w.md", err)
		}
	})
	t.Run("guard package directory is excluded on both sides", func(t *testing.T) {
		root := t.TempDir()
		writeFile(t, filepath.Join(root, "internal", "gatequality", "testdata", "skip.md"), "# skip\n")
		writeFile(t, filepath.Join(root, "internal", "gatequality", "quality_test.go"), "package gatequality\n\nvar ref = \"skip.md\"\n")
		writeFile(t, filepath.Join(root, "real.md"), "# real\n")
		writeFile(t, filepath.Join(root, "internal", "gatequality", "other_test.go"), "package gatequality\n\nvar ref = \"real.md\"\n")
		if err := CheckBlacklist(root, nil); err != nil {
			t.Fatalf("guard package must be excluded from its own scan: %v", err)
		}
	})
}
