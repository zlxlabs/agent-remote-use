package gateway

import (
	"testing"

	webbridgedecl "github.com/zlxlabs/agent-remote-use/adapter/webbridge/decl"
	"github.com/zlxlabs/agent-remote-use/proto"
)

func TestWebBridgeWildcardDeclarationRoutesProfileActionsAndFiles(t *testing.T) {
	g := &Gateway{decls: []proto.AdapterDecl{webbridgedecl.Declaration}}
	if !g.knownAction("browser:work", "upload") || !g.knownAction("browser:personal", "navigate") {
		t.Fatal("browser profile actions did not match the shared declaration")
	}
	if g.knownAction("browser:", "upload") || g.knownAction("browser:work", "attach_tab") {
		t.Fatal("invalid profile or undeclared action matched the shared declaration")
	}
	fields, ok := g.fileFields("browser:work", "upload")
	if !ok || len(fields.Input) != 1 || fields.Input[0] != "files" {
		t.Fatalf("upload input fields=%+v, found=%v", fields, ok)
	}
	fields, ok = g.fileFields("browser:personal", "screenshot")
	if !ok || len(fields.Output) != 1 || fields.Output[0] != "path" {
		t.Fatalf("screenshot output fields=%+v, found=%v", fields, ok)
	}
}
