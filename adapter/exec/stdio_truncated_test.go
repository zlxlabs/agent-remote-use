//go:build !windows

package exec

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	execdecl "github.com/zlxlabs/agent-remote-use/adapter/exec/decl"
)

// 改坏 exec.go 的 StdioTruncated 赋值会红：fifo 释放则 EOF 且完整；持管到强收则 true，exit_code 不变。
func TestStdioTruncatedFollowsCaptureEOF(t *testing.T) {
	for _, tc := range []struct {
		stream    string
		release   bool
		exit      int
		wantTrunc bool
	}{
		{"both", true, 0, false},
		{"stdout", false, 11, true},
		{"stderr", false, 12, true},
	} {
		t.Run(tc.stream, func(t *testing.T) {
			dir := t.TempDir()
			hold, gcReady, leaderDone := filepath.Join(dir, "h"), filepath.Join(dir, "r"), filepath.Join(dir, "l")
			for _, p := range []string{hold, gcReady, leaderDone} {
				if out, err := exec.Command("mkfifo", p).CombinedOutput(); err != nil {
					t.Fatalf("mkfifo %s: %v (%s)", p, err, out)
				}
			}
			t.Cleanup(func() {
				if f, err := os.OpenFile(hold, os.O_WRONLY|syscall.O_NONBLOCK, 0); err == nil {
					f.Close()
				}
			})
			a := New(dir)
			if !tc.release {
				a.stdioGrace = 200 * time.Millisecond
			}
			params, _ := json.Marshal(execdecl.Internal{
				Params:     execdecl.Params{Argv: []string{"sh", "-c", holdScript, "sh", hold, gcReady, leaderDone, tc.stream, strconv.Itoa(tc.exit)}},
				LeaseDir:   dir,
				LeaseID:    "Lstdio",
				DispatchID: "d_" + tc.stream,
			})
			done := make(chan struct {
				out []byte
				err error
			}, 1)
			go func() {
				out, err := a.Invoke("exec", params)
				done <- struct {
					out []byte
					err error
				}{out, err}
			}()
			readyCh := make(chan string, 1)
			readerDone := make(chan struct{})
			var canceled atomic.Bool
			go func() {
				defer close(readerDone)
				if canceled.Load() {
					readyCh <- ""
					return
				}
				f, err := os.OpenFile(leaderDone, os.O_RDONLY, 0)
				if err != nil {
					readyCh <- ""
					return
				}
				var buf [32]byte
				var raw strings.Builder
				for {
					n, rerr := f.Read(buf[:])
					if n > 0 {
						raw.Write(buf[:n])
					}
					if rerr != nil {
						break
					}
				}
				_ = f.Close()
				readyCh <- strings.TrimSpace(raw.String())
			}()
			t.Cleanup(func() {
				canceled.Store(true)
				select {
				case <-readerDone:
					return
				default:
				}
				deadline := time.NewTimer(2 * time.Second)
				defer deadline.Stop()
				ticker := time.NewTicker(5 * time.Millisecond)
				defer ticker.Stop()
				for {
					if f, err := os.OpenFile(leaderDone, os.O_WRONLY|syscall.O_NONBLOCK, 0); err == nil {
						_ = f.Close()
					}
					select {
					case <-readerDone:
						return
					case <-deadline.C:
						return
					case <-ticker.C:
					}
				}
			})
			select {
			case msg := <-readyCh:
				if msg != "exiting" {
					t.Fatalf("unexpected leader handshake: %q", msg)
				}
			case got := <-done:
				t.Fatalf("invoke returned before leader handshake: err=%v out=%s", got.err, got.out)
			case <-time.After(5 * time.Second):
				t.Fatal("missing leader exit handshake")
			}
			if tc.release {
				f, err := os.OpenFile(hold, os.O_WRONLY, 0)
				if err != nil {
					t.Fatal(err)
				}
				f.Close()
			}
			var got struct {
				out []byte
				err error
			}
			select {
			case got = <-done:
			case <-time.After(10 * time.Second):
				t.Fatal("invoke did not return")
			}
			if got.err != nil {
				t.Fatal(got.err, string(got.out))
			}
			var res execdecl.Result
			if err := json.Unmarshal(got.out, &res); err != nil {
				t.Fatal(err, string(got.out))
			}
			if res.ExitCode != tc.exit || res.StdioTruncated != tc.wantTrunc {
				t.Fatalf("exit=%d trunc=%v want %d %v json=%s", res.ExitCode, res.StdioTruncated, tc.exit, tc.wantTrunc, got.out)
			}
			if tc.stream != "stderr" && !strings.Contains(res.Stdout, "gc-out") {
				t.Fatalf("stdout=%q", res.Stdout)
			}
			if tc.stream != "stdout" && !strings.Contains(res.Stderr, "gc-err") {
				t.Fatalf("stderr=%q", res.Stderr)
			}
			late := strings.Contains(res.Stdout, "late-out") || strings.Contains(res.Stderr, "late-err")
			if late == tc.wantTrunc {
				t.Fatalf("late=%v trunc=%v stdout=%q stderr=%q", late, tc.wantTrunc, res.Stdout, res.Stderr)
			}
		})
	}
}

const holdScript = `hold="$1"; gcReady="$2"; leaderDone="$3"; stream="$4"; code="$5"
printf 'early-out\n'
printf 'early-err\n' >&2
setsid sh -c '
  hold="$1"; gcReady="$2"; stream="$3"
  if [ "$stream" = stdout ]; then exec 2>/dev/null; fi
  if [ "$stream" = stderr ]; then exec 1>/dev/null; fi
  if [ "$stream" = stderr ]; then printf "gc-err\n" >&2; else printf "gc-out\n"; fi
  if [ "$stream" = both ]; then printf "gc-err\n" >&2; fi
  printf "ready\n" > "$gcReady"
  cat "$hold" >/dev/null
  if [ "$stream" = stderr ]; then printf "late-err\n" >&2; else printf "late-out\n"; fi
  if [ "$stream" = both ]; then printf "late-err\n" >&2; fi
' sh "$hold" "$gcReady" "$stream" &
read -r _ < "$gcReady"
exec 3>"$leaderDone"
printf 'exiting\n' >&3
exec 3>&-
exit "$code"
`
