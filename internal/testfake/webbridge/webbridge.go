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
	// --tab-lifecycle 模拟 kimi-webbridge v2.0.39：/status 声明
	// capabilities.tab_lifecycle，非 close_session 响应带 data.workId
	// （navigate 另带 data.tabId），close_session 带标签页对账数组。
	tabLifecycle := fs.Bool("tab-lifecycle", false, "advertise capabilities.tab_lifecycle and speak the v2.0.39 response shape")
	// --extension-reload 指向内容可变的文件：内容变化即清空按 session 记忆
	// 的 workId/createdTabs，模拟扩展重载清空 chrome.storage.session（#481）。
	extensionReload := fs.String("extension-reload", "", "file whose content change wipes per-session extension state")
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
	extensionMemory := &fakeExtensionMemory{sessions: map[string]*fakeSessionMemory{}, reloadPath: *extensionReload}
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
		status := fmt.Sprintf(`{"extension_connected":%t,"extension_id":"","extension_version":"","port":%s,"running":true,"skills":[],"tab_id_arg":true,"uptime_seconds":1,"version":"v2.0.32"}`, connected, port)
		if *tabLifecycle {
			status = fmt.Sprintf(`{"extension_connected":%t,"extension_id":"","extension_version":"2.0.37","port":%s,"running":true,"skills":[],"tab_id_arg":true,"uptime_seconds":1,"version":"v2.0.39","capabilities":{"tab_lifecycle":1}}`, connected, port)
		}
		_, _ = io.WriteString(w, status)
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
		if *tabLifecycle {
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "data": extensionMemory.response(request.Action, request.Session)})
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

// fakeSessionMemory 是扩展侧按 session 记忆的 workId 与本 session navigate
// 打开的 tabId（kimi-webbridge 用 chrome.storage.session 的
// task_created_tabs:<session> 存储，形状来自上游实测）。
type fakeSessionMemory struct {
	workID      string
	createdTabs []int
}

// fakeExtensionMemory 模拟扩展侧的 chrome.storage.session：--extension-reload
// 文件内容一变即清空全部 session 记忆，模拟扩展重载（#481）。close_session
// 返回真实 v2.0.39 的标签页对账数组；nil createdTabs 必须编码为 [] 而不是
// null，保证对账字段存在语义。
type fakeExtensionMemory struct {
	mu         sync.Mutex
	sessions   map[string]*fakeSessionMemory
	nextWork   int
	nextTab    int
	reloadSeen string
	reloadPath string
}

func (m *fakeExtensionMemory) response(action, session string) map[string]any {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.reloadPath != "" {
		if content, err := os.ReadFile(m.reloadPath); err == nil {
			if seen := strings.TrimSpace(string(content)); seen != m.reloadSeen {
				m.reloadSeen = seen
				m.sessions = map[string]*fakeSessionMemory{}
			}
		}
	}
	mem := m.sessions[session]
	if mem == nil {
		m.nextWork++
		mem = &fakeSessionMemory{workID: fmt.Sprintf("work-%d", m.nextWork)}
		m.sessions[session] = mem
	}
	if action == "close_session" {
		closed := mem.createdTabs
		if closed == nil {
			closed = []int{}
		}
		mem.createdTabs = nil
		return map[string]any{
			"success":         true,
			"closed":          len(closed),
			"closedTabIds":    closed,
			"releasedTabIds":  []int{},
			"handoffTabIds":   []int{},
			"missingTabIds":   []int{},
			"failedTabs":      []any{},
			"remainingTabIds": []int{},
		}
	}
	data := map[string]any{"success": true, "workId": mem.workID}
	if action == "navigate" {
		m.nextTab++
		tabID := 700000 + m.nextTab
		mem.createdTabs = append(mem.createdTabs, tabID)
		data["tabId"] = tabID
	}
	return data
}
