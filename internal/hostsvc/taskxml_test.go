package hostsvc

import "testing"

// Task Scheduler queries should accept a leading XML declaration, but not
// instructions or other markup appended after the task root.
func TestWindowsTaskXMLRejectsTrailingComment(t *testing.T) {
	for _, data := range []string{
		"<Task/><!-- extra -->",
		"<Task/><?extra data?>",
		"<Task/><!DOCTYPE extra>",
	} {
		if err := validateWindowsTaskXML([]byte(data)); err == nil {
			t.Fatalf("trailing markup %q must be rejected", data)
		}
	}
	if err := validateWindowsTaskXML([]byte(`<?xml version="1.0"?><Task/>`)); err != nil {
		t.Fatalf("leading XML declaration must be allowed, got %v", err)
	}
}
