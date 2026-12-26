package lcu

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestManualClearRetriesFullWorkerCleanup(t *testing.T) {
	if os.Getenv("LCU_CLEAR_HELPER") == "1" {
		data, err := os.ReadFile(os.Getenv("LCU_FIXTURE"))
		if err != nil {
			os.Exit(91)
		}
		var fixture map[string]json.RawMessage
		if json.Unmarshal(data, &fixture) != nil {
			os.Exit(92)
		}
		capture, err := os.OpenFile(os.Getenv("LCU_CAPTURE"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
		if err != nil {
			os.Exit(93)
		}
		input, output := json.NewDecoder(os.Stdin), json.NewEncoder(os.Stdout)
		for {
			var raw json.RawMessage
			if input.Decode(&raw) != nil {
				os.Exit(0)
			}
			if _, err := capture.Write(append(raw, '\n')); err != nil {
				os.Exit(94)
			}
			var req map[string]json.RawMessage
			if json.Unmarshal(raw, &req) != nil {
				os.Exit(95)
			}
			var method string
			_ = json.Unmarshal(req["method"], &method)
			switch method {
			case "initialize":
				if helperReply(output, fixture["initialize_response"], req["id"]) != nil {
					os.Exit(96)
				}
			case "notifications/initialized":
			case "tools/list":
				if helperReply(output, fixture["tools_list_response"], req["id"]) != nil {
					os.Exit(97)
				}
			case "tools/call":
				var p struct {
					Name string `json:"name"`
				}
				if json.Unmarshal(req["params"], &p) != nil {
					os.Exit(98)
				}
				key := map[string]string{"js": "js_image_response_shape", "turn_ended": "turn_ended_response", "js_reset": "js_reset_response"}[p.Name]
				if key == "" {
					os.Exit(99)
				}
				if p.Name == "js" {
					var elicitation map[string]json.RawMessage
					if json.Unmarshal(fixture["elicitation_native_app_request"], &elicitation) != nil || output.Encode(elicitation) != nil {
						os.Exit(100)
					}
					var approval json.RawMessage
					if input.Decode(&approval) != nil {
						os.Exit(101)
					}
				}
				mode, err := os.ReadFile(os.Getenv("LCU_MODE"))
				if err != nil {
					os.Exit(102)
				}
				if string(mode) == p.Name {
					if output.Encode(map[string]any{"jsonrpc": "2.0", "id": req["id"], "result": map[string]any{"content": []any{}, "isError": true}}) != nil {
						os.Exit(103)
					}
				} else if helperReply(output, fixture[key], req["id"]) != nil {
					os.Exit(104)
				}
			default:
				os.Exit(105)
			}
		}
	}
	for _, tool := range []string{"turn_ended", "js_reset"} {
		for _, remainsBroken := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/still_failing=%t", tool, remainsBroken), func(t *testing.T) {
				a, _ := newTestAdapter(t, "session")
				dir := t.TempDir()
				capture := filepath.Join(dir, "capture")
				mode := filepath.Join(dir, "mode")
				if err := os.WriteFile(mode, []byte(tool), 0600); err != nil {
					t.Fatal(err)
				}
				fixture, err := filepath.Abs("testdata/macos-lcu-0.15.0/recorded_frames.json")
				if err != nil {
					t.Fatal(err)
				}
				executable, err := os.Executable()
				if err != nil {
					t.Fatal(err)
				}
				script := fmt.Sprintf("#!/bin/sh\nexport GORACE=\"${GORACE:+$GORACE }atexit_sleep_ms=0\"\nLCU_CLEAR_HELPER=1 LCU_FIXTURE=%s LCU_CAPTURE=%s LCU_MODE=%s exec %s -test.run=^TestManualClearRetriesFullWorkerCleanup$\n", shellQuote(fixture), shellQuote(capture), shellQuote(mode), shellQuote(executable))
				bin := filepath.Join(dir, "worker")
				if err := os.WriteFile(bin, []byte(script), 0700); err != nil {
					t.Fatal(err)
				}
				a.cfg.Bin = bin
				info := CallInfo{LeaseID: "lease", DispatchID: "dispatch", LeaseDir: dir}
				t.Cleanup(func() { forceStopFakeSession(a, info.LeaseID) })
				if _, err := a.InvokeCall(info, "js", []byte(`{"code":"touch"}`)); err != nil {
					t.Fatal(err)
				}
				if err := a.CleanupSession(info.LeaseID, resourceName); err == nil {
					t.Fatal("first cleanup accepted protocol error")
				}
				a.mu.Lock()
				s := a.sessions[info.LeaseID]
				a.mu.Unlock()
				select {
				case <-s.worker.wait:
					t.Fatal("worker exited after protocol error")
				default:
				}
				if !remainsBroken {
					if err := os.WriteFile(mode, []byte("ok"), 0600); err != nil {
						t.Fatal(err)
					}
				}
				err = a.ClearSession(info.LeaseID, resourceName)
				if remainsBroken && err == nil {
					t.Fatal("clear accepted continued protocol error")
				}
				if !remainsBroken && err != nil {
					t.Fatalf("clear after worker recovered: %v", err)
				}
				var names []string
				for _, frame := range readCapturedFrames(t, capture) {
					var method string
					_ = json.Unmarshal(frame["method"], &method)
					if method != "tools/call" {
						continue
					}
					var p struct {
						Name string `json:"name"`
					}
					if err := json.Unmarshal(frame["params"], &p); err != nil {
						t.Fatal(err)
					}
					names = append(names, p.Name)
				}
				want := []string{"js", "turn_ended", "turn_ended"}
				if tool == "js_reset" {
					want = []string{"js", "turn_ended", "js_reset", "js_reset"}
				}
				if !remainsBroken && tool == "turn_ended" {
					want = append(want, "js_reset")
				}
				if !reflect.DeepEqual(names, want) {
					t.Fatalf("worker requests=%v want=%v", names, want)
				}
				a.mu.Lock()
				_, exists := a.sessions[info.LeaseID]
				a.mu.Unlock()
				if exists != remainsBroken {
					t.Fatalf("session retained=%t, want %t", exists, remainsBroken)
				}
				if remainsBroken {
					forceStopFakeSession(a, info.LeaseID)
				}
			})
		}
	}
}

func TestManualClearSessionWithoutWorker(t *testing.T) {
	a, _ := newTestAdapter(t, "session")
	a.cfg.Bin = filepath.Join(t.TempDir(), "missing-worker")
	if _, err := a.InvokeCall(CallInfo{LeaseID: "lease"}, "instructions", nil); err == nil {
		t.Fatal("worker startup unexpectedly succeeded")
	}
	a.mu.Lock()
	session := a.sessions["lease"]
	a.mu.Unlock()
	if session == nil || session.worker != nil {
		t.Fatal("startup failure did not retain a session without worker")
	}
	if err := a.ClearSession("lease", resourceName); err != nil {
		t.Fatalf("clear without worker: %v", err)
	}
	a.mu.Lock()
	_, ok := a.sessions["lease"]
	a.mu.Unlock()
	if ok {
		t.Fatal("session without worker remains")
	}
}
