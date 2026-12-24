package node

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/zlxlabs/agent-remote-use/proto"
)

type adapterStartTestInvoker struct {
	startErr error
	starts   int
	invokes  int
}

func (i *adapterStartTestInvoker) Start() error {
	i.starts++
	return i.startErr
}

func (*adapterStartTestInvoker) Close() error { return nil }

func (i *adapterStartTestInvoker) Health() error { return i.startErr }

func (i *adapterStartTestInvoker) Invoke(string, []byte) ([]byte, error) {
	i.invokes++
	return []byte(`{"ok":true}`), nil
}

func (*adapterStartTestInvoker) NoSessionCleanupReason() string {
	return "test lifecycle invoker has no session cleanup"
}

// TestStartFailureIsScopedToLifecycleResources locks down failure isolation and
// same-node recovery across startup, hello/status readiness, calls, and reclaim.
func TestStartFailureIsScopedToLifecycleResources(t *testing.T) {
	const reason = "agent-device version mismatch: want 0.21.37 got 0.21.36"
	broken := &adapterStartTestInvoker{startErr: proto.NewError(proto.TOOL_UNAVAILABLE, reason)}
	healthy := &adapterStartTestInvoker{}
	n, err := New(Config{
		GatewayURL: "http://127.0.0.1:1", Token: "t", Device: "mac1",
		Adapters: map[string]Invoker{
			"agent-a": broken,
			"agent-b": broken,
			"echo":    healthy,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := n.startAdapters(); err != nil {
		t.Fatalf("Start failure must not fail node startup: %v", err)
	}
	if broken.starts != 2 || healthy.starts != 1 {
		t.Fatalf("lifecycle Start calls broken=%d healthy=%d, want each bound target and healthy adapter started", broken.starts, healthy.starts)
	}

	readiness := n.collectReadiness(n.nextReadinessSeq(), StatusSnap{Status: proto.DeviceOnline}, true)
	if len(readiness) != 2 {
		t.Fatalf("hello readiness=%+v, want both resources sharing failed lifecycle", readiness)
	}
	for i, resource := range []string{"agent-a", "agent-b"} {
		if readiness[i].Resource != resource || readiness[i].Ready || readiness[i].Reason != reason || readiness[i].Seq == 0 {
			t.Fatalf("hello readiness[%d]=%+v want failed %s with reason and sequence", i, readiness[i], resource)
		}
	}
	hello, err := json.Marshal(proto.WSMessage{Type: "hello", ResourceReadiness: readiness})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(hello), `"resource_readiness":[{"resource":"agent-a","ready":false,"reason":"`+reason+
		`","seq":`) {
		t.Fatalf("hello payload missing startup failure: %s", hello)
	}

	grant := func(id string, seq int64, resources ...string) {
		n.applyLease(proto.WSMessage{Type: proto.WSLeaseUpdate, Op: "grant", Lease: &proto.LeaseWire{
			ID: id, Device: "mac1", Resources: resources, RemainingSeconds: 60, Seq: seq,
		}})
	}
	grant("agent-a", 1, "agent-a")
	grant("agent-b", 2, "agent-b")
	for _, resource := range []string{"agent-a", "agent-b"} {
		result := n.handleCall(proto.WSMessage{CallID: "call-" + resource, DispatchID: "d-" + resource, LeaseID: resource, Resource: resource, Tool: "wait"})
		if result.Status != proto.CallFailed || !strings.Contains(result.Error, proto.TOOL_UNAVAILABLE) || !strings.Contains(result.Error, reason) {
			t.Fatalf("call result for %s=%+v want TOOL_UNAVAILABLE with start reason", resource, result)
		}
	}
	if broken.invokes != 0 {
		t.Fatalf("failed lifecycle reached Invoke %d times", broken.invokes)
	}

	frame := n.statusMessage()
	if len(frame.ResourceReadiness) != 2 {
		t.Fatalf("status readiness=%+v want persistent failed resources", frame.ResourceReadiness)
	}
	for _, item := range frame.ResourceReadiness {
		if item.Ready || item.Reason != reason {
			t.Fatalf("status readiness=%+v want unready with the live health error", item)
		}
	}

	ticks := make(chan struct{}, 1)
	n.cfg.StatusTicks = ticks
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	frames := make(chan proto.WSMessage, 2)
	done := make(chan struct{})
	go func() {
		defer close(done)
		n.statusLoop(ctx, func(msg proto.WSMessage) error { frames <- msg; return nil })
	}()
	for round := 0; round < 2; round++ {
		if round == 1 {
			ticks <- struct{}{}
		}
		select {
		case pushed := <-frames:
			if len(pushed.ResourceReadiness) != 2 {
				t.Fatalf("status push %d readiness=%+v want both failed resources", round, pushed.ResourceReadiness)
			}
			for _, item := range pushed.ResourceReadiness {
				if item.Ready || item.Reason != reason {
					t.Fatalf("status push %d item=%+v want startup failure unchanged", round, item)
				}
			}
		case <-time.After(time.Second):
			cancel()
			<-done
			t.Fatalf("status push %d not emitted", round)
		}
	}
	cancel()
	<-done

	reclaim := func(id string) proto.ResourceVerdict {
		t.Helper()
		var result proto.WSMessage
		n.runReclaim(proto.WSMessage{
			Type: proto.WSReclaim, LeaseID: id, Device: "mac1", Resources: []string{"agent-a"},
			LeaseResources: []string{"agent-a"}, Reason: proto.ReclaimRelease,
		}, func(msg proto.WSMessage) error { result = msg; return nil })
		if len(result.ResourceVerdicts) != 1 || result.ResourceVerdicts[0].Clean != proto.CleanProven {
			t.Fatalf("reclaim verdicts=%+v want one clean-proven verdict", result.ResourceVerdicts)
		}
		return result.ResourceVerdicts[0]
	}
	if verdict := reclaim("agent-a"); verdict.Ready || verdict.Reason != "health check: "+reason || verdict.FailedStep != proto.ReclaimStepHealth {
		t.Fatalf("reclaim verdict=%+v want unready from Health", verdict)
	}

	broken.startErr = nil
	ready := n.statusMessage().ResourceReadiness
	if len(ready) != 2 || !ready[0].Ready || !ready[1].Ready || ready[0].Reason != "" || ready[1].Reason != "" {
		t.Fatalf("status after repair=%+v, want both targets ready", ready)
	}
	grant("L2", 3, "agent-a")
	got := n.handleCall(proto.WSMessage{CallID: "recovered", DispatchID: "recovered", LeaseID: "L2", Resource: "agent-a", Tool: "wait"})
	if got.Status != proto.CallSucceeded || broken.invokes != 1 {
		t.Fatalf("call after repair = %+v, invokes=%d", got, broken.invokes)
	}
	if verdict := reclaim("L2"); !verdict.Ready || verdict.Reason != "" {
		t.Fatalf("reclaim after repair=%+v, want ready", verdict)
	}
	n.recordReadinessFrame(ready)
	if got := n.statusMessage().ResourceReadiness; len(got) != 0 {
		t.Fatalf("recovered targets still being probed: %+v", got)
	}
}
