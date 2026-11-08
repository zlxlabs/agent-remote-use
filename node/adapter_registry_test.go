package node

import (
	"reflect"
	"testing"

	"github.com/zlxlabs/agent-remote-use/adapter/desktop"
	"github.com/zlxlabs/agent-remote-use/adapter/echo"
	"github.com/zlxlabs/agent-remote-use/adapter/exec"
	"github.com/zlxlabs/agent-remote-use/adapter/webbridge"
)

type undeclaredInvoker struct{}

func (undeclaredInvoker) Invoke(string, []byte) ([]byte, error) { return nil, nil }

func TestResourceAdaptersComeFromAdapterDeclarations(t *testing.T) {
	browser, err := webbridge.New(webbridge.Config{
		DataDir: t.TempDir(), Profile: webbridge.Profile{Name: "work", Command: "webbridge"},
	})
	if err != nil {
		t.Fatal(err)
	}
	got := resourceAdaptersOf(map[string]Invoker{
		"echo": &echo.Adapter{}, "exec": exec.New(t.TempDir()), "desktop:agent-desktop": desktop.New(desktop.Config{}),
		"browser:webbridge:work": browser, "undeclared": undeclaredInvoker{},
	})
	want := map[string]string{"echo": "echo", "exec": "exec", "desktop:agent-desktop": "desktop", "browser:webbridge:work": "webbridge"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("resourceAdapters=%v, want declaration names %v", got, want)
	}
}
