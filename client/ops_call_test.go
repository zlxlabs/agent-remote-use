package client

import (
	"testing"

	"github.com/zlxlabs/agent-remote-use/proto"
)

func TestCallHTTPTimeoutCoversServiceMaximum(t *testing.T) {
	if callHTTPTimeout <= proto.MaxCallTimeout {
		t.Fatalf("client call timeout %s must exceed server maximum %s", callHTTPTimeout, proto.MaxCallTimeout)
	}
}
