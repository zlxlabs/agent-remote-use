package main

import (
	"fmt"

	"github.com/zlxlabs/agent-remote-use/proto"
)

var version = "dev"

func runVersion() int {
	fmt.Printf("aru %s protocol %s\n", version, proto.ProtocolVersion)
	return 0
}
