// Package exec 实现在设备上执行命令的适配器（设计适配器表 exec 行）：
// 节点直接启动进程，参数数组不走 shell，默认工作目录为租约目录（可被调用方
// cwd 覆盖，须是已存在的绝对路径目录），stdout/stderr 各保留前 1 MiB、
// 超出部分写溢出文件回传，清理是终止进程树。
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
	"unicode/utf8"

	execdecl "github.com/zlxlabs/agent-remote-use/adapter/exec/decl"
	"github.com/zlxlabs/agent-remote-use/proto"
)

type Adapter struct {
	DataDir string

	starterFactory  func() (procStarter, error)
	mu              sync.Mutex
	running         map[string]*runningProc
	leaseLifecycles map[string]*leaseLifecycle
	stdioGrace      time.Duration // 0 用默认 const；测试注入，生产不配置
}

// 租约清理阶段：open 收登记；→cleaning 拒新登记；→done 失败保留待重执行。
const (
	lifecycleOpen = iota
	lifecycleCleaning
	lifecycleDone
)

// leaseLifecycle 是每租约的进程清理所有权记录：登记与认领同锁互斥转换阶段（open 收登记；
// →cleaning 拒新登记；→done 失败保留待重执行），inflight 计数启动窗口内的 run。
type leaseLifecycle struct {
	state    int
	starters []leaseStarter
	inflight int
	done     chan struct{}
	err      error
	changed  chan struct{}
}

// leaseStarter pairs a retained starter with the process record it published.
type leaseStarter struct {
	starter  procStarter
	procPath string
}

const processExitTimeout = 5 * time.Second

type procStarter interface {
	beforeStart(*exec.Cmd) error
	afterStart(*exec.Cmd) error
	terminate(context.Context) error
	release()
	cleanup(context.Context) error
	retainForLease() bool
	signalOf(*os.ProcessState) string
	leaseProcJSON() string
}

// groupKeeper is implemented by the Linux starter: it observes the leader's
// exit without reaping it, so the process group number stays reserved and the
// members that survive the call stay verifiable until the lease ends.
type groupKeeper interface {
	// observeExit blocks until the leader exits and records its status.
	observeExit() error
	// status returns the observed exit code and signal name.
	status() (exitCode int, signal string)
	// settle finalizes the call: an empty group drops the process record and
	// releases the leader, a group with live members keeps both for the
	// lease reclaim.
	settle(procPath string) error
	// closeOut reaps the unreaped leader once the record is gone.
	closeOut() error
}

type runningProc struct {
	leaseID string
	cancel  func(context.Context) error
	done    chan struct{}
}

// stdioGrace 是等待 stdio 复制 goroutine 自然结束（读到 EOF）的宽限期；
// 到期说明有残留进程持有管道写端、EOF 不会到来，此时才关读端强收
// （只丢尾部输出；exit_code 不变，stdio_truncated 由捕获是否读到 EOF 决定）。
const stdioGrace = 2 * time.Second

func New(dataDir string) *Adapter {
	return &Adapter{
		DataDir:         dataDir,
		starterFactory:  func() (procStarter, error) { return newProcStarter() },
		running:         make(map[string]*runningProc),
		leaseLifecycles: make(map[string]*leaseLifecycle),
	}
}

func (a *Adapter) Decl() proto.AdapterDecl { return execdecl.Declaration }

// CancelCall 终止一个在途 exec 调用的进程树（call cancel 推送）。返回是否
// 找到并已请求终止；已结束的调用返回 false（幂等，无副作用）。
func (a *Adapter) CancelCall(dispatchID string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), processExitTimeout)
	defer cancel()
	found, _ := a.cancelCall(ctx, dispatchID)
	return found
}

// CancelCallContext shares the node's reclaim deadline and reports termination failures.
func (a *Adapter) CancelCallContext(ctx context.Context, dispatchID string) error {
	_, err := a.cancelCall(ctx, dispatchID)
	return err
}

func (a *Adapter) cancelCall(ctx context.Context, dispatchID string) (bool, error) {
	a.mu.Lock()
	p, ok := a.running[dispatchID]
	a.mu.Unlock()
	if !ok {
		return false, nil
	}
	return true, p.cancel(ctx)
}

// CleanupSession 终止租约名下进程树并清理保留 Job；并发等同一轮 done 拿同一结果，失败保留重执行。
func (a *Adapter) CleanupSession(leaseID, resource string) error {
	ctx, cancel := context.WithTimeout(context.Background(), processExitTimeout)
	defer cancel()
	return a.CleanupSessionContext(ctx, leaseID, resource)
}

func (a *Adapter) CleanupSessionContext(ctx context.Context, leaseID, _ string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	a.mu.Lock()
	var targets []*runningProc
	for _, p := range a.running {
		if p.leaseID == leaseID {
			targets = append(targets, p)
		}
	}
	rec := a.leaseLifecycles[leaseID]
	var join chan struct{}
	if rec != nil {
		if rec.state == lifecycleCleaning {
			join = rec.done
		} else {
			rec.state, rec.err, rec.done = lifecycleCleaning, nil, make(chan struct{})
		}
	}
	a.mu.Unlock()
	if rec == nil {
		return nil
	}
	if join != nil {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-join:
			a.mu.Lock()
			defer a.mu.Unlock()
			return errors.Join(rec.err, ctx.Err())
		}
	}
	var cleanupErr error
	for _, p := range targets {
		if ctx.Err() != nil {
			break
		}
		cleanupErr = errors.Join(cleanupErr, p.cancel(ctx))
	}
	a.mu.Lock()
	// 一轮只取一批：认领后登记已被拒绝，失败回填留给下一次显式清理。
	processed := false
	for ctx.Err() == nil {
		if (processed || len(rec.starters) == 0) && rec.inflight > 0 {
			changed := rec.changed
			a.mu.Unlock()
			select {
			case <-changed:
			case <-ctx.Done():
			}
			a.mu.Lock()
			continue
		}
		if processed || len(rec.starters) == 0 {
			break
		}
		processed = true
		batch := rec.starters
		rec.starters = nil
		a.mu.Unlock()
		var batchErr error
		for _, s := range batch {
			if ctx.Err() != nil {
				batchErr = errors.Join(batchErr, ctx.Err())
				break
			}
			if err := s.starter.cleanup(ctx); err != nil {
				batchErr = errors.Join(batchErr, err)
				continue
			}
			// The group is empty now: the record must not outlive it.
			if err := removeLeaseProc(s.procPath); err != nil {
				batchErr = errors.Join(batchErr, err)
				continue
			}
			if keeper, ok := s.starter.(groupKeeper); ok {
				batchErr = errors.Join(batchErr, keeper.closeOut())
			}
		}
		cleanupErr = errors.Join(cleanupErr, batchErr)
		a.mu.Lock()
		if batchErr != nil {
			rec.starters = append(batch, rec.starters...) // 失败保留，下一次显式清理重执行
		}
	}
	result := errors.Join(rec.err, cleanupErr, ctx.Err()) // 迟到登记失败也必须上报
	rec.err, rec.state = result, lifecycleDone
	close(rec.done)
	if result == nil {
		delete(a.leaseLifecycles, leaseID)
	}
	a.mu.Unlock()
	return result
}

// beginLeaseRun 在 cmd.Start 前把「已 Start 未登记」记入租约记录，清理认领据此等启动窗口内的 run 落地。
func (a *Adapter) beginLeaseRun(leaseID string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	rec := a.leaseLifecycles[leaseID]
	if rec == nil {
		rec = &leaseLifecycle{changed: make(chan struct{})}
		a.leaseLifecycles[leaseID] = rec
	}
	rec.inflight++
}

func (a *Adapter) endLeaseRun(leaseID string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.leaseLifecycles[leaseID].endStart()
}

func (rec *leaseLifecycle) endStart() {
	rec.inflight--
	close(rec.changed)
	rec.changed = make(chan struct{})
}

func (a *Adapter) Invoke(tool string, params []byte) ([]byte, error) {
	return a.InvokeContext(context.Background(), tool, params)
}

// InvokeContext 接收节点启动闸后的取消，包括进程句柄尚未登记的时段。
func (a *Adapter) InvokeContext(ctx context.Context, tool string, params []byte) ([]byte, error) {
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
	if strings.ContainsAny(p.DispatchID, `/\`) {
		return nil, proto.NewError(proto.BAD_REQUEST, "exec dispatch_id must not contain path separators")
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
	// env 键校验与占位符换真值、cwd 校验都在 run 内做：不经 authorize 的
	// 直接调用同样受限（见 run 注释）。
	return a.run(ctx, &p, timeout)
}

func (a *Adapter) run(parent context.Context, p *execdecl.Internal, timeout time.Duration) ([]byte, error) {
	if err := os.MkdirAll(p.LeaseDir, 0o700); err != nil {
		return nil, proto.NewError(proto.INTERNAL, "lease dir: "+err.Error())
	}
	// env 键校验与占位符换真值：authorize 已拒绝缺失与非法键，这里是执行器
	// 自洽的最后防线（不经 authorize 的直接调用也不把占位符字面传进进程环境）。
	env := make(map[string]string, len(p.Params.Env))
	for k, v := range p.Params.Env {
		if k == "" || strings.ContainsAny(k, "=\x00") {
			return nil, proto.NewError(proto.BAD_REQUEST, "exec env key must be non-empty without = or NUL")
		}
		if name, ok := strings.CutPrefix(v, execdecl.SecretRefPrefix); ok {
			real, ok := p.Params.Secrets[name]
			if !ok {
				return nil, proto.NewError(proto.BAD_REQUEST, "missing secret value for env "+k)
			}
			v = real
		}
		env[k] = v
	}
	// cwd：留空用租约目录；非空必须是已存在的绝对路径目录（#313）。
	dir := p.LeaseDir
	if p.Params.Cwd != "" {
		if !filepath.IsAbs(p.Params.Cwd) {
			return nil, proto.NewError(proto.BAD_REQUEST, "exec cwd must be an absolute path")
		}
		if fi, err := os.Stat(p.Params.Cwd); err != nil || !fi.IsDir() {
			return nil, proto.NewError(proto.BAD_REQUEST, "exec cwd must be an existing directory")
		}
		dir = p.Params.Cwd
	}
	cmd := exec.Command(p.Params.Argv[0], p.Params.Argv[1:]...)
	cmd.Dir = dir
	if len(env) > 0 {
		cmd.Env = mergedEnv(os.Environ(), env)
	}
	if p.Params.Stdin != "" {
		// stdin 路径由 prepare 通用通道写入（aru-file 拉取后的本机绝对路径）。
		f, err := os.Open(p.Params.Stdin)
		if err != nil {
			return nil, proto.NewError(proto.INTERNAL, "exec stdin: "+err.Error())
		}
		defer f.Close()
		cmd.Stdin = f
	}
	starter, err := a.starterFactory()
	if err != nil {
		return nil, err
	}
	defer starter.release()
	if err := starter.beforeStart(cmd); err != nil {
		return nil, err
	}

	outDir := filepath.Join(p.LeaseDir, "out", p.DispatchID)
	stdoutPath := filepath.Join(outDir, "stdout_overflow")
	stderrPath := filepath.Join(outDir, "stderr_overflow")
	stdoutW := newCappedWriter(stdoutPath, execdecl.StreamCap)
	stderrW := newCappedWriter(stderrPath, execdecl.StreamCap)
	stdoutW.completePath = filepath.Join(outDir, "stdout_file")
	stderrW.completePath = filepath.Join(outDir, "stderr_file")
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

	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	var once sync.Once
	terminated := make(chan struct{})
	var terminationErr error
	terminate := func(ctx context.Context) error {
		start := false
		once.Do(func() { start = true })
		if start {
			terminationErr = starter.terminate(ctx)
			close(terminated)
			return terminationErr
		}
		select {
		case <-terminated:
			return terminationErr
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	rp := &runningProc{leaseID: p.LeaseID, cancel: func(ctx context.Context) error {
		cancel()
		return terminate(ctx)
	}, done: make(chan struct{})}

	a.beginLeaseRun(p.LeaseID)
	procPath, err := a.reserveLeaseProc(p.LeaseID, p.DispatchID)
	if err == nil {
		if err = context.Cause(ctx); err == nil {
			if err = cmd.Start(); err != nil {
				err = proto.NewError(proto.INTERNAL, "start process: "+err.Error())
			}
		}
	} else {
		err = proto.NewError(proto.INTERNAL, "reserve process record: "+err.Error())
	}
	// 父进程侧写端即关：若已启动，子进程持自己继承的 fd。
	stdoutChildW.Close()
	stderrChildW.Close()
	if err != nil {
		closeReadEnds()
		removeErr := removeLeaseProc(procPath)
		a.endLeaseRun(p.LeaseID)
		if removeErr != nil {
			return nil, errors.Join(err, removeErr)
		}
		return nil, err
	}
	if err := starter.afterStart(cmd); err != nil {
		closeReadEnds()
		killErr := cmd.Process.Kill()
		if killErr == nil || errors.Is(killErr, os.ErrProcessDone) {
			_ = cmd.Wait()
			killErr = nil
		}
		// 进程树接管失败，仅 leader 的退出已知：保留启动意图。
		a.endLeaseRun(p.LeaseID)
		return nil, errors.Join(err, killErr)
	}
	publishErr := publishLeaseProc(procPath, starter)
	// 在身份发布后登记。认领已开始或发布失败，宁可终止本调用也不交付结果。
	retained := starter.retainForLease()
	a.mu.Lock()
	rec := a.leaseLifecycles[p.LeaseID]
	if publishErr != nil || rec.state != lifecycleOpen {
		a.mu.Unlock()
		closeReadEnds()
		cleanupCtx, stop := context.WithTimeout(context.Background(), processExitTimeout)
		cleanupErr := starter.cleanup(cleanupCtx)
		stop()
		if cleanupErr == nil {
			_ = cmd.Wait()
		}
		a.mu.Lock()
		if cleanupErr != nil {
			rec.err = errors.Join(rec.err, cleanupErr)
			rec.starters = append(rec.starters, leaseStarter{starter: starter, procPath: procPath})
		}
		a.mu.Unlock()
		if cleanupErr == nil {
			// 组已证明为空：记录不得指向已释放的 leader。
			cleanupErr = removeLeaseProc(procPath)
		}
		a.endLeaseRun(p.LeaseID)
		if publishErr != nil {
			return nil, proto.NewError(proto.INTERNAL, "publish process record: "+errors.Join(publishErr, cleanupErr).Error())
		}
		if cleanupErr != nil {
			return nil, proto.NewError(proto.INTERNAL, "exec starter cleanup after lease cleanup started: "+cleanupErr.Error())
		}
		return nil, proto.NewError(proto.LEASE_EXPIRED, "exec call aborted: lease cleanup already started")
	}
	if retained {
		rec.starters = append(rec.starters, leaseStarter{starter: starter, procPath: procPath})
	}
	a.running[p.DispatchID] = rp
	rec.endStart()
	a.mu.Unlock()

	var copiers sync.WaitGroup
	var stdoutCopyErr, stderrCopyErr error
	copiers.Add(2)
	go func() {
		defer copiers.Done()
		_, stdoutCopyErr = io.Copy(stdoutW, stdoutR)
	}()
	go func() {
		defer copiers.Done()
		_, stderrCopyErr = io.Copy(stderrW, stderrR)
	}()

	waitCh := make(chan error, 1)
	keeper, keepsLeader := starter.(groupKeeper)
	go func() {
		if keepsLeader {
			// Observe the leader exit without reaping it: the zombie keeps the
			// process group number reserved until the lease ends.
			waitCh <- keeper.observeExit()
			return
		}
		waitErr := cmd.Wait()
		var err error
		if cmd.ProcessState == nil {
			err = waitErr
		}
		waitCh <- err
	}()

	var waitErr error
	timedOut := false
	canceled := false
	waitDone := false
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case waitErr = <-waitCh:
		waitDone = true
		canceled = ctx.Err() != nil
	case <-timer.C:
		timedOut = true
	case <-ctx.Done():
		canceled = true
	}
	var terminateErr error
	if !waitDone {
		terminationCtx, stop := invocationTerminationContext(ctx)
		terminateErr = terminate(terminationCtx)
		stop()
		select {
		case waitErr = <-waitCh:
			waitDone = true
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
	grace := stdioGrace
	if a.stdioGrace > 0 {
		grace = a.stdioGrace
	}
	graceTimer := time.NewTimer(grace)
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

	if terminateErr != nil {
		return nil, proto.NewError(proto.INTERNAL, "exec process termination: "+terminateErr.Error())
	}
	if !waitDone {
		// 终止后 10 秒仍未等到进程退出：无法给出可信结果，如实失败。
		return nil, proto.NewError(proto.INTERNAL, "exec process did not exit after termination")
	}
	if waitErr != nil {
		return nil, proto.NewError(proto.INTERNAL, "exec process wait/cleanup: "+waitErr.Error())
	}
	if !retained {
		if err := finishLeaseProc(procPath, starter); err != nil {
			return nil, proto.NewError(proto.INTERNAL, "exec process record: "+err.Error())
		}
	}
	if keepsLeader {
		if err := keeper.settle(procPath); err != nil {
			return nil, proto.NewError(proto.INTERNAL, "exec process record: "+err.Error())
		}
	}
	exitCode, signal := 0, ""
	if keepsLeader {
		exitCode, signal = keeper.status()
	} else {
		exitCode = cmd.ProcessState.ExitCode()
		signal = starter.signalOf(cmd.ProcessState)
	}
	res := execdecl.Result{ExitCode: exitCode}
	if signal != "" {
		res.Signal = signal
	}
	res.Stdout = stdoutW.inlineText()
	res.Stderr = stderrW.inlineText()
	res.StdoutBytes = stdoutW.total
	res.StderrBytes = stderrW.total
	res.StdoutEncoding = stdoutW.encoding()
	res.StderrEncoding = stderrW.encoding()
	if stdoutW.overflowed() {
		res.StdoutOverflow = stdoutPath
	}
	if stderrW.overflowed() {
		res.StderrOverflow = stderrPath
	}
	res.StdoutFile = stdoutW.completeFilePath()
	res.StderrFile = stderrW.completeFilePath()
	res.Timeout = timedOut
	res.Canceled = canceled
	// io.Copy 读到 EOF 返回 nil；强关读端则非 nil。不按宽限期是否到期推断。
	res.StdioTruncated = stdoutCopyErr != nil || stderrCopyErr != nil
	b, err := json.Marshal(res)
	if err != nil {
		return nil, err
	}
	return b, nil
}

// Reclaim cancels the upstream context before it calls CancelCallContext. Both
// paths can win termination ownership, so the invocation must use the same
// deadline when reclaim is the cancellation cause.
func invocationTerminationContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if cause, ok := context.Cause(ctx).(interface{ ReclaimContext() context.Context }); ok {
		return context.WithCancel(cause.ReclaimContext())
	}
	return context.WithTimeout(context.Background(), processExitTimeout)
}

// mergedEnv 基于当前进程环境叠加调用方 env：同名键替换为传入值，其余保留。
// 顺序随 map 遍历，子进程语义不受顺序影响（#313）。
func mergedEnv(base []string, overrides map[string]string) []string {
	out := make([]string, 0, len(base)+len(overrides))
	for _, kv := range base {
		k, _, _ := strings.Cut(kv, "=")
		if _, ok := overrides[k]; ok {
			continue
		}
		out = append(out, kv)
	}
	for k, v := range overrides {
		out = append(out, k+"="+v)
	}
	return out
}

// cappedWriter 保留前 cap 字节在内存，超出部分从溢出点开始写 overflow 文件
// （文件内容只是超出部分，与内联前缀拼接得到完整输出）。
// 超 cap 或非 UTF-8 时另把从第 0 字节起的完整原始字节写入 completePath。
type cappedWriter struct {
	cap          int64
	buf          bytes.Buffer
	file         *os.File
	complete     *os.File
	path         string
	completePath string
	total        int64
	err          error
	// didOverflow 在首次溢出时置位；close 后 file 置 nil，溢出事实仍保留。
	didOverflow bool
	utf8OK      bool
	pending     []byte
}

func newCappedWriter(path string, cap int64) *cappedWriter {
	return &cappedWriter{path: path, cap: cap, utf8OK: true}
}

func (w *cappedWriter) noteUTF8(p []byte) {
	if !w.utf8OK {
		return
	}
	data := p
	if len(w.pending) > 0 {
		data = append(append([]byte{}, w.pending...), p...)
		w.pending = nil
	}
	for len(data) > 0 {
		if !utf8.FullRune(data) {
			w.pending = append([]byte(nil), data...)
			return
		}
		r, size := utf8.DecodeRune(data)
		if r == utf8.RuneError && size == 1 {
			w.utf8OK = false
			w.pending = nil
			return
		}
		data = data[size:]
	}
}

func (w *cappedWriter) Write(p []byte) (int, error) {
	w.total += int64(len(p))
	w.noteUTF8(p)
	if w.err != nil {
		return 0, w.err
	}
	if w.file != nil {
		if _, w.err = w.file.Write(p); w.err != nil {
			return len(p), w.err
		}
		if w.complete != nil {
			_, w.err = w.complete.Write(p)
		}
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
	if w.completePath != "" {
		cf, err := os.OpenFile(w.completePath, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
		if err != nil {
			w.err = err
			return len(p), w.err
		}
		w.complete = cf
		if _, w.err = cf.Write(w.buf.Bytes()); w.err != nil {
			return len(p), w.err
		}
		if _, w.err = cf.Write(p[take:]); w.err != nil {
			return len(p), w.err
		}
	}
	_, w.err = f.Write(p[take:])
	return len(p), w.err
}

func (w *cappedWriter) buffered() string { return w.buf.String() }
func (w *cappedWriter) overflowed() bool { return w.didOverflow }

func (w *cappedWriter) validUTF8() bool { return w.utf8OK && len(w.pending) == 0 }

func (w *cappedWriter) encoding() string {
	if w.validUTF8() {
		return "utf-8"
	}
	return "binary"
}

func (w *cappedWriter) inlineText() string {
	if !w.validUTF8() {
		return ""
	}
	b := w.buf.Bytes()
	if !w.didOverflow {
		return string(b)
	}
	for len(b) > 0 && !utf8.Valid(b) {
		b = b[:len(b)-1]
	}
	return string(b)
}

func (w *cappedWriter) completeFilePath() string {
	if w.completePath == "" || (!w.didOverflow && w.validUTF8()) {
		return ""
	}
	return w.completePath
}

func (w *cappedWriter) close() error {
	if !w.validUTF8() && w.complete == nil && w.completePath != "" {
		if err := os.MkdirAll(filepath.Dir(w.completePath), 0o700); err != nil {
			w.err = errors.Join(w.err, err)
		} else if cf, err := os.OpenFile(w.completePath, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600); err != nil {
			w.err = errors.Join(w.err, err)
		} else {
			_, werr := cf.Write(w.buf.Bytes())
			w.err = errors.Join(w.err, werr, cf.Close())
		}
	}
	if w.file != nil {
		w.err = errors.Join(w.err, w.file.Close())
		w.file = nil
	}
	if w.complete != nil {
		w.err = errors.Join(w.err, w.complete.Close())
		w.complete = nil
	}
	return w.err
}
