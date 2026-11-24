package node

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zlxlabs/agent-remote-use/adapter/exec"
	"github.com/zlxlabs/agent-remote-use/proto"
)

// recordingExec 记录实际收到的执行参数（跨边界断言：上游真正拿到的 argv，
// 不是内部结构体）。
type recordingExec struct {
	adapter *exec.Adapter
	params  []byte
	// invokedDone 防重复 close；handleCall 同步返回时 Invoke 必已发生。
	invokedDone bool
}

func (r *recordingExec) Invoke(tool string, params []byte) ([]byte, error) {
	r.params = append([]byte(nil), params...)
	if !r.invokedDone {
		r.invokedDone = true
	}
	return r.adapter.Invoke(tool, params)
}

func (r *recordingExec) Decl() proto.AdapterDecl { return r.adapter.Decl() }

func newExecNodeForTest(t *testing.T, allow bool, gwURL string, inv Invoker) *Node {
	t.Helper()
	if inv == nil {
		inv = exec.New(t.TempDir())
	}
	n, err := New(Config{
		GatewayURL: gwURL, Token: "t", Device: "mac1",
		DataDir:   t.TempDir(),
		AllowExec: allow,
		Adapters:  map[string]Invoker{"exec": inv},
	})
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func grantExecLease(n *Node, leaseID string, withDesktop bool) {
	resources := []string{"exec"}
	if withDesktop {
		resources = []string{"desktop:agent-desktop", "exec"}
	}
	n.mu.Lock()
	n.leases[leaseID] = &leaseEntry{wire: proto.LeaseWire{ID: leaseID, Device: "mac1", Resources: resources}}
	n.mu.Unlock()
}

// 反例 5 的设备侧一半：节点配置不允许 exec 时调用执行命令被拒绝
// （CAPABILITY_DENIED），上游不启动。改坏 stage_authorize 的 AllowExec 闸会红。
func TestExecDeniedWhenDeviceConfigDisallows(t *testing.T) {
	fg := newFakeGateway(t)
	fg.setFile([]byte("unused"), "app.bin")
	n := newExecNodeForTest(t, false, fg.srv.URL, nil)
	grantExecLease(n, "L1", true)
	resp := n.handleCall(proto.WSMessage{
		CallID: "c1", DispatchID: "d1", LeaseID: "L1", Resource: "exec", Tool: "exec",
		Params: json.RawMessage(`{"argv":["aru-file:f_x"]}`),
	})
	if resp.Status != proto.CallFailed || !strings.HasPrefix(resp.Error, proto.CAPABILITY_DENIED) {
		t.Fatalf("status=%s error=%s", resp.Status, resp.Error)
	}
	if got := fg.fetchCount(); got != 0 {
		t.Fatalf("device capability denial fetched files %d times", got)
	}
}

func TestExecAllowsDesktopCuaOnSameLease(t *testing.T) {
	n := newExecNodeForTest(t, true, "http://127.0.0.1:1", nil)
	n.mu.Lock()
	n.leases["L1"] = &leaseEntry{wire: proto.LeaseWire{ID: "L1", Device: "mac1", Resources: []string{"desktop:cua", "exec"}}}
	n.mu.Unlock()
	resp := n.handleCall(proto.WSMessage{
		CallID: "c_cua_exec", DispatchID: "d_cua_exec", LeaseID: "L1", Resource: "exec", Tool: "exec",
		Params: json.RawMessage(`{"argv":["true"]}`),
	})
	if strings.HasPrefix(resp.Error, proto.UNAUTHORIZED) {
		t.Fatalf("desktop:cua should satisfy exec desktop requirement: %s", resp.Error)
	}
}

// exec 必须持有桌面租约（设计适配器表）：租约只有 exec 资源时拒绝。
// 改坏 stage_authorize 的 desktop 校验会红。
func TestExecRequiresDesktopOnSameLease(t *testing.T) {
	fg := newFakeGateway(t)
	fg.setFile([]byte("unused"), "app.bin")
	n := newExecNodeForTest(t, true, fg.srv.URL, nil)
	grantExecLease(n, "L1", false)
	resp := n.handleCall(proto.WSMessage{
		CallID: "c2", DispatchID: "d2", LeaseID: "L1", Resource: "exec", Tool: "exec",
		Params: json.RawMessage(`{"argv":["aru-file:f_x"]}`),
	})
	if resp.Status != proto.CallFailed || !strings.HasPrefix(resp.Error, proto.UNAUTHORIZED) {
		t.Fatalf("status=%s error=%s", resp.Status, resp.Error)
	}
	if got := fg.fetchCount(); got != 0 {
		t.Fatalf("desktop-lease rejection fetched files %d times", got)
	}
}

// authorize 把 argv 里的 aru-file: 占位符换成租约目录内的绝对路径后，
// 上游适配器拿到的 params 里是绝对路径且含节点注入的租约上下文
// （exec 调用不下发上游则以收到的 params 为准断言）。
// 改坏 prepareExec 的占位符替换或上下文注入会红。
func TestExecAuthorizeSubstitutesFileRefBeforeUpstream(t *testing.T) {
	fg := newFakeGateway(t)
	fg.setFile([]byte("DATA-CONTENT"), "app.bin")
	rec := &recordingExec{adapter: exec.New(t.TempDir())}
	n := newExecNodeForTest(t, true, fg.srv.URL, rec)
	grantExecLease(n, "L1", true)
	resp := n.handleCall(proto.WSMessage{
		CallID: "c3", DispatchID: "d3", LeaseID: "L1", Resource: "exec", Tool: "exec",
		Params: json.RawMessage(`{"argv":["cat","aru-file:f_x"],"lease_id":"forged-lease","dispatch_id":"forged-dispatch","lease_dir":"/tmp/forged"}`),
	})
	if resp.Status == proto.CallFailed {
		t.Fatalf("call failed early: %s", resp.Error)
	}
	if len(rec.params) == 0 {
		t.Fatal("upstream never invoked")
	}
	var p struct {
		Params struct {
			Argv []string `json:"argv"`
		} `json:"params"`
		LeaseDir   string `json:"lease_dir"`
		LeaseID    string `json:"lease_id"`
		DispatchID string `json:"dispatch_id"`
	}
	if err := json.Unmarshal(rec.params, &p); err != nil {
		t.Fatal(err, string(rec.params))
	}
	argv := p.Params.Argv
	if len(argv) != 2 || !strings.HasPrefix(argv[1], p.LeaseDir) || !strings.Contains(argv[1], "app.bin") {
		t.Fatalf("argv file ref not substituted to lease-dir path: %+v", p)
	}
	if p.LeaseID != "L1" || p.DispatchID != "d3" || p.LeaseDir != filepath.Join(n.cfg.DataDir, "leases", "L1") {
		t.Fatalf("trusted context not injected: %+v", p)
	}
}

// call_cancel 分发：CancelCall 被调用（上游收到取消请求）。
// 改坏 node serve 的 WSCallCancel case 或 handleCallCancel 的 inflight 查找会红。
func TestCallCancelDeliveredToExecAdapter(t *testing.T) {
	n := newExecNodeForTest(t, true, "http://127.0.0.1:1", nil)
	grantExecLease(n, "L1", true)
	delivered := make(chan struct{})
	n.mu.Lock()
	n.inflight["d_cx"] = &inflightCall{dispatchID: "d_cx", leaseID: "L1", resource: "exec", started: true, done: make(chan struct{})}
	n.mu.Unlock()
	// 包装 CancelCall：记录送达。
	inv := &cancelSpy{Cancelled: delivered, Adapter: exec.New(t.TempDir())}
	n.mu.Lock()
	n.inv["exec"] = inv
	n.mu.Unlock()
	n.handleCallCancel(proto.WSMessage{CallID: "cx", DispatchID: "d_cx", LeaseID: "L1"})
	select {
	case <-delivered:
	default:
		t.Fatal("CancelCall not invoked for inflight dispatch")
	}
	// 未知 dispatch 幂等忽略，不 panic。
	n.handleCallCancel(proto.WSMessage{DispatchID: "d_missing"})
}

type cancelSpy struct {
	Cancelled chan struct{}
	Adapter   *exec.Adapter
}

func (c *cancelSpy) Invoke(tool string, params []byte) ([]byte, error) {
	return c.Adapter.Invoke(tool, params)
}

func (c *cancelSpy) CancelCall(dispatchID string) bool {
	select {
	case <-c.Cancelled:
	default:
		close(c.Cancelled)
	}
	return true
}

// correctness-exec-lease-dir-overwrite：调用方在 params 里传 lease_dir 不得
// 覆盖工作目录——始终用租约目录（execdecl.Params 不从调用方 JSON 读内部
// 字段）。跨边界断言：进程实际 cwd（pwd 输出）是租约目录。
// 改坏 prepareExec 的租约目录覆盖会红。
func TestExecCallerCannotOverwriteLeaseDir(t *testing.T) {
	n := newExecNodeForTest(t, true, "http://127.0.0.1:1", nil)
	grantExecLease(n, "L1", true)
	resp := n.handleCall(proto.WSMessage{
		CallID: "c_ld", DispatchID: "d_ld", LeaseID: "L1", Resource: "exec", Tool: "exec",
		Params: json.RawMessage(`{"argv":["sh","-c","pwd"],"lease_dir":"/tmp/aru-evil-dir","_lease_dir":"/tmp/aru-evil-dir"}`),
	})
	if resp.Status == proto.CallFailed {
		t.Fatalf("call failed: %s", resp.Error)
	}
	var res struct {
		Stdout string `json:"stdout"`
	}
	if err := json.Unmarshal(resp.Result, &res); err != nil {
		t.Fatal(err, string(resp.Result))
	}
	want := filepath.Join(n.cfg.DataDir, "leases", "L1")
	if got := strings.TrimSpace(res.Stdout); got != want {
		t.Fatalf("exec cwd must stay the lease dir, got %q want %q", got, want)
	}
}

// security-exec-secrets-validate-before-fetch：先校验全部 secret 引用再拉
// 文件——注定被拒的调用不触发下载。argv 里文件引用在前、缺失 secret 在后，
// 拒绝时假网关的下载计数必须为 0。改坏 prepareExec 的校验顺序会红。
func TestExecSecretsValidatedBeforeFetch(t *testing.T) {
	fg := newFakeGateway(t)
	fg.setFile([]byte("DATA"), "app.bin")
	rec := &recordingExec{adapter: exec.New(t.TempDir())}
	n := newExecNodeForTest(t, true, fg.srv.URL, rec)
	grantExecLease(n, "L1", true)
	resp := n.handleCall(proto.WSMessage{
		CallID: "c_sec", DispatchID: "d_sec", LeaseID: "L1", Resource: "exec", Tool: "exec",
		Params: json.RawMessage(`{"argv":["app","aru-file:f_x","aru-secret:token"]}`),
	})
	if resp.Status != proto.CallFailed || !strings.HasPrefix(resp.Error, proto.BAD_REQUEST) {
		t.Fatalf("missing secret value must reject the call, got %s (%s)", resp.Status, resp.Error)
	}
	if got := fg.fetchCount(); got != 0 {
		t.Fatalf("rejected call must not fetch input files, fetches=%d", got)
	}
}
