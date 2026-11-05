package decl

import "github.com/zlxlabs/agent-remote-use/proto"

var Declaration = proto.AdapterDecl{
	Name:     "echo",
	Resource: "echo",
	Actions: []proto.ActionDecl{{
		Name:       "echo",
		Capability: "ui",
	}},
}
