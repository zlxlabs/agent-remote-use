package main

import (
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

func main() {
	capture := flag.String("capture", "", "append received /command bodies here")
	extensionState := flag.String("extension-state", "", "file containing the current extension connection state")
	flag.Parse()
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
		_, _ = io.WriteString(w, `{"ok":true}`)
	})
	if err := http.ListenAndServe("127.0.0.1:"+port, mux); err != nil {
		log.Fatal(err)
	}
}
