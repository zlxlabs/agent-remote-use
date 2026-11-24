//go:build !windows

package ego

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestRunScriptOmitsOutputWhenFileNotWritten(t *testing.T) {
	a, dir, _ := newFixtureAdapter(t, "")
	t.Setenv("EGO_FAKE_SKIP_OUTPUT", "1")
	stale := filepath.Join(dir, "leases", "L1", "out", "result.bin")
	if err := os.MkdirAll(filepath.Dir(stale), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(stale, []byte("stale-from-previous-call"), 0o600); err != nil {
		t.Fatal(err)
	}
	output := filepath.Join(dir, "leases", "L1", "out", "D-missing", "result.bin")
	a.LeaseGranted("L1")
	params, _ := json.Marshal(Params{Script: `console.log("hello")`, Output: output})
	internal, _ := json.Marshal(Internal{Params: params, LeaseID: "L1", DispatchID: "D-missing"})
	got, err := a.Invoke("run_script", internal)
	if err != nil {
		t.Fatal(err)
	}
	var result Result
	if err := json.Unmarshal(got, &result); err != nil {
		t.Fatal(err)
	}
	if result.Output != "" {
		t.Fatalf("output=%q, want empty when this call wrote nothing", result.Output)
	}
}

func TestRunScriptFillsOutputOnlyWhenRegularFileExists(t *testing.T) {
	a, dir, _ := newFixtureAdapter(t, "")
	output := filepath.Join(dir, "leases", "L1", "out", "D-wrote", "result.bin")
	if err := os.MkdirAll(filepath.Dir(output), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("EGO_FAKE_OUTPUT_PATH", output)
	a.LeaseGranted("L1")
	params, _ := json.Marshal(Params{Script: `console.log("hello")`, Output: output})
	internal, _ := json.Marshal(Internal{Params: params, LeaseID: "L1", DispatchID: "D-wrote"})
	got, err := a.Invoke("run_script", internal)
	if err != nil {
		t.Fatal(err)
	}
	var result Result
	if err := json.Unmarshal(got, &result); err != nil {
		t.Fatal(err)
	}
	if result.Output != output {
		t.Fatalf("output=%q want %q", result.Output, output)
	}
}
