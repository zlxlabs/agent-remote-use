package main

import (
	"fmt"
	"os"

	"github.com/zlxlabs/agent-remote-use/internal/gatequality/junit"
)

func main() {
	junitPath := os.Getenv("GATE_QUALITY_JUNIT")
	failedNodeIDsPath := os.Getenv("GATE_QUALITY_FAILED_NODEIDS")
	if junitPath == "" || failedNodeIDsPath == "" {
		fmt.Fprintln(os.Stderr, "gate-quality: junit output paths are required")
		os.Exit(2)
	}
	if err := junit.Convert(os.Stdin, junitPath, failedNodeIDsPath, os.Stdout); err != nil {
		fmt.Fprintf(os.Stderr, "gate-quality: convert go test report: %v\n", err)
		os.Exit(1)
	}
}
