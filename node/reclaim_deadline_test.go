package node

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/coder/websocket"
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

func TestClearRefusesTimedOutCleanupUntilWorkerDrains(t *testing.T) {
	testOverlappingReclaim(t, proto.ReclaimRelease, true)
}

func TestReclaimAndClearRefuseActiveCleanup(t *testing.T) {
	t.Run("reclaim owner", func(t *testing.T) { testOverlappingReclaim(t, proto.ReclaimRelease, false) })
	t.Run("clear owner", func(t *testing.T) { testOverlappingReclaim(t, "clear", false) })
}

func testOverlappingReclaim(t *testing.T, firstOp string, expire bool) {
	t.Helper()
	h := newNodeHarness(t, t.TempDir())
	h.n.inv["other"] = &fakeUpstream{}
	var healthCalls atomic.Int32
	h.n.cfg.Probe = &Probe{SessionState: func() (sessionState, error) {
		healthCalls.Add(1)
		return sessionState{Interactive: true}, nil
	}}

	// Keep the real wire peer outside the virtual clock bubble. The bubble
	// runs the node producer and writes the frames via its production writer.
	peerReady := make(chan *websocket.Conn, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err == nil {
			peerReady <- conn
		}
	}))
	defer server.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, server.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.CloseNow()
	var peer *websocket.Conn
	select {
	case peer = <-peerReady:
	case <-ctx.Done():
		t.Fatal("wire peer did not accept connection")
	}
	defer peer.CloseNow()

	type result struct{ id, op, resource, failure string }
	const busyText = "BUSY: previous reclaim operation is still running for echo"
	original := result{"rcl_original", firstOp, "echo", ""}
	if expire {
		original.failure = "reclaim deadline: context deadline exceeded"
	}
	var expected []result
	synctest.Test(t, func(t *testing.T) {
		started := time.Now()
		entered, release := make(chan struct{}), make(chan struct{})
		drain := sync.OnceFunc(func() { close(release) })
		defer drain()
		h.up.cleanupProbe = func(_, _ string) error {
			if len(h.up.cleanupCalls()) == 1 {
				close(entered)
				<-release
			}
			return nil
		}
		write := func(msg proto.WSMessage) error { return writeWS(conn, msg) }
		// Use the resource shape of a full reclaim, including on replay.
		reclaim := proto.WSMessage{
			Type: proto.WSReclaim, Reason: proto.ReclaimRelease, LeaseID: "L1",
			LeaseResources: []string{"echo"}, ReclaimID: "rcl_original",
		}
		clear := proto.WSMessage{
			Type: proto.WSReclaimClear, Op: "clear", LeaseID: "L1",
			Resources: []string{"echo"}, ReclaimID: "rcl_original",
		}
		reclaimed := make(chan struct{})
		go func(firstReclaim, firstClear proto.WSMessage) {
			defer close(reclaimed)
			if firstOp == "clear" {
				h.n.runClear(firstClear, write)
			} else {
				h.n.runReclaim(firstReclaim, write)
			}
		}(reclaim, clear)
		select {
		case <-entered:
		case <-reclaimed:
			t.Fatal("first round did not enter cleanup")
		}
		if expire {
			<-reclaimed
			expected = append(expected, original)
		}

		clear.ReclaimID = "rcl_busy"
		h.n.runClear(clear, write)
		reclaim.ReclaimID = "rcl_replayed"
		h.n.runReclaim(reclaim, write)
		h.n.runClear(proto.WSMessage{Op: proto.ReclaimRevalidate, Resources: []string{"echo"}, ReclaimID: "rcl_probe"}, write)
		if got := len(h.up.cleanupCalls()); got != 1 || healthCalls.Load() != 0 {
			t.Errorf("work while old cleanup blocked: cleanup calls=%d, health calls=%d; want 1, 0", got, healthCalls.Load())
		}
		h.n.runClear(proto.WSMessage{Op: proto.ReclaimRevalidate, Resources: []string{"other"}, ReclaimID: "rcl_other"}, write)
		expected = append(expected,
			result{"rcl_busy", "clear", "echo", busyText},
			result{"rcl_replayed", proto.ReclaimRelease, "echo", busyText},
			result{"rcl_probe", proto.ReclaimRevalidate, "echo", busyText},
			result{"rcl_other", proto.ReclaimRevalidate, "other", ""},
		)
		if !expire {
			select {
			case <-reclaimed:
				t.Fatal("first round replied before releasing the cleanup callback")
			default:
			}
			if elapsed := time.Since(started); elapsed != 0 {
				t.Fatalf("overlap advanced virtual time by %s, want immediate replies before deadline", elapsed)
			}
		}

		drain()
		<-reclaimed
		synctest.Wait() // A timed-out worker has also returned, not just its caller.
		wantHealth := int32(2)
		if !expire {
			expected = append(expected, original)
			wantHealth++ // The first round reached health after cleanup was released.
		}
		clear.ReclaimID = "rcl_drained"
		h.n.runClear(clear, write)
		expected = append(expected, result{"rcl_drained", "clear", "echo", ""})
		if got := len(h.up.cleanupCalls()); got != 2 || healthCalls.Load() != wantHealth {
			t.Errorf("work after drain: cleanup calls=%d, health calls=%d; want 2, %d", got, healthCalls.Load(), wantHealth)
		}
	})

	for _, want := range expected {
		var got proto.WSMessage
		if err := readWS(ctx, peer, &got); err != nil {
			t.Fatalf("read %s producer frame: %v", want.id, err)
		}
		if want.id == "rcl_replayed" && firstOp != "clear" && !expire {
			if got.Type != proto.WSReclaimResult || got.Op != want.op || got.ReclaimID != want.id || got.Error != busyText ||
				got.ErrorCode != proto.BUSY || got.PreviousReclaimID != original.id || got.Status != "" ||
				len(got.ResourceVerdicts) != 0 || len(got.FailedResources) != 0 {
				t.Fatalf("matching active round should yield only a non-terminal BUSY: %+v", got)
			}
			continue
		}
		if got.Type != proto.WSReclaimResult || got.Op != want.op || got.ReclaimID != want.id ||
			got.Error != want.failure || len(got.ResourceVerdicts) != 1 || got.ResourceVerdicts[0].Resource != want.resource {
			t.Fatalf("frame %s: unexpected payload %+v", want.id, got)
		}
		v := got.ResourceVerdicts[0]
		if want.failure != "" {
			if got.Status != proto.ReclaimQuarantine || v.Ready || v.Clean != proto.CleanUnknown ||
				v.FailedStep != proto.ReclaimStepAdapterCleanup || v.Reason != want.failure ||
				!slices.Equal(got.FailedResources, []string{want.resource}) {
				t.Fatalf("frame %s must keep %s quarantined: %+v", want.id, want.resource, got)
			}
		} else if got.Status != proto.ReclaimOK || !v.Ready || v.Clean != proto.CleanProven || len(got.FailedResources) != 0 {
			t.Fatalf("frame %s must return %s to service: %+v", want.id, want.resource, got)
		}
	}
}
