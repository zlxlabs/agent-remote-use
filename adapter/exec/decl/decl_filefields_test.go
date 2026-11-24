package decl

import (
	"reflect"
	"testing"
)

func TestDeclarationOutputFileFieldsIncludeCompleteStreams(t *testing.T) {
	got := Declaration.Actions[0].FileFields.Output
	want := []string{"stdout_overflow", "stderr_overflow", "stdout_file", "stderr_file"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("FileFields.Output=%q want %q", got, want)
	}
}
