package node

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	fsdecl "github.com/zlxlabs/agent-remote-use/adapter/fs/decl"
	"github.com/zlxlabs/agent-remote-use/lease"
	"github.com/zlxlabs/agent-remote-use/proto"
)

// newFSNodeForTest 构造带 fs 配置的节点；gwURL 指向假网关供产物上传与
// 输入文件拉取使用。
func newFSNodeForTest(t *testing.T, allow bool, gwURL, dataDir string, roots []string) *Node {
	t.Helper()
	n, err := New(Config{
		GatewayURL: gwURL, Token: "t", Device: "mac1",
		DataDir: dataDir, AllowFS: allow, FSRoots: roots,
	})
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func grantFSLease(n *Node, leaseID string, resources ...string) {
	n.mu.Lock()
	n.leases[leaseID] = &leaseEntry{wire: proto.LeaseWire{ID: leaseID, Device: "mac1", Resources: resources}}
	n.mu.Unlock()
}

// AllowFS=false 时不挂载 fs 适配器：authorize 直接 CAPABILITY_DENIED，不产生
// 调用行、不下载文件。改坏 attachFS 的设备配置闸或 authorize 校验会红。
func TestFSDeniedWhenDeviceConfigDisallows(t *testing.T) {
	fg := newFakeGateway(t)
	fg.setFile([]byte("unused"), "app.bin")
	n := newFSNodeForTest(t, false, fg.srv.URL, t.TempDir(), nil)
	if _, ok := n.invoker(lease.ResourceFS); ok {
		t.Fatal("fs adapter must not be attached without --allow-fs")
	}
	grantFSLease(n, "L1", lease.ResourceFS)
	resp := n.handleCall(proto.WSMessage{
		CallID: "c1", DispatchID: "d1", LeaseID: "L1", Resource: lease.ResourceFS, Tool: "stat",
		Params: json.RawMessage(`{"path":"/tmp/x"}`),
	})
	if resp.Status != proto.CallFailed || !strings.HasPrefix(resp.Error, proto.CAPABILITY_DENIED) {
		t.Fatalf("status=%s error=%s", resp.Status, resp.Error)
	}
	if got := fg.fetchCount(); got != 0 {
		t.Fatalf("device capability denial fetched files %d times", got)
	}
}

// AllowFS=true 时挂载适配器并满足启动期显式清理契约；hello 上报 fs 资源与
// 声明摘要（经 declSource）；fs 是伴随资源，单独持有（无桌面资源）的租约
// 可以直接调用。改坏挂载、清理契约声明或伴随语义会红。
func TestFSAttachedWithCleanupContractAndCompanionLease(t *testing.T) {
	dataDir := t.TempDir()
	n := newFSNodeForTest(t, true, "http://127.0.0.1:1", dataDir, nil)
	inv, ok := n.invoker(lease.ResourceFS)
	if !ok {
		t.Fatal("fs adapter must be attached with --allow-fs")
	}
	if err := validateCleanupContract(lease.ResourceFS, inv); err != nil {
		t.Fatalf("cleanup contract: %v", err)
	}
	declarer, ok := inv.(declSource)
	if !ok || declarer.Decl().Resource != lease.ResourceFS {
		t.Fatalf("fs invoker must expose the declaration, got %v", ok)
	}
	if adapters := resourceAdaptersOf(n.inv); adapters[lease.ResourceFS] != fsdecl.Name {
		t.Fatalf("hello adapters must report fs: %v", adapters)
	}
	if digests := resourceDigestsOf(n.inv); digests[lease.ResourceFS] == "" {
		t.Fatalf("hello digests must cover fs: %v", digests)
	}

	root := t.TempDir()
	src := filepath.Join(root, "hello.txt")
	if err := os.WriteFile(src, []byte("companion"), 0o600); err != nil {
		t.Fatal(err)
	}
	grantFSLease(n, "L-companion", lease.ResourceFS)
	resp := n.handleCall(proto.WSMessage{
		CallID: "c2", DispatchID: "d2", LeaseID: "L-companion", Resource: lease.ResourceFS, Tool: "stat",
		Params: json.RawMessage(`{"path":"` + src + `"}`),
	})
	if resp.Status != proto.CallSucceeded {
		t.Fatalf("fs-only lease stat failed: %s (%s)", resp.Status, resp.Error)
	}
	var stat fsdecl.StatResult
	if err := json.Unmarshal(resp.Result, &stat); err != nil {
		t.Fatal(err, string(resp.Result))
	}
	if stat.Size != int64(len("companion")) {
		t.Fatalf("stat=%+v", stat)
	}
}

// InvokeWithContext 注入节点可信上下文信封（lease 上下文 + DataDir + Roots），
// 调用方参数里的伪造字段不生效。跨边界断言上游实际收到的信封字节。
// 改坏信封注入会红。
func TestFSCallAdapterInjectsTrustedEnvelope(t *testing.T) {
	rec := &recordingFS{}
	dataDir := t.TempDir()
	n, err := New(Config{
		GatewayURL: "http://127.0.0.1:1", Token: "t", Device: "mac1",
		DataDir: dataDir, AllowFS: true,
		FSRoots:  []string{"/srv/share"},
		Adapters: map[string]Invoker{lease.ResourceFS: rec},
	})
	if err != nil {
		t.Fatal(err)
	}
	grantFSLease(n, "L-env", lease.ResourceFS)
	resp := n.handleCall(proto.WSMessage{
		CallID: "c3", DispatchID: "d3", LeaseID: "L-env", Resource: lease.ResourceFS, Tool: "stat",
		Params: json.RawMessage(`{"path":"/srv/share/f","lease_dir":"/tmp/forged","data_dir":"/tmp/forged-data","roots":["/evil"]}`),
	})
	if resp.Status != proto.CallSucceeded {
		t.Fatalf("call failed: %s", resp.Error)
	}
	if len(rec.envelopes) != 1 {
		t.Fatalf("upstream invoked %d times", len(rec.envelopes))
	}
	var in fsdecl.Internal
	if err := json.Unmarshal(rec.envelopes[0], &in); err != nil {
		t.Fatal(err, string(rec.envelopes[0]))
	}
	if in.LeaseID != "L-env" || in.DispatchID != "d3" {
		t.Fatalf("lease context not injected: %+v", in)
	}
	if want := filepath.Join(dataDir, "leases", "L-env"); in.LeaseDir != want {
		t.Fatalf("lease_dir=%q want %q", in.LeaseDir, want)
	}
	if in.DataDir != dataDir || len(in.Roots) != 1 || in.Roots[0] != "/srv/share" {
		t.Fatalf("node config not injected: %+v", in)
	}
	var p fsdecl.StatParams
	if err := json.Unmarshal(in.Params, &p); err != nil || p.Path != "/srv/share/f" {
		t.Fatalf("caller params must pass through untouched: %v %s", err, string(in.Params))
	}
}

// PrepareCall：DataDir 为空时在进上游前明确拒绝；非空时参数原样返回
// （push.source 的替换交给 prepareStage 通用通道）。改坏校验顺序会红。
func TestFSPrepareCallRequiresDataDir(t *testing.T) {
	env := &callEnv{LeaseID: "L", Resource: lease.ResourceFS, Tool: "push"}
	params := json.RawMessage(`{"source":"aru-file:f1","path":"/srv/x"}`)

	_, err := fsCallAdapter{}.PrepareCall(env, CallContext{DataDir: ""}, "push", params)
	if err == nil || !strings.HasPrefix(err.Error(), proto.BAD_REQUEST) {
		t.Fatalf("empty data-dir: err=%v", err)
	}
	got, err := fsCallAdapter{}.PrepareCall(env, CallContext{DataDir: "/data"}, "push", params)
	if err != nil || string(got) != string(params) {
		t.Fatalf("params must pass through: %s err=%v", got, err)
	}
}

// fs pull 全链路：租约目录产物真实上传网关换成文件 ID，产物字节与源一致；
// FSRoots 限制路径根。改坏 pull 编排、产物上传或 roots 校验会红。
func TestFSPullUploadsSnapshotArtifact(t *testing.T) {
	fg := newFakeGateway(t)
	root := t.TempDir()
	src := filepath.Join(root, "data.bin")
	content := []byte{0x00, 0xff, 0x7f, 'B', 0x0d, 0x0a, 0x00}
	if err := os.WriteFile(src, content, 0o600); err != nil {
		t.Fatal(err)
	}
	dataDir := t.TempDir()
	n := newFSNodeForTest(t, true, fg.srv.URL, dataDir, []string{root})
	grantFSLease(n, "L-pull", lease.ResourceFS)

	resp := n.handleCall(proto.WSMessage{
		CallID: "c4", DispatchID: "d4", LeaseID: "L-pull", Resource: lease.ResourceFS, Tool: "pull",
		Params: json.RawMessage(`{"path":"` + src + `"}`),
	})
	if resp.Status != proto.CallSucceeded {
		t.Fatalf("pull failed: %s (%s)", resp.Status, resp.Error)
	}
	var pr fsdecl.PullResult
	if err := json.Unmarshal(resp.Result, &pr); err != nil {
		t.Fatal(err, string(resp.Result))
	}
	if pr.File != "f_art_1" || pr.Name != "data.bin" || pr.Size != int64(len(content)) {
		t.Fatalf("pull result=%+v", pr)
	}
	if sum := pr.SHA256; len(sum) != 64 {
		t.Fatalf("sha256=%q", sum)
	}
	// 跨边界断言：产物上传到网关的字节与源文件逐字节一致。
	if len(fg.artifacts) != 1 || string(fg.artifacts[0].body) != string(content) {
		t.Fatalf("uploaded artifacts=%d body mismatch", len(fg.artifacts))
	}
}

// FSRoots 非空时根目录之外的路径拒绝（fs path is outside allowed roots）。
// 改坏 roots 传递或校验会红。
func TestFSPullRejectsPathOutsideRoots(t *testing.T) {
	fg := newFakeGateway(t)
	root := t.TempDir()
	outside := filepath.Join(t.TempDir(), "secret.txt")
	if err := os.WriteFile(outside, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	n := newFSNodeForTest(t, true, fg.srv.URL, t.TempDir(), []string{root})
	grantFSLease(n, "L-root", lease.ResourceFS)
	resp := n.handleCall(proto.WSMessage{
		CallID: "c5", DispatchID: "d5", LeaseID: "L-root", Resource: lease.ResourceFS, Tool: "pull",
		Params: json.RawMessage(`{"path":"` + outside + `"}`),
	})
	if resp.Status != proto.CallFailed || !strings.Contains(resp.Error, "outside allowed roots") {
		t.Fatalf("status=%s error=%s", resp.Status, resp.Error)
	}
	if got := fg.fetchCount(); got != 0 {
		t.Fatalf("rejected pull fetched files %d times", got)
	}
}

func TestFSPullRejectsNodeDataWithoutArtifact(t *testing.T) {
	fg := newFakeGateway(t)
	dataDir := t.TempDir()
	source := filepath.Join(dataDir, "node.token")
	if err := os.WriteFile(source, []byte("synthetic-fixture"), 0o600); err != nil {
		t.Fatal(err)
	}
	n := newFSNodeForTest(t, true, fg.srv.URL, dataDir, nil)
	grantFSLease(n, "L-read", lease.ResourceFS)
	params, err := json.Marshal(fsdecl.PullParams{Path: source})
	if err != nil {
		t.Fatal(err)
	}
	resp := n.handleCall(proto.WSMessage{
		CallID: "c-data", DispatchID: "d-data", LeaseID: "L-read", Resource: lease.ResourceFS, Tool: "pull", Params: params,
	})
	if resp.Status != proto.CallFailed || !strings.HasPrefix(resp.Error, proto.BAD_REQUEST+": ") || len(resp.Result) != 0 {
		t.Errorf("status=%s error=%s result=%s", resp.Status, resp.Error, resp.Result)
	}
	if _, err := os.Stat(filepath.Join(dataDir, "leases", "L-read", "out", "d-data", "file")); !os.IsNotExist(err) {
		t.Errorf("denied pull left a snapshot: %v", err)
	}
	if len(fg.artifacts) != 0 {
		t.Errorf("denied pull uploaded %d artifacts", len(fg.artifacts))
	}
}

// fs push 全链路：aru-file 输入引用由 prepareStage 拉取替换为租约目录内
// 绝对路径，适配器把文件原子写入目标路径。改坏输入替换或推送会红。
func TestFSPushWritesUploadedInputToTarget(t *testing.T) {
	fg := newFakeGateway(t)
	content := []byte("pushed-bytes")
	fg.setFile(content, "payload.txt")
	root := t.TempDir()
	target := filepath.Join(root, "placed.txt")
	dataDir := t.TempDir()
	n := newFSNodeForTest(t, true, fg.srv.URL, dataDir, []string{root})
	grantFSLease(n, "L-push", lease.ResourceFS)

	resp := n.handleCall(proto.WSMessage{
		CallID: "c6", DispatchID: "d6", LeaseID: "L-push", Resource: lease.ResourceFS, Tool: "push",
		Params: json.RawMessage(`{"source":"aru-file:f_x","path":"` + target + `"}`),
	})
	if resp.Status != proto.CallSucceeded {
		t.Fatalf("push failed: %s (%s)", resp.Status, resp.Error)
	}
	got, err := os.ReadFile(target)
	if err != nil || string(got) != string(content) {
		t.Fatalf("target bytes err=%v got=%q", err, got)
	}
	var pr fsdecl.PushResult
	if err := json.Unmarshal(resp.Result, &pr); err != nil || pr.Path != target || pr.Size != int64(len(content)) {
		t.Fatalf("push result=%s err=%v", resp.Result, err)
	}
	if !strings.HasPrefix(pr.Version, "sha256:") {
		t.Fatalf("push version=%q", pr.Version)
	}
}

// recordingFS 记录上游实际收到的信封（跨边界断言）。
type recordingFS struct {
	envelopes [][]byte
}

func (r *recordingFS) Invoke(tool string, params []byte) ([]byte, error) {
	return r.InvokeContext(context.Background(), tool, params, nil)
}

func (r *recordingFS) InvokeContext(_ context.Context, _ string, params []byte, _ func() error) ([]byte, error) {
	r.envelopes = append(r.envelopes, append([]byte(nil), params...))
	return []byte(`{"ok":true}`), nil
}

func TestFSRootsSourcesAndNodeEnforcement(t *testing.T) {
	root := t.TempDir()
	other := t.TempDir()
	outside := filepath.Join(other, "outside")
	if err := os.WriteFile(outside, []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name               string
		file, legacy, flag []string
		conflict           string
	}{
		{"none", nil, nil, nil, ""}, {"file", []string{root}, nil, nil, ""}, {"legacy", nil, []string{root}, nil, ""}, {"flag", nil, nil, []string{root}, ""},
		{"all equal", []string{root}, []string{root}, []string{root}, ""},
		{"file legacy equal", []string{root}, []string{root}, nil, ""},
		{"file flag equal", []string{root}, nil, []string{root}, ""},
		{"legacy flag equal", nil, []string{root}, []string{root}, ""},
		{"empty legacy", []string{root}, []string{}, nil, ""},
		{"file legacy", []string{root}, []string{other}, nil, "fs.json conflicts with node.json.fs_roots"},
		{"file flag", []string{root}, nil, []string{other}, "fs.json conflicts with --fs-root"},
		{"legacy flag", nil, []string{root}, []string{other}, "node.json.fs_roots conflicts with --fs-root"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if tc.file != nil {
				data, _ := json.Marshal(map[string]any{"roots": tc.file})
				if err := os.WriteFile(filepath.Join(dir, "fs.json"), data, 0600); err != nil {
					t.Fatal(err)
				}
			}
			cfg := &NodeConfigFile{AllowFS: true, FSRoots: tc.legacy}
			flags := NodeRunFlags{FSRoots: tc.flag, Set: map[string]bool{"fs-root": tc.flag != nil}}
			merged, err := MergeNodeConfig(cfg, flags)
			if err != nil {
				t.Fatal(err)
			}
			n, err := New(Config{GatewayURL: "http://127.0.0.1:1", Token: "t", Device: "mac1", DataDir: dir, AllowFS: true, FSRoots: merged.FSRoots, LegacyFSRoots: merged.LegacyFSRoots})
			if tc.conflict != "" {
				if err == nil || !strings.Contains(err.Error(), tc.conflict) {
					t.Fatalf("err=%v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			grantFSLease(n, "L", lease.ResourceFS)
			params, _ := json.Marshal(map[string]string{"path": outside})
			resp := n.handleCall(proto.WSMessage{CallID: "c", DispatchID: "d", LeaseID: "L", Resource: lease.ResourceFS, Tool: "stat", Params: params})
			if tc.file == nil && tc.legacy == nil && tc.flag == nil {
				if resp.Status != proto.CallSucceeded {
					t.Fatalf("unrestricted: %+v", resp)
				}
			} else if resp.Status != proto.CallFailed || !strings.Contains(resp.Error, "outside allowed roots") {
				t.Fatalf("restricted: %+v", resp)
			}
		})
	}
}

func TestFSInvalidPolicyFailsNodeStartup(t *testing.T) {
	for _, value := range []string{`null`, `{"roots":null}`, `{"roots":[]}`, `{"roots":["relative"]}`, `{"roots":["/ok"],"extra":1}`, `{"roots":["/ok"]} {}`, `{`} {
		t.Run(value, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "fs.json"), []byte(value), 0600); err != nil {
				t.Fatal(err)
			}
			if _, err := New(Config{GatewayURL: "http://127.0.0.1:1", Token: "t", Device: "device", DataDir: dir, AllowFS: true}); err == nil {
				t.Fatal("invalid policy accepted")
			}
		})
	}
}
