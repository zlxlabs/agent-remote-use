package gateway

import "github.com/zlxlabs/agent-remote-use/proto"

var declRegistry []proto.AdapterDecl

func registerDecl(d proto.AdapterDecl) { declRegistry = append(declRegistry, d) }
