package client

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestMCPInitializeInstructions(t *testing.T) {
	responses := serveMsgs(t, nil, initReq(1))
	if len(responses) != 1 {
		t.Fatalf("initialize responses=%d want=1", len(responses))
	}
	var response struct {
		Result struct {
			Instructions string `json:"instructions"`
		} `json:"result"`
	}
	if err := json.Unmarshal(mustMarshal(t, responses[0]), &response); err != nil {
		t.Fatal(err)
	}
	instructions := response.Result.Instructions
	if strings.TrimSpace(instructions) == "" {
		t.Fatal("initialize response has no instructions")
	}
	for _, required := range []string{"RESULT_UNKNOWN", "call_result", "never resend", "device_tools", "parameters", "aru-file:<id>", "release the lease"} {
		if !strings.Contains(instructions, required) {
			t.Errorf("initialize instructions %q do not contain %q", instructions, required)
		}
	}
}
