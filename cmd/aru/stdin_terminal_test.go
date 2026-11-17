package main

import (
	"os"
	"testing"
)

func TestStdinIsTerminalReturnsFalseForNonTerminalInputs(t *testing.T) {
	pipeReader, pipeWriter, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		pipeReader.Close()
		pipeWriter.Close()
	})

	regularFile, err := os.CreateTemp(t.TempDir(), "stdin-regular-file-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { regularFile.Close() })

	for _, input := range []struct {
		name string
		file *os.File
	}{
		{name: "pipe", file: pipeReader},
		{name: "regular file", file: regularFile},
	} {
		t.Run(input.name, func(t *testing.T) {
			previousStdin := os.Stdin
			os.Stdin = input.file
			t.Cleanup(func() { os.Stdin = previousStdin })

			if stdinIsTerminal() {
				t.Fatalf("stdinIsTerminal() = true for %s", input.name)
			}
		})
	}
}
