package junit

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestConvertWritesJUnitAndFailedNodeIDs(t *testing.T) {
	directory := t.TempDir()
	junitPath := filepath.Join(directory, "report.xml")
	failedPath := filepath.Join(directory, "failed.json")
	stream := strings.Join([]string{
		`{"Action":"run","Package":"example/pkg","Test":"TestWorks"}`,
		`{"Action":"output","Package":"example/pkg","Test":"TestWorks","Output":"ok\n"}`,
		`{"Action":"pass","Package":"example/pkg","Test":"TestWorks","Elapsed":0.002}`,
		`{"Action":"run","Package":"example/pkg","Test":"TestBroken"}`,
		`{"Action":"output","Package":"example/pkg","Test":"TestBroken","Output":"assertion failed\n"}`,
		`{"Action":"fail","Package":"example/pkg","Test":"TestBroken","Elapsed":0.003}`,
		`{"Action":"fail","Package":"example/pkg","Elapsed":0.005}`,
	}, "\n") + "\n"
	var testOutput bytes.Buffer
	if err := Convert(strings.NewReader(stream), junitPath, failedPath, &testOutput); err != nil {
		t.Fatal(err)
	}
	if testOutput.String() != "ok\nassertion failed\n" {
		t.Fatalf("forwarded go test output = %q", testOutput.String())
	}
	report, err := os.ReadFile(junitPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`tests="2"`, `failures="1"`, `errors="0"`, `skipped="0"`, `name="TestBroken"`, `assertion failed`} {
		if !strings.Contains(string(report), want) {
			t.Fatalf("JUnit report missing %q: %s", want, report)
		}
	}
	failedIDs, err := os.ReadFile(failedPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(failedIDs) != "[\"example/pkg::TestBroken\"]\n" {
		t.Fatalf("failed node ids bytes = %q", failedIDs)
	}
}

func TestConvertWritesEmptyFailureListAsArray(t *testing.T) {
	directory := t.TempDir()
	stream := "{\"Action\":\"run\",\"Package\":\"example/pkg\",\"Test\":\"TestWorks\"}\n{\"Action\":\"pass\",\"Package\":\"example/pkg\",\"Test\":\"TestWorks\"}\n"
	if err := Convert(strings.NewReader(stream), filepath.Join(directory, "report.xml"), filepath.Join(directory, "failed.json"), nil); err != nil {
		t.Fatal(err)
	}
	failedIDs, err := os.ReadFile(filepath.Join(directory, "failed.json"))
	if err != nil {
		t.Fatal(err)
	}
	if string(failedIDs) != "[]\n" {
		t.Fatalf("empty failed node ids bytes = %q, want empty JSON array", failedIDs)
	}
}

func TestConvertRecordsPackageBuildFailure(t *testing.T) {
	directory := t.TempDir()
	stream := "{\"Action\":\"output\",\"Package\":\"example/broken\",\"Output\":\"compile error\\n\"}\n{\"Action\":\"fail\",\"Package\":\"example/broken\"}\n"
	if err := Convert(strings.NewReader(stream), filepath.Join(directory, "report.xml"), filepath.Join(directory, "failed.json"), nil); err != nil {
		t.Fatal(err)
	}
	report, err := os.ReadFile(filepath.Join(directory, "report.xml"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(report), `name="go test package"`) || !strings.Contains(string(report), "compile error") {
		t.Fatalf("package failure missing from JUnit: %s", report)
	}
	failedIDs, err := os.ReadFile(filepath.Join(directory, "failed.json"))
	if err != nil {
		t.Fatal(err)
	}
	if string(failedIDs) != "[\"example/broken::go test package\"]\n" {
		t.Fatalf("package failure node id = %q", failedIDs)
	}
}

func TestConvertRejectsNoNonSkippedCases(t *testing.T) {
	for name, stream := range map[string]string{
		"empty":       "",
		"all skipped": "{\"Action\":\"run\",\"Package\":\"example/pkg\",\"Test\":\"TestSkipped\"}\n{\"Action\":\"skip\",\"Package\":\"example/pkg\",\"Test\":\"TestSkipped\"}\n",
	} {
		t.Run(name, func(t *testing.T) {
			directory := t.TempDir()
			err := Convert(strings.NewReader(stream), filepath.Join(directory, "report.xml"), filepath.Join(directory, "failed.json"), nil)
			if err == nil {
				t.Fatal("Convert accepted a report without a non-skipped testcase")
			}
		})
	}
}

func TestConvertRejectsMalformedStream(t *testing.T) {
	directory := t.TempDir()
	err := Convert(strings.NewReader("not-json\n"), filepath.Join(directory, "report.xml"), filepath.Join(directory, "failed.json"), nil)
	if err == nil {
		t.Fatal("Convert accepted malformed go test JSON")
	}
}
