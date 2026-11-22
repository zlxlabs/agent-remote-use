//go:build ignore

// process_probe 是 #303 PR1 的真机进程探针，只提供四类有界能力：
//
//	resident   P-END 的「旧动作」常驻子进程：写就绪文件后有限期挂起（hold 有硬上限）
//	await      按精确 PID 打开句柄，在硬截止内观察 ready 文件、进程 signaled、
//	           node.lock 字节 0 空闲时刻，并采样该 PID 的 TCP 连接数
//	stop       只对本次精确 PID + 精确映像路径停止进程（不按进程名杀）
//
// 编译方式见 identity_probe.go 顶部注释（同样是 ignore 标签的显式文件构建）。
// 所有轮询都有硬 deadline；超时写结构化 not_obtained 并非零退出；调用错误 fail loud。
package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

type awaitReport struct {
	Phase             string `json:"phase"`
	PID               uint32 `json:"pid"`
	ImagePath         string `json:"image_path"`
	ProcessCreatedAt  string `json:"process_created_at"`
	HandleOpenedAt    string `json:"handle_opened_at"`
	OpenedHandshakeAt string `json:"opened_handshake_at,omitempty"`
	ReadyStatus       string `json:"ready_status"`
	ReadyAt           string `json:"ready_at,omitempty"`
	ReadyReason       string `json:"ready_reason,omitempty"`
	SignalStatus      string `json:"signal_status"`
	ProcessSignaledAt string `json:"process_signaled_at,omitempty"`
	SignalReason      string `json:"signal_reason,omitempty"`
	LockPath          string `json:"lock_path,omitempty"`
	LockStatus        string `json:"lock_status,omitempty"`
	LockAcquiredAt    string `json:"lock_acquired_at,omitempty"`
	LockReason        string `json:"lock_reason,omitempty"`
	SignalBeforeLock  *bool  `json:"signaled_before_lock_acquired,omitempty"`
	TCPStatus         string `json:"tcp_status"`
	TCPTotal          int    `json:"tcp_total"`
	TCPEstablished    int    `json:"tcp_established"`
	TCPSamples        int    `json:"tcp_samples"`
	TCPReason         string `json:"tcp_reason,omitempty"`
	DeadlineMS        uint32 `json:"deadline_ms"`
	PollMS            uint32 `json:"poll_ms"`
	FinalState        string `json:"final_state"`
	ElapsedMS         int64  `json:"elapsed_ms"`
	Error             string `json:"error,omitempty"`
}

var (
	flagMode     = flag.String("mode", "", "resident | await | stop")
	flagPID      = flag.Uint("pid", 0, "await/stop 的目标 PID（精确匹配）")
	flagDeadline = flag.Uint("deadline-ms", 30000, "await 的硬截止毫秒（1000-120000）")
	flagPoll     = flag.Uint("poll-ms", 50, "await 的轮询间隔毫秒（5-100）")
	flagReady    = flag.String("ready-file", "", "await/resident 的就绪文件路径")
	flagOpened   = flag.String("opened-file", "", "await 打开句柄后写的握手文件")
	flagLock     = flag.String("lock-path", "", "await 观察的 node.lock 路径（字节 0）")
	flagOut      = flag.String("out", "", "报告 JSON 输出路径（同时打印到 stdout）")
	flagHoldMS   = flag.Uint("hold-ms", 0, "resident 的挂起毫秒（1-600000）")
	flagMarker   = flag.String("marker", "", "resident 写入就绪文件的标记")
	flagExe      = flag.String("exe", "", "stop 期望的映像全路径（必须精确匹配）")
)

func main() {
	flag.Parse()
	switch *flagMode {
	case "resident":
		runResident()
	case "await":
		runAwait()
	case "stop":
		runStop()
	default:
		emit(map[string]any{"phase": "process_probe", "error": "missing-mode: 必须给 -mode"}, 2)
	}
}

func stamp(t time.Time) string { return t.UTC().Format(time.RFC3339Nano) }

// emit 把报告写盘并打印，然后按 code 退出；结构化错误也走同一通道。
func emit(report any, code int) {
	blob, err := json.Marshal(report)
	if err != nil {
		fmt.Fprintf(os.Stderr, "process_probe: 编码报告失败: %v\n", err)
		os.Exit(3)
	}
	blob = append(blob, '\n')
	os.Stdout.Write(blob)
	if *flagOut != "" {
		if writeErr := os.WriteFile(*flagOut, blob, 0o600); writeErr != nil {
			fmt.Fprintf(os.Stderr, "process_probe: 写 %s 失败: %v\n", *flagOut, writeErr)
			os.Exit(3)
		}
	}
	os.Exit(code)
}

// runResident 是 P-END 的旧动作替身：写就绪文件后有限挂起。
func runResident() {
	hold := *flagHoldMS
	if *flagReady == "" || hold == 0 || hold > 600000 {
		emit(map[string]any{"phase": "resident", "error": "bad-args: 需要 -ready-file，-hold-ms 在 1-600000"}, 2)
	}
	started := time.Now()
	ready := map[string]any{
		"phase": "resident", "pid": windows.GetCurrentProcessId(),
		"marker": *flagMarker, "started_at": stamp(started),
		"image_path": currentImagePath(), "hold_ms": hold,
	}
	blob, err := json.Marshal(ready)
	if err != nil {
		emit(map[string]any{"phase": "resident", "error": fmt.Sprintf("encode-ready: %v", err)}, 3)
	}
	if err := os.WriteFile(*flagReady, blob, 0o600); err != nil {
		emit(map[string]any{"phase": "resident", "error": fmt.Sprintf("write-ready: %v", err)}, 3)
	}
	time.Sleep(time.Duration(hold) * time.Millisecond)
	emit(map[string]any{"phase": "resident", "status": "hold-expired", "pid": windows.GetCurrentProcessId(), "held_ms": time.Since(started).Milliseconds()}, 0)
}

// runAwait 在硬截止内观察目标进程与 node.lock 字节 0，并采样 TCP 连接数。
func runAwait() {
	deadlineMS, pollMS := *flagDeadline, *flagPoll
	if *flagPID == 0 || deadlineMS < 1000 || deadlineMS > 120000 || pollMS < 5 || pollMS > 100 {
		emit(map[string]any{"phase": "await", "error": "bad-args: 需要 -pid，-deadline-ms 1000-120000，-poll-ms 5-100"}, 2)
	}
	rep := awaitReport{Phase: "await", PID: uint32(*flagPID), LockPath: *flagLock, DeadlineMS: uint32(deadlineMS), PollMS: uint32(pollMS), FinalState: "alive"}
	fatal := func(msg string) {
		rep.Error = msg
		emit(rep, 3)
	}
	handle, err := windows.OpenProcess(windows.SYNCHRONIZE|windows.PROCESS_QUERY_LIMITED_INFORMATION, false, rep.PID)
	if err != nil {
		fatal(fmt.Sprintf("handle-open-failed: %v", err))
	}
	defer windows.CloseHandle(handle)
	if rep.ImagePath, err = imagePath(handle); err != nil {
		fatal(fmt.Sprintf("image-path-failed: %v", err))
	}
	if rep.ProcessCreatedAt, err = processCreatedAt(handle); err != nil {
		fatal(fmt.Sprintf("process-times-failed: %v", err))
	}
	openedAt := time.Now()
	rep.HandleOpenedAt = stamp(openedAt)
	if *flagOpened != "" {
		blob, _ := json.Marshal(map[string]any{"pid": rep.PID, "handle_opened_at": rep.HandleOpenedAt, "image_path": rep.ImagePath})
		if err := os.WriteFile(*flagOpened, blob, 0o600); err != nil {
			fatal(fmt.Sprintf("write-opened-handshake: %v", err))
		}
		rep.OpenedHandshakeAt = rep.HandleOpenedAt
	}

	start := openedAt
	deadline := start.Add(time.Duration(deadlineMS) * time.Millisecond)
	var signaledAt, lockAt time.Time
	var lastTCP time.Time
	for time.Now().Before(deadline) {
		event, waitErr := windows.WaitForSingleObject(handle, 0)
		switch {
		case waitErr != nil:
			fatal(fmt.Sprintf("wait-call-failed: %v", waitErr))
		case event == windows.WAIT_OBJECT_0:
			if rep.SignalStatus == "" {
				signaledAt = time.Now()
				rep.SignalStatus, rep.FinalState = "signaled", "signaled"
				rep.ProcessSignaledAt = stamp(signaledAt)
			}
		case event == uint32(windows.WAIT_TIMEOUT):
			// 仍在运行：继续采样，不把 timeout 当结果。
		default:
			fatal(fmt.Sprintf("wait-unexpected-state: %#x", event))
		}
		if rep.ReadyStatus == "" && *flagReady != "" {
			if _, statErr := os.Stat(*flagReady); statErr == nil {
				rep.ReadyStatus, rep.ReadyAt = "observed", stamp(time.Now())
			} else if !os.IsNotExist(statErr) {
				fatal(fmt.Sprintf("ready-stat-failed: %v", statErr))
			}
		}
		if rep.LockStatus == "" && rep.LockPath != "" {
			free, lockErr := probeLock(rep.LockPath)
			if lockErr != nil {
				rep.LockStatus, rep.LockReason = "not_obtained", lockErr.Error()
			} else if free {
				lockAt = time.Now()
				rep.LockStatus, rep.LockAcquiredAt = "free", stamp(lockAt)
			}
		}
		if time.Since(lastTCP) >= 250*time.Millisecond {
			total, established, tcpErr := tcpCount(rep.PID)
			if tcpErr != nil {
				rep.TCPStatus, rep.TCPReason = "not_obtained", tcpErr.Error()
			} else {
				rep.TCPStatus, rep.TCPTotal, rep.TCPEstablished = "observed", total, established
				rep.TCPSamples++
			}
			lastTCP = time.Now()
		}
		if rep.FinalState == "signaled" && (rep.LockPath == "" || rep.LockStatus != "") {
			break
		}
		time.Sleep(time.Duration(pollMS) * time.Millisecond)
	}

	rep.ElapsedMS = time.Since(start).Milliseconds()
	if rep.SignalStatus == "" {
		rep.SignalStatus = "not_obtained"
		rep.SignalReason = "process-alive-at-deadline: 截止前未 signaled"
	}
	if rep.ReadyStatus == "" && *flagReady != "" {
		rep.ReadyStatus, rep.ReadyReason = "not_obtained", "ready-file-missing: 截止前未出现"
	}
	if rep.LockPath != "" && rep.LockStatus == "" {
		rep.LockStatus, rep.LockReason = "not_obtained", "lock-busy-at-deadline: 截止前始终被占用"
	}
	if !signaledAt.IsZero() && !lockAt.IsZero() {
		before := signaledAt.Before(lockAt)
		rep.SignalBeforeLock = &before
	}
	code := 0
	if rep.SignalStatus == "not_obtained" {
		code = 2
	}
	if rep.LockPath != "" && rep.LockStatus == "not_obtained" {
		code = 2
	}
	emit(rep, code)
}

// runStop 只停本次精确 PID，且映像路径必须与 -exe 完全一致（不按名字杀）。
func runStop() {
	if *flagPID == 0 || *flagExe == "" {
		emit(map[string]any{"phase": "stop", "error": "bad-args: 需要 -pid 与 -exe"}, 2)
	}
	handle, err := windows.OpenProcess(windows.PROCESS_TERMINATE|windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(*flagPID))
	if err != nil {
		emit(map[string]any{"phase": "stop", "error": fmt.Sprintf("handle-open-failed: %v", err)}, 3)
	}
	defer windows.CloseHandle(handle)
	image, err := imagePath(handle)
	if err != nil {
		emit(map[string]any{"phase": "stop", "error": fmt.Sprintf("image-path-failed: %v", err)}, 3)
	}
	if !strings.EqualFold(image, *flagExe) {
		emit(map[string]any{"phase": "stop", "error": fmt.Sprintf("image-mismatch: 目标是 %s，不是 -exe 指定的安装", image)}, 3)
	}
	if err := windows.TerminateProcess(handle, 1); err != nil {
		emit(map[string]any{"phase": "stop", "error": fmt.Sprintf("terminate-failed: %v", err)}, 3)
	}
	emit(map[string]any{"phase": "stop", "status": "terminated", "pid": *flagPID, "image_path": image, "stopped_at": stamp(time.Now())}, 0)
}

func currentImagePath() string {
	handle, err := windows.GetCurrentProcess()
	if err != nil {
		return ""
	}
	image, err := imagePath(handle)
	if err != nil {
		return ""
	}
	return image
}

func imagePath(handle windows.Handle) (string, error) {
	buf := make([]uint16, 32768)
	size := uint32(len(buf))
	if err := windows.QueryFullProcessImageName(handle, 0, &buf[0], &size); err != nil {
		return "", err
	}
	return windows.UTF16ToString(buf[:size]), nil
}

func processCreatedAt(handle windows.Handle) (string, error) {
	var created, exited, kernel, user windows.Filetime
	if err := windows.GetProcessTimes(handle, &created, &exited, &kernel, &user); err != nil {
		return "", err
	}
	return stamp(time.Unix(0, created.Nanoseconds())), nil
}

// probeLock 非阻塞试探 node.lock 字节 0：不创建文件，缺文件按 not_obtained 报。
func probeLock(path string) (bool, error) {
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return false, fmt.Errorf("lock-open-failed: %w", err)
	}
	defer f.Close()
	ol := &windows.Overlapped{}
	lockErr := windows.LockFileEx(windows.Handle(f.Fd()),
		windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, ol)
	if lockErr == nil {
		return true, windows.UnlockFileEx(windows.Handle(f.Fd()), 0, 1, 0, ol)
	}
	if errors.Is(lockErr, windows.ERROR_LOCK_VIOLATION) {
		return false, nil
	}
	return false, fmt.Errorf("lock-call-failed: %w", lockErr)
}

const (
	tcpTableOwnerPIDAll = 5
	afInet              = 2
	tcpStateEstablished = 5
)

type mibTCPRowOwnerPID struct {
	State      uint32
	LocalAddr  uint32
	LocalPort  uint32
	RemoteAddr uint32
	RemotePort uint32
	OwningPID  uint32
}

var procGetExtendedTCPTable = windows.NewLazySystemDLL("iphlpapi.dll").NewProc("GetExtendedTcpTable")

// tcpCount 用 iphlpapi 的 GetExtendedTcpTable 统计该 PID 的 IPv4 连接数；
// 权限/API 不可用时返回错误（调用方记 not_obtained），不回读 netstat 文本。
func tcpCount(pid uint32) (total, established int, err error) {
	size := uint32(0)
	call := func(buf *byte) (uintptr, error) {
		r, _, callErr := procGetExtendedTCPTable.Call(uintptr(unsafe.Pointer(buf)), uintptr(unsafe.Pointer(&size)),
			0, afInet, tcpTableOwnerPIDAll, 0)
		return r, callErr
	}
	if r, callErr := call(nil); r != uintptr(windows.ERROR_INSUFFICIENT_BUFFER) {
		return 0, 0, fmt.Errorf("tcp-table-size-failed: rc=%d err=%v", r, callErr)
	}
	buf := make([]byte, size)
	if r, callErr := call(&buf[0]); r != 0 {
		return 0, 0, fmt.Errorf("tcp-table-read-failed: rc=%d err=%v", r, callErr)
	}
	rows := unsafe.Slice((*mibTCPRowOwnerPID)(unsafe.Pointer(&buf[0])), int(size)/int(unsafe.Sizeof(mibTCPRowOwnerPID{})))
	for _, row := range rows {
		if row.OwningPID != pid {
			continue
		}
		total++
		if row.State == tcpStateEstablished {
			established++
		}
	}
	return total, established, nil
}
