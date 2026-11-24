package exec

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"

	execdecl "github.com/zlxlabs/agent-remote-use/adapter/exec/decl"
	"github.com/zlxlabs/agent-remote-use/proto"
)

func invokeCat(t *testing.T, dir, dispatch string, payload []byte) execdecl.Result {
	t.Helper()
	src := filepath.Join(dir, "payload-"+dispatch+".bin")
	if err := os.WriteFile(src, payload, 0o600); err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(execdecl.Internal{
		Params: execdecl.Params{Argv: []string{"cat", src}}, LeaseDir: dir, LeaseID: "L1", DispatchID: dispatch,
	})
	if err != nil {
		t.Fatal(err)
	}
	out, err := New(dir).Invoke("exec", b)
	if err != nil {
		t.Fatal(err, string(out))
	}
	var res execdecl.Result
	if err := json.Unmarshal(out, &res); err != nil {
		t.Fatal(err, string(out))
	}
	return res
}

func TestInvokeRejectsDispatchIDWithPathSeparator(t *testing.T) {
	dir := t.TempDir()
	b, _ := json.Marshal(execdecl.Internal{
		Params: execdecl.Params{Argv: []string{"true"}}, LeaseDir: dir, LeaseID: "L1", DispatchID: "a/b",
	})
	_, err := New(dir).Invoke("exec", b)
	if err == nil || !proto.Is(err, proto.BAD_REQUEST) {
		t.Fatalf("err=%v, want BAD_REQUEST", err)
	}
}

func TestInvokeSmallBinaryClearsInlineAndWritesStdoutFile(t *testing.T) {
	dir := t.TempDir()
	payload := []byte{0xff, 0xfe, 0x00, 0x80, 0x81, 'A'}
	res := invokeCat(t, dir, "d_bin_small", payload)
	if res.StdoutEncoding != "binary" || res.Stdout != "" || strings.Contains(res.Stdout, "\uFFFD") {
		t.Fatalf("inline stdout=%q encoding=%q", res.Stdout, res.StdoutEncoding)
	}
	if res.StdoutOverflow != "" {
		t.Fatalf("overflow=%q, want empty under StreamCap", res.StdoutOverflow)
	}
	got, err := os.ReadFile(res.StdoutFile)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("stdout_file=%q want %q", got, payload)
	}
	if !strings.Contains(res.StdoutFile, filepath.Join("out", "d_bin_small", "stdout_file")) {
		t.Fatalf("stdout_file path not isolated: %s", res.StdoutFile)
	}
}

func TestInvokeOversizeBinaryKeepsCompleteFileAndOverflowTail(t *testing.T) {
	dir := t.TempDir()
	payload := bytes.Repeat([]byte{0xff, 0xfe}, (execdecl.StreamCap/2)+64)
	res := invokeCat(t, dir, "d_bin_big", payload)
	if res.StdoutEncoding != "binary" || res.Stdout != "" || int64(len(payload)) != res.StdoutBytes {
		t.Fatalf("encoding=%q stdout=%q bytes=%d want %d", res.StdoutEncoding, res.Stdout, res.StdoutBytes, len(payload))
	}
	complete, err := os.ReadFile(res.StdoutFile)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(complete, payload) {
		t.Fatalf("stdout_file len=%d want %d", len(complete), len(payload))
	}
	tail, err := os.ReadFile(res.StdoutOverflow)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(tail, payload[execdecl.StreamCap:]) {
		t.Fatalf("overflow len=%d want %d", len(tail), len(payload)-execdecl.StreamCap)
	}
}

func TestInvokeUTF8TruncatesOnRuneBoundaryAndKeepsCompleteFile(t *testing.T) {
	dir := t.TempDir()
	char := []byte("测")
	payload := bytes.Repeat(char, (execdecl.StreamCap+2)/3+16)
	res := invokeCat(t, dir, "d_zh", payload)
	if res.StdoutEncoding != "utf-8" {
		t.Fatalf("encoding=%q", res.StdoutEncoding)
	}
	if !utf8.ValidString(res.Stdout) || strings.Contains(res.Stdout, "\uFFFD") {
		t.Fatalf("inline stdout is not well-formed UTF-8: %q", res.Stdout)
	}
	if len(res.Stdout) > execdecl.StreamCap || len(res.Stdout)%len(char) != 0 {
		t.Fatalf("inline len=%d cap=%d (split rune?)", len(res.Stdout), execdecl.StreamCap)
	}
	complete, err := os.ReadFile(res.StdoutFile)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(complete, payload) {
		t.Fatalf("stdout_file len=%d want %d", len(complete), len(payload))
	}
}

func TestInvokeConcurrentOverflowDoesNotClobberSiblingDispatch(t *testing.T) {
	dir := t.TempDir()
	a := New(dir)
	type pair struct {
		dispatch string
		payload  []byte
		res      execdecl.Result
		err      error
	}
	jobs := []*pair{
		{dispatch: "d_a", payload: append(bytes.Repeat([]byte{'A'}, execdecl.StreamCap), []byte("AAA-TAIL")...)},
		{dispatch: "d_b", payload: append(bytes.Repeat([]byte{'B'}, execdecl.StreamCap), []byte("BBB-TAIL")...)},
	}
	var wg sync.WaitGroup
	for _, job := range jobs {
		wg.Add(1)
		go func(job *pair) {
			defer wg.Done()
			src := filepath.Join(dir, "payload-"+job.dispatch+".bin")
			if err := os.WriteFile(src, job.payload, 0o600); err != nil {
				job.err = err
				return
			}
			b, _ := json.Marshal(execdecl.Internal{
				Params: execdecl.Params{Argv: []string{"cat", src}}, LeaseDir: dir, LeaseID: "L1", DispatchID: job.dispatch,
			})
			out, err := a.Invoke("exec", b)
			job.err = err
			if err == nil {
				job.err = json.Unmarshal(out, &job.res)
			}
		}(job)
	}
	wg.Wait()
	for _, job := range jobs {
		if job.err != nil {
			t.Fatalf("%s: %v", job.dispatch, job.err)
		}
		complete, err := os.ReadFile(job.res.StdoutFile)
		if err != nil {
			t.Fatal(job.dispatch, err)
		}
		if !bytes.Equal(complete, job.payload) {
			t.Fatalf("%s stdout_file mismatch len=%d", job.dispatch, len(complete))
		}
		tail, err := os.ReadFile(job.res.StdoutOverflow)
		if err != nil {
			t.Fatal(job.dispatch, err)
		}
		if !bytes.Equal(tail, job.payload[execdecl.StreamCap:]) {
			t.Fatalf("%s overflow clobbered: %q", job.dispatch, tail)
		}
		if !strings.Contains(job.res.StdoutFile, filepath.Join("out", job.dispatch, "stdout_file")) {
			t.Fatalf("%s path not isolated: %s", job.dispatch, job.res.StdoutFile)
		}
	}
}
