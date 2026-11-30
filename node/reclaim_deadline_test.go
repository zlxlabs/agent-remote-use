package node

import (
	"context"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/zlxlabs/agent-remote-use/proto"
)

type stalledReclaimAdapter struct {
	*fakeUpstream
	cancelEntered, cleanupEntered chan struct{}
	cancelRelease, cleanupRelease chan struct{}
}

func (a *stalledReclaimAdapter) CancelCall(string) bool {
	close(a.cancelEntered)
	<-a.cancelRelease
	return true
}

func (a *stalledReclaimAdapter) CleanupSession(string, string) error {
	close(a.cleanupEntered)
	<-a.cleanupRelease
	return nil
}

func TestReclaimDeadlineIncludesCancelAndExecCleanup(t *testing.T) {
	for _, tc := range []struct {
		name       string
		cancel     bool
		failedStep string
	}{
		{"cancel never returns", false, proto.ReclaimStepAdapterCleanup},
		{"cancel used eight seconds before stalled cleanup", true, proto.ReclaimStepProcs},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newNodeHarness(t, t.TempDir())
			h.n.cfg.DrainTimeout, h.n.cfg.AbortGrace = 5*time.Second, 5*time.Second
			synctest.Test(t, func(t *testing.T) {
				a := &stalledReclaimAdapter{
					fakeUpstream:  h.up,
					cancelEntered: make(chan struct{}), cleanupEntered: make(chan struct{}),
					cancelRelease: make(chan struct{}), cleanupRelease: make(chan struct{}),
				}
				h.n.inv[execResource] = a
				upstream, stopUpstream := context.WithCancelCause(context.Background())
				callDone := make(chan struct{})
				defer close(callDone)
				h.n.inflight["d_exec"] = &inflightCall{
					leaseID: "L1", resource: execResource, tool: "exec", dispatchID: "d_exec",
					started: true, done: callDone, upstreamCancel: stopUpstream,
				}
				defer close(a.cleanupRelease)
				defer func() {
					if !tc.cancel {
						close(a.cancelRelease)
					}
				}()
				start := time.Now()
				if tc.cancel {
					time.AfterFunc(8*time.Second, func() { close(a.cancelRelease) })
				}
				result := make(chan proto.WSMessage, 1)
				go h.n.runReclaim(proto.WSMessage{LeaseID: "L1", LeaseResources: []string{execResource}}, func(m proto.WSMessage) error {
					result <- m
					return nil
				})
				<-a.cancelEntered
				cause, ok := context.Cause(upstream).(interface{ ReclaimContext() context.Context })
				if !ok || !proto.Is(context.Cause(upstream), proto.LEASE_EXPIRED) {
					t.Fatal("upstream cancellation did not carry the reclaim deadline and lease error")
				}
				if cutoff, _ := cause.ReclaimContext().Deadline(); !cutoff.Equal(start.Add(10 * time.Second)) {
					t.Fatalf("upstream cancellation deadline = %s, want ten seconds after entry", cutoff)
				}
				if tc.cancel {
					select {
					case <-a.cleanupEntered:
					case <-time.After(9 * time.Second):
						t.Fatal("exec cleanup did not start after the original drain cutoff")
					}
				}
				select {
				case got := <-result:
					if got.Status != proto.ReclaimQuarantine || !strings.Contains(got.Error, "deadline exceeded") ||
						len(got.ResourceVerdicts) != 1 || got.ResourceVerdicts[0].FailedStep != tc.failedStep ||
						len(got.ReclaimStuckCalls) != 1 || got.ReclaimStuckCalls[0].DispatchID != "d_exec" {
						t.Fatalf("reclaim did not quarantine the timed-out stage: %+v", got)
					}
					if elapsed := time.Since(start); elapsed != 10*time.Second {
						t.Errorf("reclaim result at %s, want original 10s hard deadline", elapsed)
					}
				case <-time.After(11*time.Second - time.Since(start)):
					t.Fatal("reclaim did not reply while the adapter remained blocked")
				}
				if !tc.cancel {
					select {
					case <-a.cleanupEntered:
						t.Fatal("cleanup ran despite an expired cancellation deadline")
					default:
					}
				}
			})
		})
	}
}
