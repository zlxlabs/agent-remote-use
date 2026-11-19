package node

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func repoFile(t *testing.T, elem ...string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(append([]string{".."}, elem...)...))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func releaseCreateAssets(t *testing.T) []string {
	t.Helper()
	lines := strings.Split(repoFile(t, ".github", "workflows", "release.yml"), "\n")
	var assets []string
	in := false
	for _, line := range lines {
		trim := strings.TrimSpace(line)
		if strings.HasPrefix(trim, "gh release create") {
			in = true
			continue
		}
		if !in {
			continue
		}
		if strings.HasPrefix(trim, "--title") {
			break
		}
		trim = strings.TrimSpace(strings.TrimSuffix(trim, "\\"))
		if trim == "" || trim == `"$RELEASE_TAG"` {
			continue
		}
		assets = append(assets, trim)
	}
	if len(assets) == 0 {
		t.Fatal("release.yml gh release create listed no assets")
	}
	return assets
}

// deployDocs lists every deployment guide the Release attachment contract
// applies to, with the sentence that introduces its verbatim attachment list.
var deployDocs = []struct {
	elem   []string // repo-relative path, split for repoFile
	marker string
}{
	{
		elem:   []string{"docs", "deploy.md"},
		marker: "The Release attachments below match `gh release create` in `.github/workflows/release.yml` verbatim:",
	},
	{
		elem:   []string{"docs", "deploy.zh-CN.md"},
		marker: "Release 附件与 `.github/workflows/release.yml` 的 `gh release create` 逐字一致：",
	},
}

func deployReleaseAssetList(t *testing.T, name, deploy, marker string) []string {
	t.Helper()
	i := strings.Index(deploy, marker)
	if i < 0 {
		t.Fatalf("%s must open with a Release attachment list aligned to release.yml", name)
	}
	rest := deploy[i+len(marker):]
	start := strings.Index(rest, "```")
	if start < 0 {
		t.Fatalf("%s attachment list is missing a fenced block", name)
	}
	rest = rest[start+3:]
	if n := strings.Index(rest, "\n"); n >= 0 {
		rest = rest[n+1:]
	}
	end := strings.Index(rest, "```")
	if end < 0 {
		t.Fatalf("%s attachment list fence is not closed", name)
	}
	var out []string
	for _, line := range strings.Split(rest[:end], "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		out = append(out, line)
	}
	if len(out) == 0 {
		t.Fatalf("%s attachment list is empty", name)
	}
	return out
}

func TestReleaseAssetsMatchDeployDownloads(t *testing.T) {
	producer := releaseCreateAssets(t)

	basenames := map[string]bool{}
	for _, a := range producer {
		if a == "dist/*" {
			basenames["SHA256SUMS"] = true
			continue
		}
		basenames[filepath.Base(a)] = true
	}

	for _, doc := range deployDocs {
		docName := doc.elem[len(doc.elem)-1]
		t.Run(docName, func(t *testing.T) {
			deploy := repoFile(t, doc.elem...)
			listed := deployReleaseAssetList(t, docName, deploy, doc.marker)
			if strings.Join(producer, "\n") != strings.Join(listed, "\n") {
				t.Fatalf("%s attachment list must match release.yml gh release create word-for-word\nrelease.yml:\n%s\n%s:\n%s", docName, strings.Join(producer, "\n"), docName, strings.Join(listed, "\n"))
			}

			inFence := false
			lang := ""
			for _, line := range strings.Split(deploy, "\n") {
				trim := strings.TrimSpace(line)
				if strings.HasPrefix(trim, "```") {
					if !inFence {
						inFence = true
						lang = strings.TrimSpace(strings.TrimPrefix(trim, "```"))
					} else {
						inFence = false
						lang = ""
					}
					continue
				}
				if !inFence {
					continue
				}
				switch lang {
				case "bash", "sh", "powershell":
					if strings.Contains(line, "packaging/") {
						t.Errorf("%s command still uses a source-tree path: %s", docName, strings.TrimSpace(line))
					}
				}
			}

			for _, asset := range []string{
				"aru-signing.zsh",
				"aru-gateway.service",
				"SHA256SUMS",
			} {
				if !basenames[asset] {
					t.Errorf("%s downloads %q but release.yml does not attach it", docName, asset)
				}
				if !strings.Contains(deploy, asset) {
					t.Errorf("%s never names downloaded file %q", docName, asset)
				}
			}
		})
	}
}

func TestREADMEBuildCommandIsHostPlatform(t *testing.T) {
	const hardcoded = "GOOS=linux GOARCH=amd64"
	for _, name := range []string{"README.md", "README.zh-CN.md"} {
		if strings.Contains(repoFile(t, name), hardcoded) {
			t.Errorf("%s still hardcodes %q in the Quick start build command", name, hardcoded)
		}
	}
}
