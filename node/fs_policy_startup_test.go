package node

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
)

func TestFSConfigCorruptionFailsNodeStartup(t *testing.T) {
	root, err := json.Marshal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, content, kind string }{
		{"unknown", `{"roots":["/allowed"],"extra":true}`, "file"},
		{"trailing", `{"roots":["/allowed"]} {}`, "file"},
		{"null", `null`, "file"}, {"null roots", `{"roots":null}`, "file"},
		{"empty", `{"roots":[]}`, "file"}, {"relative", `{"roots":["relative"]}`, "file"},
		{"dangling", "", "symlink"}, {"unreadable", `{"roots":["/allowed"]}`, "unreadable"}, {"directory", "", "directory"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.kind == "unreadable" && (runtime.GOOS == "windows" || os.Geteuid() == 0) {
				t.Skip("mode bits do not reliably deny reads on Windows or as root")
			}
			dir := t.TempDir()
			path := filepath.Join(dir, "fs.json")
			var err error
			switch tc.kind {
			case "symlink":
				err = os.Symlink(filepath.Join(dir, "missing"), path)
			case "directory":
				err = os.Mkdir(path, 0700)
			default:
				mode := os.FileMode(0600)
				if tc.kind == "unreadable" {
					mode = 0
				}
				err = os.WriteFile(path, []byte(strings.ReplaceAll(tc.content, `"/allowed"`, string(root))), mode)
			}
			if err != nil {
				if tc.kind == "symlink" && runtime.GOOS == "windows" && (os.IsPermission(err) || errors.Is(err, syscall.Errno(1314))) {
					t.Skipf("symlink privilege unavailable: %v", err)
				}
				t.Fatal(err)
			}
			_, err = New(Config{GatewayURL: "http://127.0.0.1:1", Token: "t", Device: "device", DataDir: dir, AllowFS: true})
			if err == nil {
				t.Fatal("corrupt policy accepted at node startup")
			}
		})
	}
}
