package node

import (
	"path/filepath"

	"github.com/zlxlabs/agent-remote-use/adapter/echo"
)

func init() {
	registerAdapter("echo", func(dir string) Invoker {
		a := &echo.Adapter{}
		if dir != "" {
			a.LogPath = filepath.Join(dir, "echo-invocations.jsonl")
		}
		return a
	})
}
