package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/zlxlabs/agent-remote-use/proto"
)

func TestWebBridgeE2EProfileRoutingAndUpload(t *testing.T) {
	fake := filepath.Join(t.TempDir(), "fake-webbridge")
	if out, err := exec.Command("go", "build", "-o", fake, "../../testdata/fake_webbridge").CombinedOutput(); err != nil {
		t.Fatalf("build fake WebBridge: %v\n%s", err, out)
	}
	contents := map[string][]byte{
		"f_work":     []byte("work-profile-upload-content"),
		"f_personal": []byte("personal-profile-upload-content"),
	}
	var filesMu sync.Mutex
	gotFilePaths := make(chan string, len(contents))
	connections := make(chan *websocket.Conn, 1)
	stopGateway := make(chan struct{})
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/node/ws", func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		_, raw, err := conn.Read(r.Context())
		if err != nil {
			return
		}
		var hello proto.WSMessage
		if err := json.Unmarshal(raw, &hello); err != nil || hello.Type != "hello" {
			return
		}
		reply, err := json.Marshal(proto.WSMessage{Type: "hello_ok", ProtocolVersion: proto.ProtocolVersion})
		if err != nil || conn.Write(r.Context(), websocket.MessageText, reply) != nil {
			return
		}
		connections <- conn
		<-stopGateway
		_ = conn.Close(websocket.StatusNormalClosure, "test complete")
	})
	mux.HandleFunc("GET /v1/node/files/{id}", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer node-token" {
			http.Error(w, "authorization", http.StatusUnauthorized)
			return
		}
		id := r.PathValue("id")
		filesMu.Lock()
		body, ok := contents[id]
		filesMu.Unlock()
		if !ok {
			http.NotFound(w, r)
			return
		}
		gotFilePaths <- r.URL.Path
		name := url.QueryEscape("upload.bin")
		sum := sha256.Sum256(body)
		w.Header().Set("X-ARU-File-Name", name)
		w.Header().Set("X-ARU-SHA256", hex.EncodeToString(sum[:]))
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		_, _ = w.Write(body)
	})
	server := httptest.NewServer(mux)
	t.Cleanup(func() {
		close(stopGateway)
		server.Close()
	})

	nodeDir := t.TempDir()
	workCapture := filepath.Join(t.TempDir(), "work.jsonl")
	personalCapture := filepath.Join(t.TempDir(), "personal.jsonl")
	config, err := json.Marshal(struct {
		Profiles []map[string]any `json:"profiles"`
	}{Profiles: []map[string]any{
		{"name": "work", "port": 0, "command": fake, "args": []string{"--capture", workCapture}},
		{"name": "personal", "port": 0, "command": fake, "args": []string{"--capture", personalCapture}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(nodeDir, "webbridge.json"), config, 0o600); err != nil {
		t.Fatal(err)
	}
	nd := exec.Command(aruBin, "node", "run", "--gateway", server.URL, "--token", "node-token",
		"--device", "mac1", "--data-dir", nodeDir)
	startAndWait(t, nd, "connected boot_id=")
	var conn *websocket.Conn
	select {
	case conn = <-connections:
	case <-time.After(5 * time.Second):
		t.Fatal("node never connected to the fake gateway")
	}

	page, err := os.ReadFile(filepath.Join("..", "..", "testdata", "webbridge-upload.html"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(page), "crypto.subtle.digest('SHA-256'") || !strings.Contains(string(page), "file.size") {
		t.Fatal("project upload page must display the received size and SHA-256")
	}

	for _, profile := range []struct {
		name    string
		leaseID string
		fileID  string
		capture string
		content []byte
	}{
		{name: "work", leaseID: "lease-work", fileID: "f_work", capture: workCapture, content: contents["f_work"]},
		{name: "personal", leaseID: "lease-personal", fileID: "f_personal", capture: personalCapture, content: contents["f_personal"]},
	} {
		lease := &proto.LeaseWire{ID: profile.leaseID, Device: "mac1", Resources: []string{"browser:" + profile.name}}
		writeGatewayMessage(t, conn, proto.WSMessage{Type: "lease_update", Op: "grant", Lease: lease})
		writeGatewayMessage(t, conn, proto.WSMessage{
			Type: "call", CallID: "call_" + profile.name, DispatchID: "dispatch_" + profile.name,
			LeaseID: profile.leaseID, Resource: "browser:" + profile.name,
			Tool: "upload", Params: json.RawMessage(`{"files":"aru-file:` + profile.fileID + `"}`),
		})
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		_, raw, err := conn.Read(ctx)
		cancel()
		if err != nil {
			t.Fatalf("profile=%s node call result: %v", profile.name, err)
		}
		var result proto.WSMessage
		if err := json.Unmarshal(raw, &result); err != nil {
			t.Fatal(err)
		}
		if result.CallID != "call_"+profile.name || result.Status != proto.CallSucceeded {
			t.Fatalf("profile=%s result=%s", profile.name, raw)
		}

		var received struct {
			Command string `json:"command"`
			Session string `json:"session"`
			Files   string `json:"files"`
		}
		body, err := os.ReadFile(profile.capture)
		if err != nil {
			t.Fatalf("profile=%s actual upstream capture: %v", profile.name, err)
		}
		if err := json.Unmarshal([]byte(strings.TrimSpace(string(body))), &received); err != nil {
			t.Fatalf("profile=%s actual POST /command body %s: %v", profile.name, body, err)
		}
		if received.Command != "upload" || received.Session != profile.leaseID+":"+profile.name {
			t.Fatalf("profile=%s actual POST /command command=%q session=%q", profile.name, received.Command, received.Session)
		}
		wantPath := filepath.Join(nodeDir, "leases", profile.leaseID, "files", profile.fileID, "upload.bin")
		if received.Files != wantPath || !filepath.IsAbs(received.Files) {
			t.Fatalf("profile=%s actual upload path=%q want absolute lease path %q", profile.name, received.Files, wantPath)
		}
		got, err := os.ReadFile(received.Files)
		if err != nil {
			t.Fatal(err)
		}
		gotSHA := sha256.Sum256(got)
		wantSHA := sha256.Sum256(profile.content)
		if gotSHA != wantSHA {
			t.Fatalf("profile=%s uploaded bytes SHA-256=%x want %x", profile.name, gotSHA, wantSHA)
		}
	}
	var ports []string
	for _, profile := range []struct{ name, capture string }{{"work", workCapture}, {"personal", personalCapture}} {
		var env struct {
			Home    string `json:"home"`
			Profile string `json:"profile"`
			Port    string `json:"port"`
		}
		metadata, err := os.ReadFile(profile.capture + ".env")
		if err != nil {
			t.Fatalf("profile=%s daemon environment: %v", profile.name, err)
		}
		if err := json.Unmarshal(metadata, &env); err != nil {
			t.Fatalf("profile=%s daemon environment %s: %v", profile.name, metadata, err)
		}
		wantHome := filepath.Join(nodeDir, "webbridge", profile.name, "home")
		if env.Profile != profile.name || env.Home != wantHome || env.Port == "" {
			t.Fatalf("profile=%s daemon env profile=%q HOME=%q port=%q", profile.name, env.Profile, env.Home, env.Port)
		}
		ports = append(ports, env.Port)
	}
	if ports[0] == ports[1] {
		t.Fatalf("two profiles shared daemon port %s", ports[0])
	}
	if got := <-gotFilePaths; !strings.HasSuffix(got, "/f_work") {
		t.Fatalf("first input file request path=%q", got)
	}
	if got := <-gotFilePaths; !strings.HasSuffix(got, "/f_personal") {
		t.Fatalf("second input file request path=%q", got)
	}
}

func writeGatewayMessage(t *testing.T, conn *websocket.Conn, msg proto.WSMessage) {
	t.Helper()
	body, err := json.Marshal(msg)
	if err != nil {
		t.Fatal(err)
	}
	if err := conn.Write(context.Background(), websocket.MessageText, body); err != nil {
		t.Fatal(err)
	}
}
