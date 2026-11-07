//go:build !windows

package exec

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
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
			hold, marker := filepath.Join(dir, "h"), filepath.Join(dir, "r")
			if out, err := exec.Command("mkfifo", hold).CombinedOutput(); err != nil {
				t.Fatalf("mkfifo: %v (%s)", err, out)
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
				Params:     execdecl.Params{Argv: []string{"sh", "-c", holdScript, "sh", hold, marker, tc.stream, strconv.Itoa(tc.exit)}},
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
			deadline := time.Now().Add(5 * time.Second)
			for {
				if _, err := os.Stat(marker); err == nil {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("missing marker")
				}
				time.Sleep(5 * time.Millisecond)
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

const holdScript = `hold="$1"; marker="$2"; stream="$3"
printf 'early-out\n'
printf 'early-err\n' >&2
setsid sh -c '
  hold="$1"; marker="$2"; stream="$3"
  if [ "$stream" = stdout ]; then exec 2>/dev/null; fi
  if [ "$stream" = stderr ]; then exec 1>/dev/null; fi
  if [ "$stream" = stderr ]; then printf "gc-err\n" >&2; else printf "gc-out\n"; fi
  if [ "$stream" = both ]; then printf "gc-err\n" >&2; fi
  echo ready > "$marker"
  cat "$hold" >/dev/null
  if [ "$stream" = stderr ]; then printf "late-err\n" >&2; else printf "late-out\n"; fi
  if [ "$stream" = both ]; then printf "late-err\n" >&2; fi
' sh "$hold" "$marker" "$stream" &
n=0
while [ ! -f "$marker" ]; do
  n=$((n+1))
  if [ "$n" -gt 200 ]; then exit 99; fi
  sleep 0.05
done
exit "$4"
`
