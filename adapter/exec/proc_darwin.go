package exec

import "context"

// macOS can observe that a group is empty, but cannot authorize signals to
// a leaderless group. Keep the durable intent on any inconclusive observation.
func (p *posixProcStarter) groupEmpty(ctx context.Context) (bool, error) {
	live, err := processGroupHasLiveMembers(ctx, p.pid)
	return !live && err == nil, err
}

// macOS cannot prove a member's identity without the leader, so the call
// keeps no lease-owned handle: the start intent stays until the group is
// observed empty, otherwise the reclaim isolates the resource.
func (p *posixProcStarter) retainForLease() bool { return false }
