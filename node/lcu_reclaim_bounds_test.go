package node

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zlxlabs/agent-remote-use/adapter/lcu"
)

func TestLcuReclaimDeadlineAndExplicitClear(t *testing.T) {
	if os.Getenv("LCU_RECLAIM_HELPER") == "1" {
		data, err := os.ReadFile(os.Getenv("LCU_FIXTURE"))
		if err != nil {
			os.Exit(91)
		}
		var fixture map[string]json.RawMessage
		if json.Unmarshal(data, &fixture) != nil {
			os.Exit(92)
		}
		input, output := json.NewDecoder(os.Stdin), json.NewEncoder(os.Stdout)
		for {
			var req map[string]json.RawMessage
			if input.Decode(&req) != nil {
				os.Exit(0)
			}
			captureLcuEvent(req)
			var method string
			_ = json.Unmarshal(req["method"], &method)
			switch method {
			case "initialize":
				if helperLcuReply(output, fixture["initialize_response"], req["id"]) != nil {
					os.Exit(93)
				}
			case "notifications/initialized":
			case "tools/list":
				if helperLcuReply(output, fixture["tools_list_response"], req["id"]) != nil {
					os.Exit(94)
				}
			case "tools/call":
				var params struct {
					Name string `json:"name"`
				}
				if json.Unmarshal(req["params"], &params) != nil || params.Name != "js" {
					os.Exit(95)
				}
				gate, err := net.Dial("tcp", os.Getenv("LCU_GATE"))
				if err != nil {
					os.Exit(96)
				}
				var b [1]byte
				_, _ = gate.Read(b[:])
				os.Exit(0)
			default:
				os.Exit(97)
			}
		}
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	dir := t.TempDir()
	capture := filepath.Join(dir, "capture")
	fixture, err := filepath.Abs("../adapter/lcu/testdata/macos-lcu-0.15.0/recorded_frames.json")
	if err != nil {
		t.Fatal(err)
	}
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	quote := func(s string) string { return "'" + strings.ReplaceAll(s, "'", "'\\''") + "'" }
	script := fmt.Sprintf("#!/bin/sh\nexport GORACE=\"${GORACE:+$GORACE }atexit_sleep_ms=0\"\nLCU_RECLAIM_HELPER=1 LCU_FIXTURE=%s LCU_CAPTURE=%s LCU_GATE=%s exec %s -test.run=^TestLcuReclaimDeadlineAndExplicitClear$\n", quote(fixture), quote(capture), quote(listener.Addr().String()), quote(binary))
	path := filepath.Join(dir, "worker")
	if err := os.WriteFile(path, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	a, err := lcu.New(lcu.Config{Bin: path, Version: "0.15.0", AppApproval: "session", MaxTimeoutMS: 30000}, lcu.WithGOOS("darwin"), lcu.WithHomeDir("/tmp/u"), lcu.WithVersionCheck(func(string, string) error { return nil }))
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Start(); err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	n := &Node{inv: map[string]Invoker{"desktop:lcu": &lcuInvoker{Adapter: a}}}
	const args = `{"code":"first","timeout_ms":1}`
	result := make(chan error, 1)
	go func() {
		_, err := a.InvokeCall(lcu.CallInfo{LeaseID: "lease", DispatchID: "dispatch", LeaseDir: dir}, "js", []byte(args))
		result <- err
	}()
	gate, err := listener.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer gate.Close()
	select {
	case err := <-result:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("js: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("js timeout did not return")
	}
	frames := readLcuCapture(t, capture)
	var jsCount int
	for _, frame := range frames {
		var p struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if json.Unmarshal(frame["params"], &p) == nil && p.Name == "js" {
			jsCount++
			if string(p.Arguments) != args {
				t.Fatalf("actual js arguments: %s", p.Arguments)
			}
		}
	}
	if jsCount != 1 {
		t.Fatalf("captured js calls: %d", jsCount)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 800*time.Millisecond)
	defer cancel()
	if err := n.cleanupResourceUntil(ctx, "lease", "desktop:lcu"); err == nil {
		t.Fatal("reclaim must quarantine without clean evidence")
	}
	if err := gate.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatal(err)
	}
	var b [1]byte
	if _, err := gate.Read(b[:]); !errors.Is(err, io.EOF) {
		t.Fatalf("worker still running after bounded reclaim: %v", err)
	}
	ctx2, cancel2 := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel2()
	if err := n.cleanupResourceUntil(ctx2, "lease", "desktop:lcu"); err == nil {
		t.Fatal("automatic revalidation accepted missing cleanup evidence")
	}
	if err := n.clearResource(ctx2, "lease", "desktop:lcu"); err != nil {
		t.Fatalf("explicit clear: %v", err)
	}
	frames = readLcuCapture(t, capture)
	for _, frame := range frames {
		var p struct {
			Name string `json:"name"`
		}
		if json.Unmarshal(frame["params"], &p) == nil && p.Name != "" && p.Name != "js" {
			t.Fatalf("unexpected protocol request after worker loss: %s", p.Name)
		}
	}
}
