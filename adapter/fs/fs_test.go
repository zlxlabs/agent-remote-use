package fs

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	fsdecl "github.com/zlxlabs/agent-remote-use/adapter/fs/decl"
	"github.com/zlxlabs/agent-remote-use/proto"
)

func invokeFS(t *testing.T, tool string, params any, leaseDir, dispatchID, dataDir string, roots []string) ([]byte, error) {
	t.Helper()
	callerParams, err := json.Marshal(params)
	if err != nil {
		t.Fatal(err)
	}
	envelope, err := json.Marshal(fsdecl.Internal{
		Params: callerParams, LeaseDir: leaseDir, LeaseID: "lease-test", DispatchID: dispatchID,
		DataDir: dataDir, Roots: roots,
	})
	if err != nil {
		t.Fatal(err)
	}
	return (&Adapter{}).Invoke(tool, envelope)
}

func invokeResult[T any](t *testing.T, raw []byte, err error) T {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
	var out T
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("decode invoke output %s: %v", raw, err)
	}
	return out
}

func TestFSStatResolvesPathsAndEnforcesRoots(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	file := filepath.Join(root, "inside.txt")
	content := []byte("metadata")
	if err := os.WriteFile(file, content, 0o600); err != nil {
		t.Fatal(err)
	}
	resultRaw, err := invokeFS(t, "stat", fsdecl.StatParams{Path: file}, t.TempDir(), "stat-1", "", []string{root})
	result := invokeResult[fsdecl.StatResult](t, resultRaw, err)
	if result.Type != "file" || result.Size != int64(len(content)) || result.ResolvedPath != file || result.Version != contentVersionForTest(t, file) {
		t.Fatalf("stat result=%+v", result)
	}
	if _, err := invokeFS(t, "stat", fsdecl.StatParams{Path: filepath.Join(outside, "blocked")}, t.TempDir(), "stat-2", "", []string{root}); err == nil {
		t.Fatal("path outside Roots accepted")
	}
	if _, err := invokeFS(t, "stat", fsdecl.StatParams{Path: "relative"}, t.TempDir(), "stat-3", "", nil); !proto.Is(err, proto.BAD_REQUEST) {
		t.Fatalf("relative path error=%v", err)
	}
	link := filepath.Join(root, "escape")
	if err := os.Symlink(filepath.Join(outside, "outside.txt"), link); err != nil {
		t.Skipf("symlink not available in this test environment: %v", err)
	}
	if _, err := invokeFS(t, "stat", fsdecl.StatParams{Path: link}, t.TempDir(), "stat-4", "", []string{root}); err == nil {
		t.Fatal("symlink escaping Roots accepted")
	}
	insideLink := filepath.Join(root, "inside-link")
	if err := os.Symlink(file, insideLink); err != nil {
		t.Fatal(err)
	}
	linkRaw, err := invokeFS(t, "stat", fsdecl.StatParams{Path: insideLink}, t.TempDir(), "stat-5", "", []string{root})
	linkStat := invokeResult[fsdecl.StatResult](t, linkRaw, err)
	if linkStat.Type != "symlink" || linkStat.ResolvedPath != file {
		t.Fatalf("symlink stat=%+v", linkStat)
	}
}

func TestFSListSortedGlobPagination(t *testing.T) {
	root := t.TempDir()
	for name, data := range map[string]string{"b.txt": "b", "a.txt": "a", "c.txt": "c", "c.log": "log"} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	firstRaw, err := invokeFS(t, "list", fsdecl.ListParams{Path: root, Glob: "*.txt", Limit: 1}, t.TempDir(), "list-1", "", []string{root})
	first := invokeResult[fsdecl.ListResult](t, firstRaw, err)
	if len(first.Entries) != 1 || first.Entries[0].Name != "a.txt" || first.NextCursor != "a.txt" {
		t.Fatalf("first page=%+v", first)
	}
	if err := os.Remove(filepath.Join(root, "a.txt")); err != nil {
		t.Fatal(err)
	}
	secondRaw, err := invokeFS(t, "list", fsdecl.ListParams{Path: root, Glob: "*.txt", Limit: 1, Cursor: first.NextCursor}, t.TempDir(), "list-2", "", []string{root})
	second := invokeResult[fsdecl.ListResult](t, secondRaw, err)
	if len(second.Entries) != 1 || second.Entries[0].Name != "b.txt" || second.NextCursor != "b.txt" {
		t.Fatalf("second page after deletion=%+v", second)
	}
	thirdRaw, err := invokeFS(t, "list", fsdecl.ListParams{Path: root, Glob: "*.txt", Limit: 1, Cursor: second.NextCursor}, t.TempDir(), "list-3", "", []string{root})
	third := invokeResult[fsdecl.ListResult](t, thirdRaw, err)
	if len(third.Entries) != 1 || third.Entries[0].Name != "c.txt" || third.NextCursor != "" {
		t.Fatalf("third page=%+v", third)
	}
	if _, err := invokeFS(t, "list", fsdecl.ListParams{Path: root, Limit: 1001}, t.TempDir(), "list-3", "", nil); !proto.Is(err, proto.BAD_REQUEST) {
		t.Fatalf("over-limit list error=%v", err)
	}
	afterEndRaw, err := invokeFS(t, "list", fsdecl.ListParams{Path: root, Cursor: "zzzz"}, t.TempDir(), "list-4", "", nil)
	afterEnd := invokeResult[fsdecl.ListResult](t, afterEndRaw, err)
	if len(afterEnd.Entries) != 0 || afterEnd.NextCursor != "" {
		t.Fatalf("past-end name cursor=%+v", afterEnd)
	}
}

func TestFSPullCreatesSnapshotAndRejectsUnsafeSources(t *testing.T) {
	root, leaseDir := t.TempDir(), t.TempDir()
	source := filepath.Join(root, "payload.bin")
	payload := []byte{0, 1, 2, 0xff, 4}
	if err := os.WriteFile(source, payload, 0o600); err != nil {
		t.Fatal(err)
	}
	raw, err := invokeFS(t, "pull", fsdecl.PullParams{Path: source}, leaseDir, "dispatch-pull", "", []string{root})
	result := invokeResult[fsdecl.PullResult](t, raw, err)
	wantPath := filepath.Join(leaseDir, "out", "dispatch-pull", "file")
	gotBytes, err := os.ReadFile(result.File)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(payload)
	if result.File != wantPath || result.Name != "payload.bin" || result.Size != int64(len(payload)) || result.SHA256 != hex.EncodeToString(sum[:]) || result.SourceChanged || !reflect.DeepEqual(gotBytes, payload) {
		t.Fatalf("pull result=%+v snapshot=%v", result, gotBytes)
	}
	if _, err := invokeFS(t, "pull", fsdecl.PullParams{Path: root}, leaseDir, "dispatch-dir", "", []string{root}); !proto.Is(err, proto.BAD_REQUEST) {
		t.Fatalf("pull directory error=%v", err)
	}
	if _, err := invokeFS(t, "pull", fsdecl.PullParams{Path: source, MaxBytes: 2}, leaseDir, "dispatch-limit", "", []string{root}); !proto.Is(err, proto.BAD_REQUEST) {
		t.Fatalf("pull max_bytes error=%v", err)
	}
	before := mustStat(t, source)
	changed := fileInfoWithModTime{FileInfo: before, modTime: before.ModTime().Add(time.Nanosecond)}
	if !pullSourceChanged(before, changed, before.Size()) || !pullSourceChanged(before, before, before.Size()-1) || pullSourceChanged(before, before, before.Size()) {
		t.Fatal("pull source change detection did not compare size and mtime")
	}
}

type fileInfoWithModTime struct {
	os.FileInfo
	modTime time.Time
}

func (f fileInfoWithModTime) ModTime() time.Time { return f.modTime }

func TestFSPushAtomicConflictVersionAndDataDirGuard(t *testing.T) {
	root, dataDir := t.TempDir(), t.TempDir()
	source := filepath.Join(t.TempDir(), "upload.bin")
	payload := []byte("new upload bytes")
	if err := os.WriteFile(source, payload, 0o600); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(root, "target.bin")
	if err := os.WriteFile(target, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := invokeFS(t, "push", fsdecl.PushParams{Source: source, Path: target}, t.TempDir(), "push-fail", dataDir, []string{root}); !proto.Is(err, proto.CONFLICT) {
		t.Fatalf("default overwrite error=%v", err)
	}
	if got, err := os.ReadFile(target); err != nil || string(got) != "old" {
		t.Fatalf("failed push damaged original: data=%q err=%v", got, err)
	}
	if _, err := invokeFS(t, "push", fsdecl.PushParams{Source: source, Path: target, IfExists: "replace", ExpectedVersion: "wrong"}, t.TempDir(), "push-wrong-version", dataDir, []string{root}); !proto.Is(err, proto.CONFLICT) {
		t.Fatalf("version conflict error=%v", err)
	}
	version := contentVersionForTest(t, target)
	raw, err := invokeFS(t, "push", fsdecl.PushParams{Source: source, Path: target, IfExists: "replace", ExpectedVersion: version}, t.TempDir(), "push-replace", dataDir, []string{root})
	result := invokeResult[fsdecl.PushResult](t, raw, err)
	got, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(payload)
	if !reflect.DeepEqual(got, payload) || result.Size != int64(len(payload)) || result.SHA256 != hex.EncodeToString(sum[:]) || result.Version == "" {
		t.Fatalf("push result=%+v target=%q", result, got)
	}
	insideData := filepath.Join(dataDir, "state", "target")
	if err := os.MkdirAll(filepath.Dir(insideData), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := invokeFS(t, "push", fsdecl.PushParams{Source: source, Path: insideData}, t.TempDir(), "push-data-dir", dataDir, nil); err == nil || !strings.Contains(err.Error(), "DataDir") {
		t.Fatalf("DataDir target error=%v", err)
	}
	if _, err := os.Stat(insideData); !os.IsNotExist(err) {
		t.Fatalf("DataDir path unexpectedly created: stat err=%v", err)
	}
}

func TestFSWaitReturnsStableCandidatesAndLatestTimeoutCursor(t *testing.T) {
	directory := t.TempDir()
	old := filepath.Join(directory, "previous.txt")
	if err := os.WriteFile(old, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	oldTime := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	if err := os.Chtimes(old, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}
	baseline := encodeCursor(fileCursor{Mtime: oldTime.UnixNano(), Name: "previous.txt"})
	for name, data := range map[string]string{"candidate-a.txt": "a", "candidate-b.txt": "bb"} {
		if err := os.WriteFile(filepath.Join(directory, name), []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	raw, err := invokeFS(t, "wait", fsdecl.WaitParams{Dir: directory, Glob: "candidate-*.txt", AfterCursor: baseline, StableMS: 5, TimeoutSeconds: 2}, t.TempDir(), "wait-1", "", []string{directory})
	result := invokeResult[fsdecl.WaitResult](t, raw, err)
	if len(result.Candidates) != 2 || result.Candidates[0].Name != "candidate-a.txt" || result.Candidates[1].Name != "candidate-b.txt" || result.Cursor == "" {
		t.Fatalf("wait result=%+v", result)
	}
	for _, candidate := range result.Candidates {
		content, err := os.ReadFile(candidate.Path)
		if err != nil || int64(len(content)) != candidate.Size {
			t.Fatalf("candidate=%+v content=%q err=%v", candidate, content, err)
		}
	}
	timeoutRaw, err := invokeFS(t, "wait", fsdecl.WaitParams{Dir: directory, Glob: "none-*.txt", AfterCursor: result.Cursor, StableMS: 1, TimeoutSeconds: 1}, t.TempDir(), "wait-timeout", "", []string{directory})
	timeout := invokeResult[fsdecl.WaitResult](t, timeoutRaw, err)
	if len(timeout.Candidates) != 0 || timeout.Cursor != result.Cursor {
		t.Fatalf("timeout should be empty with latest cursor: %+v", timeout)
	}
}

func TestFSInvokeRequiresInternalContextAndRejectsUnknownFields(t *testing.T) {
	if _, err := (&Adapter{}).Invoke("stat", []byte(`{"params":{"path":"/tmp"}}`)); !proto.Is(err, proto.BAD_REQUEST) {
		t.Fatalf("missing internal context error=%v", err)
	}
	bad := []byte(`{"params":{"path":"/tmp","unexpected":true},"lease_dir":"/tmp","lease_id":"L","dispatch_id":"D"}`)
	if _, err := (&Adapter{}).Invoke("stat", bad); !proto.Is(err, proto.BAD_REQUEST) {
		t.Fatalf("unknown action field error=%v", err)
	}
	valid, err := json.Marshal(fsdecl.Internal{Params: json.RawMessage(`{"path":"/tmp"}`), LeaseDir: t.TempDir(), LeaseID: "L", DispatchID: "D"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := (&Adapter{}).Invoke("not-an-action", valid); !proto.Is(err, proto.BAD_REQUEST) {
		t.Fatalf("unknown tool error=%v", err)
	}
}

func TestFSPushVersionUsesContentAndDetectsSameMetadataChanges(t *testing.T) {
	root, dataDir := t.TempDir(), t.TempDir()
	source := filepath.Join(t.TempDir(), "source")
	target := filepath.Join(root, "target")
	if err := os.WriteFile(source, []byte("BBBB"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(target, []byte("AAAA"), 0o600); err != nil {
		t.Fatal(err)
	}
	stamp := time.Date(2020, 3, 4, 5, 6, 7, 0, time.UTC)
	if err := os.Chtimes(target, stamp, stamp); err != nil {
		t.Fatal(err)
	}
	originalStatRaw, err := invokeFS(t, "stat", fsdecl.StatParams{Path: target}, t.TempDir(), "version-original", dataDir, []string{root})
	originalStat := invokeResult[fsdecl.StatResult](t, originalStatRaw, err)
	originalVersion := contentVersionForTest(t, target)
	if originalStat.Version != originalVersion || !strings.HasPrefix(originalStat.Version, "sha256:") {
		t.Fatalf("regular file stat version=%q want content version %q", originalStat.Version, originalVersion)
	}

	if err := os.WriteFile(target, []byte("CCCC"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(target, stamp, stamp); err != nil {
		t.Fatal(err)
	}
	changedVersion := contentVersionForTest(t, target)
	if changedVersion == originalVersion {
		t.Fatal("same-size content change did not change SHA-256 version")
	}
	if _, err := invokeFS(t, "push", fsdecl.PushParams{Source: source, Path: target, IfExists: "replace", ExpectedVersion: originalVersion}, t.TempDir(), "version-stale", dataDir, []string{root}); !proto.Is(err, proto.CONFLICT) {
		t.Fatalf("stale content version error=%v", err)
	}
	pushRaw, err := invokeFS(t, "push", fsdecl.PushParams{Source: source, Path: target, IfExists: "replace", ExpectedVersion: changedVersion}, t.TempDir(), "version-current", dataDir, []string{root})
	pushed := invokeResult[fsdecl.PushResult](t, pushRaw, err)
	if pushed.Version != contentVersionForTest(t, target) || pushed.Version != contentVersionForTest(t, source) {
		t.Fatalf("push returned version=%q target/source differ", pushed.Version)
	}
	dirStatRaw, err := invokeFS(t, "stat", fsdecl.StatParams{Path: root}, t.TempDir(), "version-dir", dataDir, []string{root})
	dirStat := invokeResult[fsdecl.StatResult](t, dirStatRaw, err)
	if dirStat.Type != "dir" || dirStat.Version != fileVersion(mustStat(t, root)) {
		t.Fatalf("non-regular metadata version=%+v", dirStat)
	}
}

func TestFSPushFailUsesExclusiveCreateForConcurrentCalls(t *testing.T) {
	root := t.TempDir()
	sourceDir := t.TempDir()
	target := filepath.Join(root, "single-winner.bin")
	payloads := [][]byte{bytes.Repeat([]byte{0xa1}, 16<<20), bytes.Repeat([]byte{0xb2}, 16<<20)}
	type outcome struct {
		raw []byte
		err error
	}
	outcomes := make(chan outcome, len(payloads))
	start := make(chan struct{})
	for i, payload := range payloads {
		source := filepath.Join(sourceDir, fmt.Sprintf("source-%d", i))
		if err := os.WriteFile(source, payload, 0o600); err != nil {
			t.Fatal(err)
		}
		envelope, err := json.Marshal(fsdecl.Internal{
			Params:   json.RawMessage(mustJSON(t, fsdecl.PushParams{Source: source, Path: target})),
			LeaseDir: t.TempDir(), LeaseID: "L", DispatchID: fmt.Sprintf("push-%d", i), Roots: []string{root},
		})
		if err != nil {
			t.Fatal(err)
		}
		go func(params []byte) {
			<-start
			raw, err := (&Adapter{}).Invoke("push", params)
			outcomes <- outcome{raw: raw, err: err}
		}(envelope)
	}
	close(start)
	wins, conflicts := 0, 0
	for range payloads {
		got := <-outcomes
		if proto.Is(got.err, proto.CONFLICT) {
			conflicts++
			continue
		}
		if got.err != nil {
			t.Fatal(got.err)
		}
		wins++
	}
	if wins != 1 || conflicts != 1 {
		t.Fatalf("concurrent fail pushes: wins=%d conflicts=%d, want one each", wins, conflicts)
	}
	written, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(written, payloads[0]) && !bytes.Equal(written, payloads[1]) {
		t.Fatalf("target is not one complete winning payload: size=%d", len(written))
	}
}

func TestFSPushFailRemovesTargetWhenStreamingFails(t *testing.T) {
	sourcePath := filepath.Join(t.TempDir(), "source")
	target := filepath.Join(t.TempDir(), "target")
	if err := os.WriteFile(sourcePath, []byte("payload"), 0o600); err != nil {
		t.Fatal(err)
	}
	source, err := os.Open(sourcePath)
	if err != nil {
		t.Fatal(err)
	}
	info, err := source.Stat()
	if err != nil {
		t.Fatal(err)
	}
	if err := source.Close(); err != nil {
		t.Fatal(err)
	}
	targetBound, err := bindPath(target, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer targetBound.Close()
	if _, err := stagePush(context.Background(), source, info, targetBound, nil, false, &fsdecl.Internal{}, func() error { return nil }); err == nil {
		t.Fatal("closed source unexpectedly streamed")
	}
	if _, err := os.Stat(target); !os.IsNotExist(err) {
		t.Fatalf("partial exclusive target remains after stream failure: %v", err)
	}
	if entries, err := os.ReadDir(filepath.Dir(target)); err != nil || len(entries) != 0 {
		t.Fatalf("failed stream left temporary files: entries=%v err=%v", entries, err)
	}
}

func TestFSWaitDoesNotAdvanceCursorPastUnstableFileAndCapsTimeout(t *testing.T) {
	directory := t.TempDir()
	baselineTime := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	baseline := encodeCursor(fileCursor{Mtime: baselineTime.UnixNano(), Name: "baseline"})
	candidate := filepath.Join(directory, "unstable.txt")
	if err := os.WriteFile(candidate, []byte("partial"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(candidate, baselineTime.Add(time.Hour), baselineTime.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	raw, err := invokeFS(t, "wait", fsdecl.WaitParams{Dir: directory, Glob: "unstable.txt", AfterCursor: baseline, StableMS: 5000, TimeoutSeconds: 1}, t.TempDir(), "wait-unstable", "", []string{directory})
	result := invokeResult[fsdecl.WaitResult](t, raw, err)
	if len(result.Candidates) != 0 || result.Cursor != baseline {
		t.Fatalf("unstable candidate advanced cursor: %+v", result)
	}
	stableRaw, err := invokeFS(t, "wait", fsdecl.WaitParams{Dir: directory, Glob: "unstable.txt", AfterCursor: baseline, StableMS: 5, TimeoutSeconds: 2}, t.TempDir(), "wait-stable", "", []string{directory})
	stable := invokeResult[fsdecl.WaitResult](t, stableRaw, err)
	if len(stable.Candidates) != 1 || stable.Candidates[0].Name != "unstable.txt" || stable.Cursor != encodeCursor(fileCursor{Mtime: mustStat(t, candidate).ModTime().UnixNano(), Name: "unstable.txt"}) {
		t.Fatalf("stable candidate did not advance its cursor: %+v", stable)
	}
	if _, err := invokeFS(t, "wait", fsdecl.WaitParams{Dir: directory, TimeoutSeconds: 601}, t.TempDir(), "wait-over-timeout", "", []string{directory}); !proto.Is(err, proto.BAD_REQUEST) {
		t.Fatalf("timeout over hard cap error=%v", err)
	}
}

func TestFSPushReplaceSerializesExpectedVersion(t *testing.T) {
	root := t.TempDir()
	sourceDir := t.TempDir()
	target := filepath.Join(root, "shared.bin")
	if err := os.WriteFile(target, bytes.Repeat([]byte{0x33}, 32<<20), 0o600); err != nil {
		t.Fatal(err)
	}
	expectedVersion := contentVersionForTest(t, target)
	payloads := [][]byte{[]byte("winner-a"), []byte("winner-b")}
	type outcome struct {
		index int
		raw   []byte
		err   error
	}
	adapter := &Adapter{}
	outcomes := make(chan outcome, len(payloads))
	start := make(chan struct{})
	for i, payload := range payloads {
		source := filepath.Join(sourceDir, fmt.Sprintf("source-%d", i))
		if err := os.WriteFile(source, payload, 0o600); err != nil {
			t.Fatal(err)
		}
		params, err := json.Marshal(fsdecl.PushParams{Source: source, Path: target, IfExists: "replace", ExpectedVersion: expectedVersion})
		if err != nil {
			t.Fatal(err)
		}
		envelope, err := json.Marshal(fsdecl.Internal{
			Params: params, LeaseDir: t.TempDir(), LeaseID: fmt.Sprintf("lease-%d", i), DispatchID: fmt.Sprintf("push-%d", i), Roots: []string{root},
		})
		if err != nil {
			t.Fatal(err)
		}
		go func(index int, encoded []byte) {
			<-start
			raw, err := adapter.Invoke("push", encoded)
			outcomes <- outcome{index: index, raw: raw, err: err}
		}(i, envelope)
	}
	close(start)
	winner, successes, conflicts := -1, 0, 0
	for range payloads {
		got := <-outcomes
		if proto.Is(got.err, proto.CONFLICT) {
			conflicts++
			continue
		}
		if got.err != nil {
			t.Fatal(got.err)
		}
		var result fsdecl.PushResult
		if err := json.Unmarshal(got.raw, &result); err != nil {
			t.Fatal(err)
		}
		winner = got.index
		successes++
	}
	if successes != 1 || conflicts != 1 {
		t.Fatalf("same-version parallel replace: successes=%d conflicts=%d, want one each", successes, conflicts)
	}
	contents, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(contents, payloads[winner]) {
		t.Fatal("target content does not match the successful replace result")
	}
	adapter.targetLocksMu.Lock()
	remainingLocks := len(adapter.targetLocks)
	adapter.targetLocksMu.Unlock()
	if remainingLocks != 0 {
		t.Fatalf("target lock entries leaked after completion: %d", remainingLocks)
	}
}

func TestFSListDoesNotValidateOrHashBeyondCurrentPage(t *testing.T) {
	root := t.TempDir()
	dataDir := filepath.Join(root, "data")
	if err := os.Mkdir(dataDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dataDir, "node.token"), []byte("token"), 0o600); err != nil {
		t.Fatal(err)
	}
	firstPath := filepath.Join(root, "a.txt")
	if err := os.WriteFile(firstPath, []byte("first page"), 0o600); err != nil {
		t.Fatal(err)
	}
	firstRaw, err := invokeFS(t, "list", fsdecl.ListParams{Path: root, Limit: 1}, t.TempDir(), "list-page-1", dataDir, []string{root})
	first := invokeResult[fsdecl.ListResult](t, firstRaw, err)
	if len(first.Entries) != 1 || first.Entries[0].Name != "a.txt" || first.NextCursor != "a.txt" {
		t.Fatalf("first page=%+v", first)
	}
	if _, err := invokeFS(t, "list", fsdecl.ListParams{Path: root, Limit: 1, Cursor: first.NextCursor}, t.TempDir(), "list-page-2", dataDir, []string{root}); err == nil {
		t.Fatal("next page did not validate its DataDir entry")
	}
}

// pushBinding 是 push 的一种绑定形态：有无 Roots 决定按词法名还是解析名做 I/O，
// 有无 DataDir 决定目标是否 retarget 到父目录句柄。生产入口总带 DataDir，
// 且 DataDir 与目标同处一个根时才走 retarget，所以 DataDir 放在根内。
type pushBinding struct {
	name    string
	dataDir string
	roots   []string
}

func pushBindings(t *testing.T) (root string, bindings []pushBinding) {
	t.Helper()
	root = canonicalTempDir(t)
	dataDir := filepath.Join(root, "aru-data")
	if err := os.Mkdir(dataDir, 0o700); err != nil {
		t.Fatal(err)
	}
	return root, []pushBinding{
		{name: "rooted", dataDir: dataDir, roots: []string{root}},
		{name: "unrooted", dataDir: dataDir},
		{name: "rooted-no-datadir", roots: []string{root}},
		{name: "unrooted-no-datadir"},
	}
}

// 覆盖已有文件后权限位必须不变：0755 脚本与 0644 配置替换后仍是原权限且字节已更新，
// 回报的路径、哈希与磁盘对象一致；版本不符时字节与权限都不动；新建文件仍是 0600。
// 改回「暂存文件以 0600 直接改名发布」时，本测试在权限断言处变红。
func TestFSPushReplaceKeepsTargetPermissionBits(t *testing.T) {
	requirePermissionBits(t)
	for _, tc := range []struct {
		name string
		perm os.FileMode
	}{{"script", 0o755}, {"config", 0o644}} {
		root, bindings := pushBindings(t)
		for _, binding := range bindings {
			t.Run(tc.name+"-"+binding.name, func(t *testing.T) {
				dir := filepath.Join(root, tc.name+"-"+binding.name)
				if err := os.Mkdir(dir, 0o700); err != nil {
					t.Fatal(err)
				}
				target := filepath.Join(dir, tc.name)
				if err := os.WriteFile(target, []byte("old"), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(target, tc.perm); err != nil {
					t.Fatal(err)
				}
				source := filepath.Join(t.TempDir(), "upload.bin")
				payload := []byte("replacement bytes")
				if err := os.WriteFile(source, payload, 0o600); err != nil {
					t.Fatal(err)
				}
				push := func(path string, params fsdecl.PushParams) ([]byte, error) {
					params.Source, params.Path = source, path
					return invokeFS(t, "push", params, t.TempDir(), "push-"+tc.name+"-"+binding.name, binding.dataDir, binding.roots)
				}
				if _, err := push(target, fsdecl.PushParams{IfExists: "replace", ExpectedVersion: "sha256:stale"}); !proto.Is(err, proto.CONFLICT) {
					t.Fatalf("stale version error=%v, want %s", err, proto.CONFLICT)
				}
				if got, mode := mustRead(t, target), mustStat(t, target).Mode().Perm(); got != "old" || mode != tc.perm {
					t.Fatalf("stale-version push changed the target: bytes=%q mode=%o, want the original bytes and %o", got, mode, tc.perm)
				}
				raw, err := push(target, fsdecl.PushParams{IfExists: "replace", ExpectedVersion: contentVersionForTest(t, target)})
				pushed := invokeResult[fsdecl.PushResult](t, raw, err)
				if got := mustStat(t, target).Mode().Perm(); got != tc.perm {
					t.Fatalf("permission bits after replace=%o, want %o", got, tc.perm)
				}
				sum := sha256.Sum256(payload)
				if pushed.Path != target || pushed.Size != int64(len(payload)) || pushed.SHA256 != hex.EncodeToString(sum[:]) || pushed.Version != contentVersionForTest(t, target) || mustRead(t, pushed.Path) != string(payload) {
					t.Fatalf("push result=%+v disagrees with the replaced file on disk", pushed)
				}
				statRaw, err := invokeFS(t, "stat", fsdecl.StatParams{Path: pushed.Path}, t.TempDir(), "stat-"+tc.name, binding.dataDir, binding.roots)
				statted := invokeResult[fsdecl.StatResult](t, statRaw, err)
				if statted.Type != "file" || statted.Size != pushed.Size || statted.Version != pushed.Version {
					t.Fatalf("stat of the replaced file=%+v disagrees with push result=%+v", statted, pushed)
				}
				for _, fresh := range []struct {
					name   string
					params fsdecl.PushParams
				}{{"fail", fsdecl.PushParams{}}, {"replace", fsdecl.PushParams{IfExists: "replace"}}} {
					path := filepath.Join(dir, "fresh-"+fresh.name)
					fresh.params.Source = source
					raw, err := push(path, fresh.params)
					if got := invokeResult[fsdecl.PushResult](t, raw, err).Path; got != path {
						t.Fatalf("created path=%q, want %q", got, path)
					}
					if got := mustStat(t, path).Mode().Perm(); got != 0o600 {
						t.Fatalf("new file %s mode=%o, want the unchanged default 0600", path, got)
					}
				}
			})
		}
	}
}

// 目标末段是符号链接时 push 必须明确拒绝（push-target-symlink）：既不把链接条目换成
// 普通文件后回报目标路径，也不穿过链接改写目标；链接条目与目标内容、权限保持原样，
// 且不留暂存残留。改回「按解析路径校验后 rename 到词法名 / 解析名」时，replace 用例
// 在「期望拒绝却拿到结果」处变红，fail 用例在错误码处变红。
func TestFSPushRejectsFinalSymlinkTarget(t *testing.T) {
	root, bindings := pushBindings(t)
	outside := t.TempDir()
	if err := os.Symlink("probe", filepath.Join(root, ".symlink-probe")); err != nil {
		t.Skipf("symlink not available in this test environment: %v", err)
	}
	if err := os.Remove(filepath.Join(root, ".symlink-probe")); err != nil {
		t.Fatal(err)
	}
	// 链接条目的位置：与目标同目录（相对 / 绝对链接），或放在绑定根之外而目标仍在根内
	// （rooted 此时经 locateInRoot 按解析名落到根里）。
	shapes := []struct {
		name     string
		absolute bool
		outside  bool
	}{{name: "relative"}, {name: "absolute", absolute: true}, {name: "outside-root", absolute: true, outside: true}}
	for _, binding := range bindings {
		for _, shape := range shapes {
			for _, mode := range []string{"fail", "replace"} {
				t.Run(binding.name+"/"+shape.name+"/"+mode, func(t *testing.T) {
					dir := filepath.Join(root, binding.name+"-"+shape.name+"-"+mode)
					if err := os.Mkdir(dir, 0o700); err != nil {
						t.Fatal(err)
					}
					target := filepath.Join(dir, "real.sh")
					if err := os.WriteFile(target, []byte("target-bytes"), 0o600); err != nil {
						t.Fatal(err)
					}
					if err := os.Chmod(target, 0o755); err != nil {
						t.Fatal(err)
					}
					linkDir, goal := dir, "real.sh"
					if shape.absolute {
						goal = target
					}
					wantEntries := map[string][]string{dir: {"alias.sh", "real.sh"}}
					if shape.outside {
						linkDir = filepath.Join(outside, binding.name+"-"+mode)
						if err := os.Mkdir(linkDir, 0o700); err != nil {
							t.Fatal(err)
						}
						wantEntries = map[string][]string{dir: {"real.sh"}, linkDir: {"alias.sh"}}
					}
					link := filepath.Join(linkDir, "alias.sh")
					if err := os.Symlink(goal, link); err != nil {
						t.Fatal(err)
					}
					snapshot := func() string {
						t.Helper()
						info, err := os.Lstat(link)
						if err != nil {
							t.Fatal(err)
						}
						pointsTo, err := os.Readlink(link)
						if err != nil {
							t.Fatalf("link entry is no longer a symbolic link: %v", err)
						}
						return fmt.Sprintf("%v|%s|%o|%s", info.Mode(), pointsTo, mustStat(t, target).Mode().Perm(), mustRead(t, target))
					}
					before := snapshot()
					source := filepath.Join(t.TempDir(), "upload.bin")
					if err := os.WriteFile(source, []byte("via-link"), 0o600); err != nil {
						t.Fatal(err)
					}
					params := fsdecl.PushParams{Source: source, Path: link, IfExists: mode}
					if mode == "replace" {
						params.ExpectedVersion = contentVersionForTest(t, target)
					}
					out, err := invokeFS(t, "push", params, t.TempDir(), "push-link-"+binding.name+"-"+shape.name+"-"+mode, binding.dataDir, binding.roots)
					if !proto.Is(err, proto.BAD_REQUEST) || !strings.Contains(err.Error(), "push-target-symlink") || out != nil {
						t.Fatalf("push to a final symlink result=%s err=%v, want BAD_REQUEST push-target-symlink", out, err)
					}
					if after := snapshot(); after != before {
						t.Fatalf("rejected push changed the link entry or its target: %s -> %s", before, after)
					}
					for path, want := range wantEntries {
						entries, err := os.ReadDir(path)
						if err != nil {
							t.Fatal(err)
						}
						var names []string
						for _, entry := range entries {
							names = append(names, entry.Name())
						}
						if !reflect.DeepEqual(names, want) {
							t.Fatalf("entries of %s after rejected push=%v, want %v and no staging leftovers", path, names, want)
						}
					}
				})
			}
		}
	}
}

// 暂存阶段必须保持限制性权限：复制与回读校验期间暂存文件一直是 0600，覆盖目标的权限位
// 只在发布前才落上去。改成「暂存文件一创建就带目标权限」时，本测试在首次观察处变红；
// 删掉 chmod 或把它挪到 rename 之后时，在 claim 时刻的断言处变红。
func TestFSPushStagingStaysRestrictiveUntilPublish(t *testing.T) {
	requirePermissionBits(t)
	root := canonicalTempDir(t)
	dataDir := filepath.Join(root, "aru-data")
	dir := filepath.Join(root, "bin")
	for _, path := range []string{dataDir, dir} {
		if err := os.Mkdir(path, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	target := filepath.Join(dir, "script")
	if err := os.WriteFile(target, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(target, 0o755); err != nil {
		t.Fatal(err)
	}
	source := filepath.Join(t.TempDir(), "upload.bin")
	payload := bytes.Repeat([]byte("0123456789abcdef"), (512<<10)/16)
	if err := os.WriteFile(source, payload, 0o600); err != nil {
		t.Fatal(err)
	}
	envelope, err := json.Marshal(fsdecl.Internal{
		Params: mustJSON(t, fsdecl.PushParams{
			Source: source, Path: target, IfExists: "replace", ExpectedVersion: contentVersionForTest(t, target),
		}),
		LeaseDir: t.TempDir(), LeaseID: "lease", DispatchID: "push-staging", DataDir: dataDir, Roots: []string{root},
	})
	if err != nil {
		t.Fatal(err)
	}
	watch := &stagingWatch{Context: t.Context(), dir: dir}
	raw, err := (&Adapter{}).InvokeContext(watch, "push", envelope, func() error {
		staged, err := stagingModes(dir)
		if err != nil {
			return err
		}
		if len(staged) != 1 || staged[0] != 0o755 {
			return fmt.Errorf("staging modes at commit=%v, want exactly one file carrying the target's 0755 before publication", staged)
		}
		if got := mustRead(t, target); got != "old" {
			return fmt.Errorf("target bytes at commit=%q, want the original until publication", got)
		}
		return nil
	})
	invokeResult[fsdecl.PushResult](t, raw, err)
	if watch.err != nil {
		t.Fatal(watch.err)
	}
	// 版本校验会读目标文件：暂存之前读不到暂存名，提交前复核时暂存文件已是目标权限。
	// 所以可观察的序列是「前段全 0600，后段全 0755，只切换一次」，且两段都非空。
	opened := 0
	for opened < len(watch.modes) && watch.modes[opened] == 0o600 {
		opened++
	}
	if opened == 0 || opened == len(watch.modes) {
		t.Fatalf("staging modes seen at read checkpoints=%o, want 0600 during the copy and the target's mode before publication", watch.modes)
	}
	for _, mode := range watch.modes[opened:] {
		if mode != 0o755 {
			t.Fatalf("staging modes seen at read checkpoints=%o, want a single switch from 0600 to the target's 0755", watch.modes)
		}
	}
	if got := mustStat(t, target).Mode().Perm(); got != 0o755 {
		t.Fatalf("permission bits after replace=%o, want 755", got)
	}
	if got := mustRead(t, target); got != string(payload) {
		t.Fatalf("target bytes after replace: %d bytes, want the %d uploaded bytes", len(got), len(payload))
	}
}

// stagingWatch 在复制与回读校验的每次读检查处记录暂存文件的权限位：两段读取都经
// contextReader 调 context.Cause，观察点因此落在暂存名已创建、尚未发布的阶段。
// 每次观察同步发生在读循环里，不靠 sleep 猜时序。
type stagingWatch struct {
	context.Context
	dir   string
	modes []os.FileMode
	err   error
}

func (w *stagingWatch) Err() error {
	modes, err := stagingModes(w.dir)
	if err != nil {
		w.err = err
	} else {
		w.modes = append(w.modes, modes...)
	}
	return w.Context.Err()
}

// stagingModes 按目录读取顺序返回其中 push 暂存名的权限位。
func stagingModes(dir string) ([]os.FileMode, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var modes []os.FileMode
	for _, entry := range entries {
		if !isPushTempName(entry.Name()) {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			return nil, err
		}
		modes = append(modes, info.Mode().Perm())
	}
	return modes, nil
}

// requirePermissionBits 确认当前环境能表达 Unix 权限位；Windows 只有只读属性，
// chmod 之后 stat 读不回 0755，权限断言在该环境无从成立。
func requirePermissionBits(t *testing.T) {
	t.Helper()
	probe := filepath.Join(t.TempDir(), "probe")
	if err := os.WriteFile(probe, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(probe, 0o755); err != nil {
		t.Fatal(err)
	}
	if got := mustStat(t, probe).Mode().Perm(); got != 0o755 {
		t.Skipf("permission bits are not representable in this test environment: stat reports %o after chmod 0755", got)
	}
}

func mustJSON(t *testing.T, value any) []byte {
	t.Helper()
	encoded, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return encoded
}

func contentVersionForTest(t *testing.T, path string) string {
	t.Helper()
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(content)
	return "sha256:" + hex.EncodeToString(digest[:])
}

func mustStat(t *testing.T, path string) os.FileInfo {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return info
}
