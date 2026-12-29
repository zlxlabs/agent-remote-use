package proctree

import "context"

// GroupEmpty observes the group without authorizing signals to a leaderless group.
func (p *Starter) GroupEmpty(ctx context.Context) (bool, error) {
	live, err := ProcessGroupHasLiveMembersContext(ctx, p.pid)
	return !live && err == nil, err
}
