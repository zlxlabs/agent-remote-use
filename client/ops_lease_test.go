package client

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/zlxlabs/agent-remote-use/lease"
	"github.com/zlxlabs/agent-remote-use/proto"
)

func TestLeaseAcquireDesktopAndBrowserShorthand(t *testing.T) {
	var got map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/leases" {
			t.Errorf("request=%s %s", r.Method, r.URL.Path)
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(body, &got); err != nil {
			t.Fatal(err)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"lease_id":"l_1","resources":[]}`))
	}))
	defer server.Close()

	op := mustOp(t, "lease.acquire")
	err := op.Run(&Env{Gateway: server.URL, Token: "t", Stdout: io.Discard}, map[string]string{
		"device":  "mac1",
		"holder":  "t",
		"desktop": "1",
		"browser": "webbridge:work,ego:work#2",
	})
	if err != nil {
		t.Fatal(err)
	}
	want := []any{lease.ResourceDesktop, "browser:webbridge:work", "browser:ego:work#2"}
	if !reflect.DeepEqual(got["resources"], want) || got["device"] != "mac1" {
		t.Fatalf("payload=%v want resources=%v", got, want)
	}
}

func TestLeaseAcquireBrowserShorthandRequiresBackend(t *testing.T) {
	op := mustOp(t, "lease.acquire")
	for _, browser := range []string{"work", "webbridge", "browser:work", ""} {
		if browser == "" {
			continue
		}
		err := op.Run(&Env{Gateway: "http://127.0.0.1:1", Token: "t", Stdout: io.Discard}, map[string]string{
			"device":  "mac1",
			"holder":  "t",
			"browser": browser,
		})
		if err == nil || !proto.Is(err, proto.BAD_REQUEST) || !strings.Contains(err.Error(), "backend") {
			t.Fatalf("browser=%q err=%v want BAD_REQUEST naming backend", browser, err)
		}
	}
}
