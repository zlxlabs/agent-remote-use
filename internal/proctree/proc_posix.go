//go:build !windows

package proctree

import (
	"context"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
)

// ProcessGroupHasLiveMembers 不把僵尸算作仍可运行的成员。
func ProcessGroupHasLiveMembers(pgid int) (bool, error) {
	return ProcessGroupHasLiveMembersContext(context.Background(), pgid)
}

func ProcessGroupHasLiveMembersContext(ctx context.Context, pgid int) (bool, error) {
	out, err := exec.CommandContext(ctx, "ps", "-axo", "pgid=,stat=").Output()
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	if err != nil {
		return false, fmt.Errorf("inspect process group %d: %w", pgid, err)
	}
	for _, line := range strings.Split(string(out), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		group, err := strconv.Atoi(fields[0])
		if err != nil {
			return false, fmt.Errorf("inspect process group: invalid ps output")
		}
		if group == pgid && !strings.HasPrefix(fields[1], "Z") {
			return true, nil
		}
	}
	return false, nil
}
