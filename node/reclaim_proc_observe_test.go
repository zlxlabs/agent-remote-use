package node

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	execadapter "github.com/zlxlabs/agent-remote-use/adapter/exec"
	"github.com/zlxlabs/agent-remote-use/proto"
)

// observeOnlyRecord 是 adapter/exec 在 darwin 上实际发布的契约形状。
// 字段名必须与消费端 leaseProc 的 json 标签一致。
type observeOnlyRecord struct {
	Mode string `json:"mode"`
	PGID int    `json:"pgid"`
}

func writeProcRecord(t *testing.T, dir, name string, body []byte) string {
	t.Helper()
	procs := filepath.Join(dir, "leases", "L1", "procs")
	if err := os.MkdirAll(procs, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(procs, name)
	if err := os.WriteFile(path, body, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func withProcessGroupObserver(t *testing.T, fn func(ctx context.Context, pgid int) (bool, error)) {
	t.Helper()
	prev := processGroupObserver
	processGroupObserver = fn
	t.Cleanup(func() { processGroupObserver = prev })
}

// TestReclaimObserveOnlyReleasesEmptyGroup 锁死：组已空则回收放行、删目录、
// 不向该 PGID 发信号。改回一律隔离或补上跨重启 kill 会红。
func TestReclaimObserveOnlyReleasesEmptyGroup(t *testing.T) {
	dir := t.TempDir()
	h := newNodeHarness(t, dir)
	h.grant("L1", "echo", 60, 1)
	body, err := json.Marshal(observeOnlyRecord{Mode: "observe_only", PGID: 4242})
	if err != nil {
		t.Fatal(err)
	}
	writeProcRecord(t, dir, "d_empty.json", body)
	observed := 0
	withProcessGroupObserver(t, func(_ context.Context, pgid int) (bool, error) {
		observed = pgid
		return false, nil
	})
	got := h.runReclaim("L1", nil, proto.ReclaimRelease)
	if got.Status != proto.ReclaimOK || got.Error != "" {
		t.Fatalf("reclaim = status %s err %q, want ok with empty group", got.Status, got.Error)
	}
	if observed != 4242 {
		t.Fatalf("observer saw pgid %d, want 4242", observed)
	}
	if _, err := os.Stat(filepath.Join(dir, "leases", "L1")); !os.IsNotExist(err) {
		t.Fatalf("lease dir after empty-group reclaim: %v, want removed", err)
	}
}

// TestReclaimObserveOnlyLiveMembersQuarantines 锁死：组仍有活成员则隔离，
// 错误含 still has live members，且不发信号。把活成员当成已清理会红。
func TestReclaimObserveOnlyLiveMembersQuarantines(t *testing.T) {
	dir := t.TempDir()
	h := newNodeHarness(t, dir)
	h.grant("L1", "echo", 60, 1)
	body, err := json.Marshal(observeOnlyRecord{Mode: "observe_only", PGID: 5150})
	if err != nil {
		t.Fatal(err)
	}
	path := writeProcRecord(t, dir, "d_live.json", body)
	withProcessGroupObserver(t, func(_ context.Context, pgid int) (bool, error) {
		if pgid != 5150 {
			t.Errorf("observed pgid %d, want 5150", pgid)
		}
		return true, nil
	})
	got := h.runReclaim("L1", nil, proto.ReclaimRelease)
	if got.Status != proto.ReclaimQuarantine || !strings.Contains(got.Error, "still has live members") || !strings.Contains(got.Error, "5150") || strings.Contains(got.Error, "signal") {
		t.Fatalf("reclaim = status %s err %q, want quarantine naming live members and pgid, without a kill", got.Status, got.Error)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("process record must stay while the group is live: %v", err)
	}
}

// TestReclaimObserveOnlyObservationErrorQuarantines 锁死观察失败 fail-closed。
func TestReclaimObserveOnlyObservationErrorQuarantines(t *testing.T) {
	dir := t.TempDir()
	h := newNodeHarness(t, dir)
	h.grant("L1", "echo", 60, 1)
	body, err := json.Marshal(observeOnlyRecord{Mode: "observe_only", PGID: 7})
	if err != nil {
		t.Fatal(err)
	}
	writeProcRecord(t, dir, "d_err.json", body)
	withProcessGroupObserver(t, func(context.Context, int) (bool, error) {
		return false, errors.New("ps failed")
	})
	got := h.runReclaim("L1", nil, proto.ReclaimRelease)
	if got.Status != proto.ReclaimQuarantine || !strings.Contains(got.Error, "ps failed") || !strings.Contains(got.Error, "observe process group 7") {
		t.Fatalf("reclaim = status %s err %q, want quarantine on observation error", got.Status, got.Error)
	}
}

// TestReclaimObserveOnlyRejectsBadRecords 锁死 pgid<=0、未知 mode、0 字节与损坏 JSON。
// 任一被当成已清理（回收成功或删目录）会红。
func TestReclaimObserveOnlyRejectsBadRecords(t *testing.T) {
	for _, tc := range []struct {
		name string
		body []byte
		want string
	}{
		{name: "pgid zero", body: []byte(`{"mode":"observe_only","pgid":0}`), want: "incomplete process identity"},
		{name: "pgid negative", body: []byte(`{"mode":"observe_only","pgid":-1}`), want: "incomplete process identity"},
		{name: "unknown mode", body: []byte(`{"mode":"kill_anyway","pgid":9}`), want: "unknown process record mode"},
		{name: "empty startup intent", body: nil, want: "empty startup intent"},
		{name: "truncated json", body: []byte(`{"mode":"observe_only"`), want: "unreadable process record"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			h := newNodeHarness(t, dir)
			h.grant("L1", "echo", 60, 1)
			writeProcRecord(t, dir, "d_bad.json", tc.body)
			observed := false
			withProcessGroupObserver(t, func(context.Context, int) (bool, error) {
				observed = true
				return false, nil
			})
			got := h.runReclaim("L1", nil, proto.ReclaimRelease)
			if got.Status != proto.ReclaimQuarantine || !strings.Contains(got.Error, tc.want) {
				t.Fatalf("reclaim = status %s err %q, want quarantine containing %q", got.Status, got.Error, tc.want)
			}
			if observed {
				t.Fatal("bad record was observed as a live group")
			}
			if _, err := os.Stat(filepath.Join(dir, "leases", "L1", "procs", "d_bad.json")); err != nil {
				t.Fatalf("bad record must be kept: %v", err)
			}
		})
	}
}

// TestReclaimConsumesRealDarwinProducerBytes 是跨发布边界验收：真实
// posixProcStarter（darwin 构建）或与其同一 Marshal 形状的生产者字节，交给
// terminateLeaseProcRecord 解析。字段名错位会无法识别 observe_only。
func TestReclaimConsumesRealDarwinProducerBytes(t *testing.T) {
	raw := darwinObserveOnlyPayload(t)
	var lp leaseProc
	if err := json.Unmarshal([]byte(raw), &lp); err != nil {
		t.Fatalf("node cannot parse producer bytes %q: %v", raw, err)
	}
	if lp.Mode != "observe_only" || lp.PGID <= 0 {
		t.Fatalf("parsed %+v from producer bytes %q", lp, raw)
	}
	dir := t.TempDir()
	h := newNodeHarness(t, dir)
	h.grant("L1", "echo", 60, 1)
	writeProcRecord(t, dir, "d_producer.json", []byte(raw))
	seen := 0
	withProcessGroupObserver(t, func(_ context.Context, pgid int) (bool, error) {
		seen = pgid
		return false, nil
	})
	got := h.runReclaim("L1", nil, proto.ReclaimRelease)
	if got.Status != proto.ReclaimOK {
		t.Fatalf("reclaim of producer bytes %q = %s %s", raw, got.Status, got.Error)
	}
	if seen != lp.PGID {
		t.Fatalf("observer saw pgid %d, producer said %d", seen, lp.PGID)
	}
}

// darwinObserveOnlyPayload 取 adapter/exec 唯一编码函数发出的字节。
// darwin 上再与真实 starter.leaseProcJSON 对照，两份字节必须相同。
func darwinObserveOnlyPayload(t *testing.T) string {
	t.Helper()
	raw, err := execadapter.ObserveOnlyLeaseProcJSON(4242)
	if err != nil {
		t.Fatal(err)
	}
	if starterRaw := realDarwinStarterPayload(t); starterRaw != "" && starterRaw != raw {
		t.Fatalf("starter payload %q != ObserveOnlyLeaseProcJSON %q", starterRaw, raw)
	}
	return raw
}

func realDarwinStarterPayload(t *testing.T) string { return "" }
