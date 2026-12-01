package exec

import "context"

// macOS can observe that a group is empty, but cannot authorize signals to
// a leaderless group. Keep the durable intent on any inconclusive observation.
func (p *posixProcStarter) groupEmpty(ctx context.Context) (bool, error) {
	live, err := processGroupHasLiveMembers(ctx, p.pid)
	return !live && err == nil, err
}
