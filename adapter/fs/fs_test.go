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
	"testing/synctest"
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

func TestFSListMetadataWithoutReadingFiles(t *testing.T) {
	root := t.TempDir()
	for _, name := range []string{"normal", "unreadable", "writing"} {
		if err := os.WriteFile(filepath.Join(root, name), []byte("data"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chmod(filepath.Join(root, "unreadable"), 0); err != nil {
		t.Fatal(err)
	}
	writer, err := os.OpenFile(filepath.Join(root, "writing"), os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	stop, started, done := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	go func() {
		if _, err := writer.Write([]byte("x")); err != nil {
			done <- err
			close(started)
			return
		}
		close(started)
		for {
			select {
			case <-stop:
				done <- writer.Close()
				return
			default:
				if _, err := writer.Write([]byte("x")); err != nil {
					done <- err
					return
				}
			}
		}
	}()
	<-started
	raw, listErr := invokeFS(t, "list", fsdecl.ListParams{Path: root}, t.TempDir(), "list-metadata", "", []string{root})
	close(stop)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	var result struct {
		Entries []map[string]any `json:"entries"`
	}
	if listErr != nil {
		t.Fatal(listErr)
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		t.Fatal(err)
	}
	if len(result.Entries) != 3 {
		t.Fatalf("entries=%s", raw)
	}
	for i, name := range []string{"normal", "unreadable", "writing"} {
		entry := result.Entries[i]
		size, sizeOK := entry["size"].(float64)
		mtime, timeOK := entry["mtime"].(string)
		if entry["name"] != name || entry["type"] != "file" || !sizeOK || size < 4 || !timeOK || mtime == "" {
			t.Fatalf("entry=%v", entry)
		}
		if _, ok := entry["version"]; ok {
			t.Fatalf("list returned content version: %v", entry)
		}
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
	watermark, err := decodeCursor(result.Cursor)
	if err != nil {
		t.Fatal(err)
	}
	for name, stamp := range map[string]time.Time{
		"moved-old.txt":   time.Unix(0, watermark.Mtime-1e9),
		"a-same-time.txt": time.Unix(0, watermark.Mtime),
	} {
		outside := filepath.Join(t.TempDir(), name)
		if err := os.WriteFile(outside, []byte("moved"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(outside, stamp, stamp); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(outside, filepath.Join(directory, name)); err != nil {
			t.Fatal(err)
		}
	}
	var oldRaw []byte
	oldLeaseDir := t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		oldRaw, err = invokeFS(t, "wait", fsdecl.WaitParams{Dir: directory, AfterCursor: result.Cursor, StableMS: 1, TimeoutSeconds: 1}, oldLeaseDir, "wait-old", "", []string{directory})
	})
	oldResult := invokeResult[fsdecl.WaitResult](t, oldRaw, err)
	if len(oldResult.Candidates) != 0 || oldResult.Cursor != result.Cursor {
		t.Fatalf("moved older files advanced cursor: %+v", oldResult)
	}
	listedRaw, err := invokeFS(t, "list", fsdecl.ListParams{Path: directory}, t.TempDir(), "list-moved", "", []string{directory})
	listed := invokeResult[fsdecl.ListResult](t, listedRaw, err)
	if len(listed.Entries) != 5 || listed.Entries[0].Name != "a-same-time.txt" || listed.Entries[3].Name != "moved-old.txt" {
		t.Fatalf("list missing moved files: %+v", listed)
	}
	newPath := filepath.Join(directory, "new.txt")
	if err := os.WriteFile(newPath, []byte("new"), 0o600); err != nil {
		t.Fatal(err)
	}
	newTime := time.Unix(0, watermark.Mtime+1e9)
	if err := os.Chtimes(newPath, newTime, newTime); err != nil {
		t.Fatal(err)
	}
	newRaw, err := invokeFS(t, "wait", fsdecl.WaitParams{Dir: directory, AfterCursor: result.Cursor, StableMS: 1, TimeoutSeconds: 2}, t.TempDir(), "wait-new", "", []string{directory})
	newResult := invokeResult[fsdecl.WaitResult](t, newRaw, err)
	if len(newResult.Candidates) != 1 || newResult.Candidates[0].Name != "new.txt" {
		t.Fatalf("new candidate=%+v", newResult)
	}
	var timeoutRaw []byte
	timeoutLeaseDir := t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		timeoutRaw, err = invokeFS(t, "wait", fsdecl.WaitParams{Dir: directory, Glob: "none-*.txt", AfterCursor: result.Cursor, StableMS: 1, TimeoutSeconds: 1}, timeoutLeaseDir, "wait-timeout", "", []string{directory})
	})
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
	currentRaw, err := invokeFS(t, "stat", fsdecl.StatParams{Path: target}, t.TempDir(), "version-current-stat", dataDir, []string{root})
	current := invokeResult[fsdecl.StatResult](t, currentRaw, err)
	if current.Version != changedVersion {
		t.Fatalf("current stat version=%q want %q", current.Version, changedVersion)
	}
	pushRaw, err := invokeFS(t, "push", fsdecl.PushParams{Source: source, Path: target, IfExists: "replace", ExpectedVersion: current.Version}, t.TempDir(), "version-current", dataDir, []string{root})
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
	if _, err := stagePush(context.Background(), source, info, targetBound, false, &fsdecl.Internal{}, func() error { return nil }); err == nil {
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
	var raw []byte
	var err error
	unstableLeaseDir := t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		raw, err = invokeFS(t, "wait", fsdecl.WaitParams{Dir: directory, Glob: "unstable.txt", AfterCursor: baseline, StableMS: 5000, TimeoutSeconds: 1}, unstableLeaseDir, "wait-unstable", "", []string{directory})
	})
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
