package node

import (
	"os"
	"path/filepath"
	"testing"
)

func TestFSConfigCorruptionFailsNodeStartup(t *testing.T) {
	for _, tc := range []struct{ name, content, kind string }{
		{"unknown", `{"roots":["/allowed"],"extra":true}`, "file"},
		{"trailing", `{"roots":["/allowed"]} {}`, "file"},
		{"null", `null`, "file"}, {"null roots", `{"roots":null}`, "file"},
		{"empty", `{"roots":[]}`, "file"}, {"relative", `{"roots":["relative"]}`, "file"},
		{"dangling", "", "symlink"}, {"unreadable", `{"roots":["/allowed"]}`, "unreadable"}, {"directory", "", "directory"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.kind == "unreadable" && os.Geteuid() == 0 {
				t.Skip("root bypasses file read permissions")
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
				err = os.WriteFile(path, []byte(tc.content), mode)
			}
			if err != nil {
				t.Fatal(err)
			}
			_, err = New(Config{GatewayURL: "http://127.0.0.1:1", Token: "t", Device: "device", DataDir: dir, AllowFS: true})
			if err == nil {
				t.Fatal("corrupt policy accepted at node startup")
			}
		})
	}
}
