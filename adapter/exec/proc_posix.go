//go:build !windows

package exec

import "github.com/zlxlabs/agent-remote-use/internal/proctree"

// ProcessGroupHasLiveMembers observes a Unix process group without signaling it.
// Retained for the external exec orphan integration test.
func ProcessGroupHasLiveMembers(pgid int) (bool, error) {
	return proctree.ProcessGroupHasLiveMembers(pgid)
}
