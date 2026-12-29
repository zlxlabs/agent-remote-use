package gateway

import (
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zlxlabs/agent-remote-use/adapter/echo"
	"github.com/zlxlabs/agent-remote-use/lease"
	"github.com/zlxlabs/agent-remote-use/proto"
)

func TestLeasePushAfterConcurrentRelease(t *testing.T) {
	entered, resume := make(chan struct{}), make(chan struct{})
	callPushPauseMu.Lock()
	callPushPause = func() { close(entered); <-resume }
	callPushPauseMu.Unlock()
	t.Cleanup(func() { callPushPauseMu.Lock(); callPushPause = nil; callPushPauseMu.Unlock() })
	h := startGateway(t)
	h.addDevice(t, "mac1")
	setOnline(t, h, "mac1")
	h.declareResources(t, "mac1", "echo")
	agent := h.createAgent(t, "mac1:echo")
	handle := leaseIDFrom(t, acquireBody(t, h, agent, map[string]any{"device": "mac1", "resource": "echo"}, http.StatusOK))
	client := captureWSClient(t, h, "mac1")
	done := make(chan struct{})
	go func() {
		defer close(done)
		h.do(t, agent, "POST", "/v1/calls", map[string]any{"call_id": "c_race", "lease_id": handle, "resource": "echo", "tool": "echo", "params": map[string]any{}, "wait": false}, http.StatusOK)
	}()
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("dispatch did not reach push")
	}
	h.do(t, agent, "POST", "/v1/leases/release", map[string]string{"lease_id": handle}, http.StatusOK)
	release := readWSMessage(t, client)
	if release.Type != proto.WSLeaseUpdate || release.Op != "release" {
		t.Fatalf("release frame=%+v", release)
	}
	reclaim := readWSMessage(t, client)
	if reclaim.Type != proto.WSReclaim {
		t.Fatalf("reclaim frame=%+v", reclaim)
	}
	close(resume)
	<-done
	update := readWSMessage(t, client)
	if update.Type != proto.WSLeaseUpdate || update.Op != "release" || update.Lease.Seq <= release.Lease.Seq {
		t.Fatalf("after release got stale update: %+v", update)
	}
	call := readWSMessage(t, client)
	if call.Type != "call" {
		t.Fatalf("call frame=%+v", call)
	}
	// The same interleaving through a real node must not start the adapter.
	h2 := startGateway(t)
	token := h2.addDevice(t, "mac2")
	inv := &echo.Adapter{}
	startNodeInvoker(t, h2, "mac2", token, inv)
	agent2 := h2.createAgent(t, "mac2:echo")
	handle2 := leaseIDFrom(t, acquireBody(t, h2, agent2, map[string]any{"device": "mac2", "resource": "echo"}, http.StatusOK))
	entered2, resume2 := make(chan struct{}), make(chan struct{})
	callPushPauseMu.Lock()
	callPushPause = func() { close(entered2); <-resume2 }
	callPushPauseMu.Unlock()
	result := make(chan []byte, 1)
	go func() {
		result <- h2.do(t, agent2, "POST", "/v1/calls", map[string]any{"call_id": "c_real", "lease_id": handle2, "resource": "echo", "tool": "echo", "params": map[string]any{}, "wait": true}, http.StatusOK)
	}()
	select {
	case <-entered2:
	case <-time.After(10 * time.Second):
		t.Fatal("node dispatch did not reach push")
	}
	h2.do(t, agent2, "POST", "/v1/leases/release", map[string]string{"lease_id": handle2}, http.StatusOK)
	close(resume2)
	var got callResponse
	if err := json.Unmarshal(<-result, &got); err != nil {
		t.Fatal(err)
	}
	if got.Status != proto.CallFailed || !strings.HasPrefix(got.Error, proto.LEASE_EXPIRED) || inv.Invokes.Load() != 0 {
		t.Fatalf("node call=%+v invocations=%d", got, inv.Invokes.Load())
	}

	// Two leases share the device-level sequence and must arrive in order.
	h3 := startGateway(t)
	h3.addDevice(t, "mac3")
	setOnline(t, h3, "mac3")
	h3.declareResources(t, "mac3", "echo", "browser:webbridge:work")
	agent3 := h3.createAgent(t, "mac3:echo", "mac3:browser:webbridge:work")
	a := leaseIDFrom(t, acquireBody(t, h3, agent3, map[string]any{"device": "mac3", "resource": "echo"}, http.StatusOK))
	b := leaseIDFrom(t, acquireBody(t, h3, agent3, map[string]any{"device": "mac3", "resource": "browser:webbridge:work"}, http.StatusOK))
	la, err := h3.g.getLease(leaseRawID(a))
	if err != nil {
		t.Fatal(err)
	}
	lb, err := h3.g.getLease(leaseRawID(b))
	if err != nil {
		t.Fatal(err)
	}
	peer := captureWSClient(t, h3, "mac3")
	var wg sync.WaitGroup
	for i := 0; i < 200; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			l := la
			if i%2 != 0 {
				l = lb
			}
			h3.g.pushLeaseGrants([]*lease.Lease{l})
		}(i)
	}
	seen := map[string]int{}
	for seq := int64(1); seq <= 200; seq++ {
		frame := readWSMessage(t, peer)
		if frame.Type != proto.WSLeaseUpdate || frame.Op != "grant" || frame.Lease.Seq != seq {
			t.Fatalf("sequence %d frame=%+v", seq, frame)
		}
		seen[frame.Lease.ID]++
	}
	wg.Wait()
	if seen[la.ID] != 100 || seen[lb.ID] != 100 {
		t.Fatalf("lost lease updates: %v", seen)
	}

	// Partial return must publish only the resources still held, even for a
	// push scheduled from an earlier snapshot.
	h4 := startGateway(t)
	h4.addDevice(t, "mac4")
	setOnline(t, h4, "mac4")
	h4.declareResources(t, "mac4", "echo", "browser:webbridge:work")
	agent4 := h4.createAgent(t, "mac4:echo", "mac4:browser:webbridge:work")
	handle4 := leaseIDFrom(t, acquireBody(t, h4, agent4, map[string]any{"device": "mac4", "resources": []string{"echo", "browser:webbridge:work"}}, http.StatusOK))
	peer4 := captureWSClient(t, h4, "mac4")
	entered4, resume4 := make(chan struct{}), make(chan struct{})
	callPushPauseMu.Lock()
	callPushPause = func() { close(entered4); <-resume4 }
	callPushPauseMu.Unlock()
	done4 := make(chan struct{})
	go func() {
		defer close(done4)
		h4.do(t, agent4, "POST", "/v1/calls", map[string]any{"call_id": "c_partial", "lease_id": handle4, "resource": "echo", "tool": "echo", "params": map[string]any{}, "wait": false}, http.StatusOK)
	}()
	select {
	case <-entered4:
	case <-time.After(10 * time.Second):
		t.Fatal("partial dispatch did not pause")
	}
	h4.do(t, agent4, "POST", "/v1/leases/release", map[string]string{"lease_id": handle4, "resource": "echo"}, http.StatusOK)
	partial := readWSMessage(t, peer4)
	if partial.Type != proto.WSLeaseUpdate || partial.Op != "grant" {
		t.Fatalf("partial return=%+v", partial)
	}
	assertLeaseResources(t, partial.Lease.Resources, []string{"browser:webbridge:work"})
	if reclaim := readWSMessage(t, peer4); reclaim.Type != proto.WSReclaim {
		t.Fatalf("partial reclaim=%+v", reclaim)
	}
	close(resume4)
	<-done4
	after := readWSMessage(t, peer4)
	if after.Type != proto.WSLeaseUpdate || after.Op != "grant" || after.Lease.Seq <= partial.Lease.Seq {
		t.Fatalf("partial update=%+v", after)
	}
	assertLeaseResources(t, after.Lease.Resources, []string{"browser:webbridge:work"})
	if call := readWSMessage(t, peer4); call.Type != "call" {
		t.Fatalf("partial call=%+v", call)
	}
	callPushPauseMu.Lock()
	callPushPause = nil
	callPushPauseMu.Unlock()

	// A stale session cannot spend the replacement session's sequence number.
	h5 := startGateway(t)
	token5 := h5.addDevice(t, "mac5")
	agent5 := h5.createAgent(t, "mac5:echo")
	hello5 := encodeTestHello(t, h5.g, proto.WSMessage{Type: "hello", ProtocolVersion: proto.ProtocolVersion, Device: "mac5", BootID: "boot5", InflightDispatchIDs: []string{}, ResourceAdapters: map[string]string{"echo": "echo"}})
	oldPeer := dialReconcilePeer(t, h5, token5, hello5)
	if msg := oldPeer.readFrame(t, "hello"); msg.Type != "hello_ok" {
		t.Fatalf("hello=%+v", msg)
	}
	handle5 := leaseIDFrom(t, acquireBody(t, h5, agent5, map[string]any{"device": "mac5", "resource": "echo"}, http.StatusOK))
	if msg := oldPeer.readFrame(t, "grant"); msg.Op != "grant" {
		t.Fatalf("grant=%+v", msg)
	}
	enteredReconnect, resumeReconnect := make(chan struct{}), make(chan struct{})
	callPushPauseMu.Lock()
	callPushPause = func() { close(enteredReconnect); <-resumeReconnect }
	callPushPauseMu.Unlock()
	doneReconnect := make(chan struct{})
	go func() {
		defer close(doneReconnect)
		h5.do(t, agent5, "POST", "/v1/calls", map[string]any{"call_id": "c_reconnect", "lease_id": handle5, "resource": "echo", "tool": "echo", "params": map[string]any{}, "wait": false}, http.StatusOK)
	}()
	select {
	case <-enteredReconnect:
	case <-time.After(10 * time.Second):
		t.Fatal("reconnect dispatch did not pause")
	}
	newPeer := dialReconcilePeer(t, h5, token5, hello5)
	if msg := newPeer.readFrame(t, "replacement hello"); msg.Type != "hello_ok" {
		t.Fatalf("replacement hello=%+v", msg)
	}
	_ = oldPeer.conn.CloseNow()
	first := newPeer.readFrame(t, "replacement grant")
	if first.Type != proto.WSLeaseUpdate || first.Lease.Seq != 1 {
		t.Fatalf("replacement grant=%+v", first)
	}
	close(resumeReconnect)
	<-doneReconnect
	callPushPauseMu.Lock()
	callPushPause = nil
	callPushPauseMu.Unlock()
	h5.do(t, agent5, "POST", "/v1/leases/renew", map[string]string{"lease_id": handle5}, http.StatusOK)
	second := newPeer.readFrame(t, "renew")
	if second.Type != proto.WSLeaseUpdate || second.Lease.Seq != 2 {
		t.Fatalf("replacement sequence=%+v", second)
	}

	// Pause a committed renewal before its push, then return the lease.
	entered5, resume5 := make(chan struct{}), make(chan struct{})
	callPushPauseMu.Lock()
	callPushPause = func() { close(entered5); <-resume5 }
	callPushPauseMu.Unlock()
	done5 := make(chan struct{})
	go func() {
		defer close(done5)
		h5.do(t, agent5, "POST", "/v1/leases/renew", map[string]string{"lease_id": handle5}, http.StatusOK)
	}()
	select {
	case <-entered5:
	case <-time.After(10 * time.Second):
		t.Fatal("renew did not pause")
	}
	h5.do(t, agent5, "POST", "/v1/leases/release", map[string]string{"lease_id": handle5}, http.StatusOK)
	released5 := newPeer.readFrame(t, "release")
	if released5.Type != proto.WSLeaseUpdate || released5.Op != "release" {
		t.Fatalf("release=%+v", released5)
	}
	if reclaim := newPeer.readFrame(t, "reclaim"); reclaim.Type != proto.WSReclaim {
		t.Fatalf("reclaim=%+v", reclaim)
	}
	close(resume5)
	<-done5
	renewed5 := newPeer.readFrame(t, "delayed renew")
	if renewed5.Type != proto.WSLeaseUpdate || renewed5.Op != "release" || renewed5.Lease.Seq <= released5.Lease.Seq {
		t.Fatalf("delayed renew=%+v", renewed5)
	}
	callPushPauseMu.Lock()
	callPushPause = nil
	callPushPauseMu.Unlock()

	// A blocked writer on one device does not hold the gateway lock.
	h3.g.mu.Lock()
	blocked := h3.g.conns["mac3"]
	blocked.writeEntered = make(chan struct{})
	blocked.blockWrite = make(chan struct{})
	h3.g.mu.Unlock()
	blockedDone := make(chan struct{})
	go func() { defer close(blockedDone); h3.g.pushLeaseGrants([]*lease.Lease{la}) }()
	select {
	case <-blocked.writeEntered:
	case <-time.After(10 * time.Second):
		t.Fatal("write did not block")
	}
	independent := make(chan struct{})
	go func() {
		defer close(independent)
		h3.addDevice(t, "mac6")
		setOnline(t, h3, "mac6")
		h3.declareResources(t, "mac6", "echo")
		agent6 := h3.createAgent(t, "mac6:echo")
		handle6 := leaseIDFrom(t, acquireBody(t, h3, agent6, map[string]any{"device": "mac6", "resource": "echo"}, http.StatusOK))
		h3.do(t, agent6, "POST", "/v1/leases/release", map[string]string{"lease_id": handle6}, http.StatusOK)
	}()
	select {
	case <-independent:
	case <-time.After(10 * time.Second):
		t.Fatal("other device blocked by network write")
	}
	close(blocked.blockWrite)
	<-blockedDone

}
