package node

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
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
		{"dangling", "", "symlink"}, {"directory", "", "directory"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "fs.json")
			var err error
			switch tc.kind {
			case "symlink":
				err = os.Symlink(filepath.Join(dir, "missing"), path)
			case "directory":
				err = os.Mkdir(path, 0700)
			default:
				err = os.WriteFile(path, []byte(strings.ReplaceAll(tc.content, `"/allowed"`, string(root))), 0600)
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
