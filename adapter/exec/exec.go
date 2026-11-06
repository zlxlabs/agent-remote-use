// Package exec 实现在设备上执行命令的适配器（设计适配器表 exec 行）：
// 节点直接启动进程，参数数组不走 shell，工作目录为租约目录，stdout/stderr
// 各保留前 1 MiB、超出部分写溢出文件回传，清理是终止进程树。
// 执行代码只有节点用；网关只依赖 adapter/exec/decl 的声明数据。
package exec

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	execdecl "github.com/zlxlabs/agent-remote-use/adapter/exec/decl"
	"github.com/zlxlabs/agent-remote-use/proto"
)

type Adapter struct {
	DataDir string

	starterFactory func() (procStarter, error)
	mu             sync.Mutex
	running        map[string]*runningProc
	leaseStarters  map[string][]procStarter
}

type procStarter interface {
	beforeStart(*exec.Cmd) error
	afterStart(*exec.Cmd) error
	terminate() error
	release()
	cleanup() error
	retainForLease() bool
	signalOf(*os.ProcessState) string
	leaseProcJSON() string
}

type runningProc struct {
	leaseID string
	cancel  context.CancelFunc
	done    chan struct{}
}

// stdioGrace 是等待 stdio 复制 goroutine 自然结束（读到 EOF）的宽限期；
// 到期说明有残留进程持有管道写端、EOF 不会到来，此时才关读端强收
// （只丢尾部输出，不改调用结果状态）。
const stdioGrace = 2 * time.Second

func New(dataDir string) *Adapter {
	return &Adapter{
		DataDir:        dataDir,
		starterFactory: func() (procStarter, error) { return newProcStarter() },
		running:        make(map[string]*runningProc),
		leaseStarters:  make(map[string][]procStarter),
	}
}

func (a *Adapter) Decl() proto.AdapterDecl { return execdecl.Declaration }

// CancelCall 终止一个在途 exec 调用的进程树（call cancel 推送）。返回是否
// 找到并已请求终止；已结束的调用返回 false（幂等，无副作用）。
func (a *Adapter) CancelCall(dispatchID string) bool {
	a.mu.Lock()
	p, ok := a.running[dispatchID]
	a.mu.Unlock()
	if !ok {
		return false
	}
	p.cancel()
	return true
}

// CleanupSession 实现 SessionCleaner：终止该租约名下的进程树并清理保留的 Job。
// 进程已自行结束（或节点重启后内存无记录）时为 no-op——节点重启后的残留
// 由回收序列的 terminateLeaseProcs 按 lease.json 终止（Linux）。
func (a *Adapter) CleanupSession(leaseID, resource string) error {
	a.mu.Lock()
	var targets []*runningProc
	for _, p := range a.running {
		if p.leaseID == leaseID {
			targets = append(targets, p)
		}
	}
	starters := a.leaseStarters[leaseID]
	delete(a.leaseStarters, leaseID)
	a.mu.Unlock()
	for _, p := range targets {
		p.cancel()
	}
	var cleanupErr error
	for _, starter := range starters {
		cleanupErr = errors.Join(cleanupErr, starter.cleanup())
	}
	return cleanupErr
}

func (a *Adapter) Invoke(tool string, params []byte) ([]byte, error) {
	if tool != execdecl.Declaration.Actions[0].Name {
		return nil, proto.NewError(proto.BAD_REQUEST, "unknown exec tool")
	}
	var p execdecl.Internal
	if len(params) > 0 && string(params) != "null" {
		if err := json.Unmarshal(params, &p); err != nil {
			return nil, proto.NewError(proto.BAD_REQUEST, "exec params must be a JSON object: "+err.Error())
		}
	}
	if len(p.Params.Argv) == 0 || p.Params.Argv[0] == "" {
		return nil, proto.NewError(proto.BAD_REQUEST, "exec requires a non-empty argv")
	}
	if p.LeaseDir == "" || p.LeaseID == "" || p.DispatchID == "" {
		return nil, proto.NewError(proto.BAD_REQUEST, "exec requires node-injected lease context")
	}
	timeout := time.Duration(p.Params.TimeoutSeconds) * time.Second
	if p.Params.TimeoutSeconds <= 0 {
		timeout = proto.ExecCallTimeout
	}
	if timeout > proto.MaxCallTimeout {
		return nil, proto.NewError(proto.BAD_REQUEST, "exec timeout exceeds the 30 minute limit")
	}
	// 秘密占位符换真值；占位了但没给真值时 authorize 已拒绝，这里是
	// 执行器自洽的最后防线（不经 authorize 的直接调用也不至于把占位符
	// 字面传进进程 argv）。
	for i, arg := range p.Params.Argv {
		name, ok := strings.CutPrefix(arg, execdecl.SecretRefPrefix)
		if !ok {
			continue
		}
		v, ok := p.Params.Secrets[name]
		if !ok {
			return nil, proto.NewError(proto.BAD_REQUEST, "missing --secret-arg value for "+name)
		}
		p.Params.Argv[i] = v
	}
	return a.run(&p, timeout)
}

func (a *Adapter) run(p *execdecl.Internal, timeout time.Duration) ([]byte, error) {
	if err := os.MkdirAll(p.LeaseDir, 0o700); err != nil {
		return nil, proto.NewError(proto.INTERNAL, "lease dir: "+err.Error())
	}
	cmd := exec.Command(p.Params.Argv[0], p.Params.Argv[1:]...)
	cmd.Dir = p.LeaseDir
	starter, err := a.starterFactory()
	if err != nil {
		return nil, err
	}
	defer starter.release()
	if err := starter.beforeStart(cmd); err != nil {
		return nil, err
	}

	outDir := filepath.Join(p.LeaseDir, "out")
	stdoutPath := filepath.Join(outDir, "stdout_overflow")
	stderrPath := filepath.Join(outDir, "stderr_overflow")
	stdoutW := newCappedWriter(stdoutPath, execdecl.StreamCap)
	stderrW := newCappedWriter(stderrPath, execdecl.StreamCap)
	// 显式管道：子进程拿写端 *os.File（exec 直接传 fd，Wait 不等复制完），
	// 读端由本方 goroutine 复制进 cappedWriter；终止后关读端让复制立刻
	// 结束——残留孙进程（脱离进程组、持有写端）不再卡住调用返回
	// （security-reclaim-quarantine-oversize-stdio）。
	stdoutR, stdoutChildW, err := os.Pipe()
	if err != nil {
		return nil, proto.NewError(proto.INTERNAL, "stdout pipe: "+err.Error())
	}
	stderrR, stderrChildW, err := os.Pipe()
	if err != nil {
		stdoutR.Close()
		stdoutChildW.Close()
		return nil, proto.NewError(proto.INTERNAL, "stderr pipe: "+err.Error())
	}
	// 读端只关一次：正常路径在复制结束后关（否则每次调用漏两个 fd），
	// 强收路径在宽限期到点先关（EOF 永远不来）；两条路径汇合后二次调用
	// 是空操作，不存在重复关或重复关错误被吞。
	var closeReadEndsOnce sync.Once
	closeReadEnds := func() {
		closeReadEndsOnce.Do(func() {
			_ = stdoutR.Close()
			_ = stderrR.Close()
		})
	}
	cmd.Stdout = stdoutChildW
	cmd.Stderr = stderrChildW

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var cancelMu sync.Mutex
	terminate := func() {
		cancelMu.Lock()
		defer cancelMu.Unlock()
		_ = starter.terminate()
		cancel()
	}
	rp := &runningProc{leaseID: p.LeaseID, cancel: terminate, done: make(chan struct{})}

	if err := cmd.Start(); err != nil {
		stdoutChildW.Close()
		stderrChildW.Close()
		closeReadEnds()
		return nil, proto.NewError(proto.INTERNAL, "start process: "+err.Error())
	}
	// 父进程侧写端即关：子进程持自己继承的 fd。
	stdoutChildW.Close()
	stderrChildW.Close()
	var copiers sync.WaitGroup
	copiers.Add(2)
	go func() {
		defer copiers.Done()
		_, _ = io.Copy(stdoutW, stdoutR)
	}()
	go func() {
		defer copiers.Done()
		_, _ = io.Copy(stderrW, stderrR)
	}()
	if err := starter.afterStart(cmd); err != nil {
		terminate()
		closeReadEnds()
		copiers.Wait()
		return nil, err
	}
	if starter.retainForLease() {
		a.mu.Lock()
		a.leaseStarters[p.LeaseID] = append(a.leaseStarters[p.LeaseID], starter)
		a.mu.Unlock()
	}
	a.writeLeaseProc(p.LeaseID, starter)
	// 登记必须在 Start/afterStart 之后：CancelCall 只在登记后才会触发
	// terminate，此时 procStarter 的 PID 已就绪，无跨 goroutine 竞态。
	a.mu.Lock()
	a.running[p.DispatchID] = rp
	a.mu.Unlock()

	waitCh := make(chan error, 1)
	go func() { waitCh <- cmd.Wait() }()

	timedOut := false
	canceled := false
	waitDone := false
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-waitCh:
		waitDone = true
	case <-timer.C:
		timedOut = true
	case <-ctx.Done():
		canceled = true
	}
	if !waitDone {
		terminate()
		select {
		case <-waitCh:
		case <-time.After(10 * time.Second):
			proto.Log(p.DispatchID, p.LeaseID, "-", "exec process tree did not exit after kill")
		}
	}
	// 先等复制 goroutine 读到 EOF 自然结束（宽限期 stdioGrace）：Wait 返回
	// 只代表子进程退出，输出可能还在管道里未读；立即关读端会把尾部输出
	// 静默丢掉（结果错但不报错）。宽限期到点说明有残留进程持有写端、
	// EOF 不会到来，此时才关读端强收：写日志、只丢尾部输出，不改调用
	// 结果状态（残留孙进程场景下调用仍在宽限期内返回）。
	stdioDone := make(chan struct{})
	go func() {
		copiers.Wait()
		close(stdioDone)
	}()
	graceTimer := time.NewTimer(stdioGrace)
	select {
	case <-stdioDone:
		graceTimer.Stop()
	case <-graceTimer.C:
		proto.Log(p.DispatchID, p.LeaseID, "-", "exec stdio copy did not finish within grace; closing read ends")
		closeReadEnds()
		<-stdioDone
	}
	// 正常路径也必须关读端：复制 goroutine 因 EOF 退出后 fd 不会自行关闭。
	closeReadEnds()
	_ = stdoutW.close()
	_ = stderrW.close()
	defer func() {
		a.mu.Lock()
		delete(a.running, p.DispatchID)
		a.mu.Unlock()
		close(rp.done)
	}()

	if cmd.ProcessState == nil {
		// 终止后 10 秒仍未等到进程退出：无法给出可信结果，如实失败。
		return nil, proto.NewError(proto.INTERNAL, "exec process did not exit after termination")
	}
	res := execdecl.Result{ExitCode: cmd.ProcessState.ExitCode()}
	if sig := starter.signalOf(cmd.ProcessState); sig != "" {
		res.Signal = sig
	}
	res.Stdout = stdoutW.buffered()
	res.Stderr = stderrW.buffered()
	res.StdoutBytes = stdoutW.total
	res.StderrBytes = stderrW.total
	if stdoutW.overflowed() {
		res.StdoutOverflow = stdoutPath
	}
	if stderrW.overflowed() {
		res.StderrOverflow = stderrPath
	}
	res.Timeout = timedOut
	res.Canceled = canceled
	b, err := json.Marshal(res)
	if err != nil {
		return nil, err
	}
	return b, nil
}

// writeLeaseProc 落盘进程归属（Linux 写 PID+启动时间，其他平台内容为空时跳过），
// 供节点重启后回收凭 lease.json 终止残留进程。同一租约并发多个 exec 调用时
// 覆盖为最新进程；其余进程由节点在途时的内存清理兜底。
func (a *Adapter) writeLeaseProc(leaseID string, starter procStarter) {
	if a.DataDir == "" {
		return
	}
	content := starter.leaseProcJSON()
	if content == "" {
		return
	}
	dir := filepath.Join(a.DataDir, "leases", leaseID)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return
	}
	_ = os.WriteFile(filepath.Join(dir, "lease.json"), []byte(content), 0o600)
}

// cappedWriter 保留前 cap 字节在内存，超出部分从溢出点开始写文件
// （文件内容只是超出部分，与内联前缀拼接得到完整输出）。
type cappedWriter struct {
	cap   int64
	buf   bytes.Buffer
	file  *os.File
	path  string
	total int64
	err   error
	// didOverflow 在首次溢出时置位；close 后 file 置 nil，溢出事实仍保留。
	didOverflow bool
}

func newCappedWriter(path string, cap int64) *cappedWriter {
	return &cappedWriter{path: path, cap: cap}
}

func (w *cappedWriter) Write(p []byte) (int, error) {
	w.total += int64(len(p))
	if w.err != nil {
		return 0, w.err
	}
	if w.file != nil {
		_, w.err = w.file.Write(p)
		return len(p), w.err
	}
	if int64(w.buf.Len())+int64(len(p)) <= w.cap {
		w.buf.Write(p)
		return len(p), nil
	}
	take := w.cap - int64(w.buf.Len())
	w.buf.Write(p[:take])
	if err := os.MkdirAll(filepath.Dir(w.path), 0o700); err != nil {
		w.err = err
		return len(p), w.err
	}
	f, err := os.OpenFile(w.path, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		w.err = err
		return len(p), w.err
	}
	w.file = f
	w.didOverflow = true
	_, w.err = f.Write(p[take:])
	return len(p), w.err
}

func (w *cappedWriter) buffered() string { return w.buf.String() }
func (w *cappedWriter) overflowed() bool { return w.didOverflow }

func (w *cappedWriter) close() error {
	if w.file == nil {
		return nil
	}
	err := w.file.Close()
	w.file = nil
	return err
}
