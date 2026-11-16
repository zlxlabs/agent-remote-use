package gateway

import agentdevicedecl "github.com/zlxlabs/agent-remote-use/adapter/agentdevice/decl"

func init() {
	for _, d := range agentdevicedecl.Declarations {
		registerDecl(d)
	}
}
