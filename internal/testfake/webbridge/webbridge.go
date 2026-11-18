// Package webbridge 是测试用假 WebBridge 守护进程：形状来自 testdata 录制，
// 由消费方测试二进制的 TestMain 在 ARU_TEST_FAKE=webbridge 时调用 Main。
package webbridge

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
)

// Main 跑假 WebBridge HTTP 服务直到进程退出。argv 允许带测试二进制包装前缀
// （-test.run=^$ --）。
func Main() {
	args := unwrapHelperArgs(os.Args[1:])
	fs := flag.NewFlagSet("fake-webbridge", flag.ExitOnError)
	// --addr 与真实上游 CLI 对齐（docs/deploy.md：run --addr 127.0.0.1:{port}），
	// 仅声明接受；监听端口仍由节点的 ARU_WEBBRIDGE_PORT 决定。
	_ = fs.String("addr", "", "loopback bind address; listening port comes from ARU_WEBBRIDGE_PORT")
	capture := fs.String("capture", "", "append received /command bodies here")
	extensionState := fs.String("extension-state", "", "file containing the current extension connection state")
	failAction := fs.String("fail-action", "", "action returning an ok:false response")
	screenshotPath := fs.String("screenshot-path", "", "path returned by successful screenshot action")
	if err := fs.Parse(args); err != nil {
		log.Fatal(err)
	}
	if *capture == "" {
		log.Fatal("--capture is required")
	}
	port := os.Getenv("ARU_WEBBRIDGE_PORT")
	if port == "" {
		log.Fatal("ARU_WEBBRIDGE_PORT is required")
	}
	if err := os.MkdirAll(filepath.Dir(*capture), 0o700); err != nil {
		log.Fatal(err)
	}
	metadata, err := json.Marshal(map[string]string{
		"home":    os.Getenv("HOME"),
		"profile": os.Getenv("ARU_WEBBRIDGE_PROFILE"),
		"port":    port,
		"pid":     strconv.Itoa(os.Getpid()),
	})
	if err != nil {
		log.Fatal(err)
	}
	if err := os.WriteFile(*capture+".env", metadata, 0o600); err != nil {
		log.Fatal(err)
	}
	var mu sync.Mutex
	mux := http.NewServeMux()
	mux.HandleFunc("GET /status", func(w http.ResponseWriter, _ *http.Request) {
		connected := true
		if *extensionState != "" {
			state, err := os.ReadFile(*extensionState)
			if err != nil {
				http.Error(w, "read extension state", http.StatusInternalServerError)
				return
			}
			connected, err = strconv.ParseBool(strings.TrimSpace(string(state)))
			if err != nil {
				http.Error(w, "invalid extension state", http.StatusInternalServerError)
				return
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"extension_connected":%t,"extension_id":"","extension_version":"","port":%s,"running":true,"skills":[],"tab_id_arg":true,"uptime_seconds":1,"version":"v2.0.32"}`, connected, port)
	})
	mux.HandleFunc("POST /command", func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, "read body", http.StatusBadRequest)
			return
		}
		defer r.Body.Close()
		var request struct {
			Action  string                     `json:"action"`
			Args    map[string]json.RawMessage `json:"args"`
			Session string                     `json:"session"`
		}
		decoder := json.NewDecoder(bytes.NewReader(body))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&request); err != nil || request.Action == "" || request.Args == nil || request.Session == "" {
			http.Error(w, "invalid WebBridge command", http.StatusBadRequest)
			return
		}
		var trailing any
		if decoder.Decode(&trailing) != io.EOF {
			http.Error(w, "trailing WebBridge command data", http.StatusBadRequest)
			return
		}
		mu.Lock()
		f, err := os.OpenFile(*capture, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if err == nil {
			_, err = f.Write(append(body, '\n'))
			closeErr := f.Close()
			if err == nil {
				err = closeErr
			}
		}
		mu.Unlock()
		if err != nil {
			http.Error(w, "capture request", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if request.Action == "upload" {
			var selector string
			var files []string
			selectorOK := json.Unmarshal(request.Args["selector"], &selector) == nil && selector != ""
			filesOK := json.Unmarshal(request.Args["files"], &files) == nil
			if !selectorOK || !filesOK {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"ok": false,
					"error": map[string]string{
						"code":    "extension_error",
						"message": "upload: give attachments (attachment_ids from the <context> block) or files (absolute local paths)",
					},
				})
				return
			}
		}
		if os.Getenv("ARU_TEST_WEBBRIDGE_REJECT_CLOSE") == "1" && request.Action == "close_session" {
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": map[string]string{"code": "FAKE_CLOSE_FAILURE", "message": "close_session rejected by fake daemon"}})
			return
		}
		if request.Action == *failAction || request.Action == os.Getenv("ARU_TEST_WEBBRIDGE_FAIL_ACTION") {
			message := os.Getenv("ARU_TEST_WEBBRIDGE_ERROR_MESSAGE")
			if message == "" {
				message = strings.Repeat("x", 512)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": map[string]string{"code": "FAKE_UPSTREAM_FAILURE", "message": message}})
			return
		}
		if request.Action == os.Getenv("ARU_TEST_WEBBRIDGE_MISSING_OK_ACTION") {
			_, _ = io.WriteString(w, `{"data":{"success":true}}`)
			return
		}
		var data any = map[string]bool{"success": true}
		if request.Action == "screenshot" && *screenshotPath != "" {
			if err := os.WriteFile(*screenshotPath, []byte("fake-png"), 0o600); err != nil {
				http.Error(w, "write screenshot", http.StatusInternalServerError)
				return
			}
			data = map[string]any{"format": "png", "path": *screenshotPath, "sizeBytes": 8, "mimeType": "image/png"}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "data": data})
	})
	if err := http.ListenAndServe("127.0.0.1:"+port, mux); err != nil {
		log.Fatal(err)
	}
}

func unwrapHelperArgs(args []string) []string {
	for i, a := range args {
		if a == "--" && (i == 0 || strings.HasPrefix(args[0], "-test.")) {
			return args[i+1:]
		}
	}
	return args
}
