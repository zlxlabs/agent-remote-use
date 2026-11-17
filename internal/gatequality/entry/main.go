// Command entry adapts the runner environment to the gatequality Config and
// runs it as the scripts/gate-quality host process.
package main

import (
	"fmt"
	"os"

	"github.com/zlxlabs/agent-remote-use/internal/gatequality"
)

func main() {
	repoRoot, err := os.Getwd()
	if err != nil {
		fmt.Fprintf(os.Stderr, "gate-quality: resolve working directory: %v\n", err)
		os.Exit(1)
	}
	os.Exit(gatequality.Run(gatequality.Config{
		RepoRoot:    repoRoot,
		EventName:   os.Getenv("GITHUB_EVENT_NAME"),
		EventPath:   os.Getenv("GITHUB_EVENT_PATH"),
		ArtifactDir: os.Getenv("GATE_ARTIFACT_DIR"),
		Stdout:      os.Stdout,
		Stderr:      os.Stderr,
	}))
}
