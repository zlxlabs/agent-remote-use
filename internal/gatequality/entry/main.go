package main

import (
	"os"

	"github.com/zlxlabs/agent-remote-use/internal/gatequality"
)

func main() {
	os.Exit(gatequality.Run(gatequality.Config{
		RepoRoot:    ".",
		EventName:   os.Getenv("GITHUB_EVENT_NAME"),
		EventPath:   os.Getenv("GITHUB_EVENT_PATH"),
		ArtifactDir: os.Getenv("GATE_ARTIFACT_DIR"),
		MergeSHA:    os.Getenv("GITHUB_SHA"),
		Output:      os.Stdout,
		ErrorOutput: os.Stderr,
	}))
}
