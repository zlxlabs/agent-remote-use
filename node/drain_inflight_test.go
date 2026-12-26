package node

import (
	"context"
	"testing"
	"testing/synctest"
	"time"
)

// drain-inflight-canceled-call-not-awaited：drainInflight 的等待是整体截止
// 时间（入口算一次），每个调用按剩余时间等待。两个各需 150ms 的调用在
// 200ms 截止下第二个必须判超时；两个共 160ms 的调用都必须等到。
// 改坏 drainInflight 的截止语义（如每个调用重置满额预算）会红。
func TestDrainInflightHonorsOverallDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newNodeHarness(t, t.TempDir())

		newCall := func(id string, started bool) *inflightCall {
			return &inflightCall{dispatchID: id, leaseID: "L1", resource: "echo", tool: "wait", started: started, done: make(chan struct{})}
		}
		closeAfter := func(ic *inflightCall, d time.Duration) {
			time.AfterFunc(d, func() { close(ic.done) })
		}

		// 两支都在截止内：第二个调用按剩余时间等到，不能被提前判超时。
		a := newCall("d_a", true)
		b := newCall("d_b", false) // 被回收取消、未启动上游的调用同样要等到
		closeAfter(a, 60*time.Millisecond)
		closeAfter(b, 100*time.Millisecond)
		start := time.Now()
		if !drainInflight([]*inflightCall{a, b}, h.n.drainTimeout()) {
			t.Fatal("calls within the overall deadline must all be awaited")
		}
		if elapsed := time.Since(start); elapsed >= h.n.drainTimeout() {
			t.Fatalf("drain returned at %v, want before the deadline", elapsed)
		}

		// 两支先后各需 150ms：合计超出 200ms 截止，第二个调用判超时（整体截止），
		// 而不是各自拿满额预算永不超时。
		c := newCall("d_c", true)
		d := newCall("d_d", true)
		time.AfterFunc(150*time.Millisecond, func() {
			close(c.done)
		})
		defer time.AfterFunc(300*time.Millisecond, func() { close(d.done) }).Stop()
		start = time.Now()
		if drainInflight([]*inflightCall{c, d}, h.n.drainTimeout()) {
			t.Fatal("calls exceeding the overall deadline must time out")
		}
		if elapsed := time.Since(start); elapsed < h.n.drainTimeout()-20*time.Millisecond {
			t.Fatalf("drain gave up early at %v, want the full deadline", elapsed)
		}
	})
}

// 首个调用恰在中止宽限截止返回；未结束的 prepare 仍可能占用租约目录，
// 必须在同一截止返回失败，不能漏等或消费 timer 后永久等待。
func TestAbortGraceAtDeadlineWithUnfinishedPrepare(t *testing.T) {
	h := newNodeHarness(t, t.TempDir())
	synctest.Test(t, func(t *testing.T) {
		first := &inflightCall{resource: "echo", tool: "wait", started: true, done: make(chan struct{})}
		second := &inflightCall{resource: "echo", done: make(chan struct{})}
		grace := h.n.abortGrace()
		time.AfterFunc(grace, func() { close(first.done) })
		start := time.Now()
		ctx, cancel := context.WithTimeout(context.Background(), grace)
		defer cancel()
		if _, err := h.n.abortPending(ctx, "L1", []*inflightCall{first, second}); err == nil {
			t.Fatal("unfinished prepare must prevent reclaim")
		}
		if elapsed := time.Since(start); elapsed != grace {
			t.Fatalf("abort wait = %v, want overall deadline %v", elapsed, grace)
		}
	})
}
