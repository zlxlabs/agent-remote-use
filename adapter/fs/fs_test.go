package fs

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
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
	if result.Type != "file" || result.Size != int64(len(content)) || result.ResolvedPath != file || result.Version != fileVersion(mustStat(t, file)) {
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
	for name, data := range map[string]string{"b.txt": "b", "a.txt": "a", "c.log": "c"} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	firstRaw, err := invokeFS(t, "list", fsdecl.ListParams{Path: root, Glob: "*.txt", Limit: 1}, t.TempDir(), "list-1", "", []string{root})
	first := invokeResult[fsdecl.ListResult](t, firstRaw, err)
	if len(first.Entries) != 1 || first.Entries[0].Name != "a.txt" || first.NextCursor != "1" {
		t.Fatalf("first page=%+v", first)
	}
	secondRaw, err := invokeFS(t, "list", fsdecl.ListParams{Path: root, Glob: "*.txt", Limit: 1, Cursor: first.NextCursor}, t.TempDir(), "list-2", "", []string{root})
	second := invokeResult[fsdecl.ListResult](t, secondRaw, err)
	if len(second.Entries) != 1 || second.Entries[0].Name != "b.txt" || second.NextCursor != "" {
		t.Fatalf("second page=%+v", second)
	}
	if _, err := invokeFS(t, "list", fsdecl.ListParams{Path: root, Limit: 1001}, t.TempDir(), "list-3", "", nil); !proto.Is(err, proto.BAD_REQUEST) {
		t.Fatalf("over-limit list error=%v", err)
	}
	if _, err := invokeFS(t, "list", fsdecl.ListParams{Path: root, Cursor: "not-an-index"}, t.TempDir(), "list-4", "", nil); !proto.Is(err, proto.BAD_REQUEST) {
		t.Fatalf("malformed list cursor error=%v", err)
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
	version := fileVersion(mustStat(t, target))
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

func mustStat(t *testing.T, path string) os.FileInfo {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return info
}
