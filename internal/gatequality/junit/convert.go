package junit

import (
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"os"
	"sort"
	"strconv"
	"strings"
)

type goTestEvent struct {
	Action  string  `json:"Action"`
	Package string  `json:"Package"`
	Test    string  `json:"Test"`
	Output  string  `json:"Output"`
	Elapsed float64 `json:"Elapsed"`
}

type testCase struct {
	Package string
	Name    string
	Status  string
	Output  strings.Builder
	Elapsed float64
}

type packageResult struct {
	Status string
	Output strings.Builder
}

type xmlSuite struct {
	XMLName  xml.Name  `xml:"testsuite"`
	Name     string    `xml:"name,attr"`
	Tests    int       `xml:"tests,attr"`
	Failures int       `xml:"failures,attr"`
	Errors   int       `xml:"errors,attr"`
	Skipped  int       `xml:"skipped,attr"`
	Time     string    `xml:"time,attr"`
	Cases    []xmlCase `xml:"testcase"`
}

type xmlCase struct {
	ClassName string      `xml:"classname,attr"`
	Name      string      `xml:"name,attr"`
	Time      string      `xml:"time,attr"`
	Failure   *xmlFailure `xml:"failure,omitempty"`
	Skipped   *xmlSkipped `xml:"skipped,omitempty"`
}

type xmlFailure struct {
	Message string `xml:"message,attr"`
	Body    string `xml:",chardata"`
}

type xmlSkipped struct {
	Message string `xml:"message,attr,omitempty"`
}

// Convert consumes the actual go test -json stream and writes one JUnit report
// plus the failure node ids used by gate-quality-result.json.
func Convert(input io.Reader, junitPath, failedNodeIDsPath string, output io.Writer) error {
	decoder := json.NewDecoder(input)
	tests := map[string]*testCase{}
	packages := map[string]*packageResult{}
	for {
		var event goTestEvent
		err := decoder.Decode(&event)
		if err == io.EOF {
			break
		}
		if err != nil {
			return fmt.Errorf("decode go test JSON: %w", err)
		}
		if event.Package == "" {
			continue
		}
		pkg := packages[event.Package]
		if pkg == nil {
			pkg = &packageResult{}
			packages[event.Package] = pkg
		}
		if event.Test != "" {
			key := event.Package + "\x00" + event.Test
			caseResult := tests[key]
			if caseResult == nil {
				caseResult = &testCase{Package: event.Package, Name: event.Test}
				tests[key] = caseResult
			}
			switch event.Action {
			case "output":
				caseResult.Output.WriteString(event.Output)
				if output != nil {
					if _, err := io.WriteString(output, event.Output); err != nil {
						return err
					}
				}
			case "pass", "fail", "skip":
				caseResult.Status = event.Action
				caseResult.Elapsed = event.Elapsed
			}
			continue
		}
		if event.Action == "output" {
			pkg.Output.WriteString(event.Output)
			if output != nil {
				if _, err := io.WriteString(output, event.Output); err != nil {
					return err
				}
			}
		}
		if event.Action == "pass" || event.Action == "fail" {
			pkg.Status = event.Action
		}
	}

	ordered := make([]*testCase, 0, len(tests))
	for _, item := range tests {
		if item.Status == "" {
			return fmt.Errorf("go test JSON omitted terminal action for %s::%s", item.Package, item.Name)
		}
		ordered = append(ordered, item)
	}
	for packageName, result := range packages {
		if result.Status == "fail" && !packageHasFailedTest(tests, packageName) {
			item := &testCase{Package: packageName, Name: "go test package", Status: "fail"}
			item.Output.WriteString(result.Output.String())
			ordered = append(ordered, item)
		}
	}
	sort.Slice(ordered, func(i, j int) bool {
		if ordered[i].Package != ordered[j].Package {
			return ordered[i].Package < ordered[j].Package
		}
		return ordered[i].Name < ordered[j].Name
	})
	var suite xmlSuite
	suite.XMLName = xml.Name{Local: "testsuite"}
	suite.Name = "go test"
	failedIDs := []string{}
	for _, item := range ordered {
		xmlItem := xmlCase{ClassName: item.Package, Name: item.Name, Time: strconv.FormatFloat(item.Elapsed, 'f', 3, 64)}
		suite.Tests++
		switch item.Status {
		case "fail":
			suite.Failures++
			xmlItem.Failure = &xmlFailure{Message: "test failed", Body: item.Output.String()}
			failedIDs = append(failedIDs, item.Package+"::"+item.Name)
		case "skip":
			suite.Skipped++
			xmlItem.Skipped = &xmlSkipped{Message: "test skipped"}
		}
		suite.Cases = append(suite.Cases, xmlItem)
	}
	if suite.Tests == 0 || suite.Skipped >= suite.Tests {
		return fmt.Errorf("go test produced no non-skipped testcase")
	}
	data, err := xml.MarshalIndent(suite, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal junit: %w", err)
	}
	if err := os.WriteFile(junitPath, append([]byte(xml.Header), append(data, '\n')...), 0o644); err != nil {
		return fmt.Errorf("write junit report: %w", err)
	}
	sort.Strings(failedIDs)
	failedJSON, err := json.Marshal(failedIDs)
	if err != nil {
		return fmt.Errorf("marshal failed node ids: %w", err)
	}
	if err := os.WriteFile(failedNodeIDsPath, append(failedJSON, '\n'), 0o644); err != nil {
		return fmt.Errorf("write failed node ids: %w", err)
	}
	return nil
}

func packageHasFailedTest(tests map[string]*testCase, packageName string) bool {
	for _, item := range tests {
		if item.Package == packageName && item.Status == "fail" {
			return true
		}
	}
	return false
}
