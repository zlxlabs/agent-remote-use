package gateway

import (
	"testing"

	webbridgedecl "github.com/zlxlabs/agent-remote-use/adapter/webbridge/decl"
	"github.com/zlxlabs/agent-remote-use/proto"
)

func TestWebBridgeWildcardDeclarationRoutesProfileActionsAndFiles(t *testing.T) {
	t.Parallel()
	g := &Gateway{
		decls: []proto.AdapterDecl{webbridgedecl.Declaration},
		resourceAdapters: map[string]map[string]string{"mac1": {
			"browser:webbridge:work": "webbridge", "browser:webbridge:personal": "webbridge",
		}},
	}
	if !g.knownAction("mac1", "browser:webbridge:work", "upload") || !g.knownAction("mac1", "browser:webbridge:personal", "navigate") {
		t.Fatal("browser profile actions did not match the device's shared declaration")
	}
	if g.knownAction("mac1", "browser:webbridge:", "upload") || g.knownAction("mac1", "browser:webbridge:work", "attach_tab") || g.knownAction("mac2", "browser:webbridge:work", "upload") {
		t.Fatal("undeclared resource, action, or device mapping matched")
	}
	fields, ok := g.fileFields("mac1", "browser:webbridge:work", "upload")
	if !ok || len(fields.Input) != 1 || fields.Input[0] != "files" {
		t.Fatalf("upload input fields=%+v, found=%v", fields, ok)
	}
	fields, ok = g.fileFields("mac1", "browser:webbridge:personal", "screenshot")
	if !ok || len(fields.Output) != 1 || fields.Output[0] != "path" {
		t.Fatalf("screenshot output fields=%+v, found=%v", fields, ok)
	}
}
