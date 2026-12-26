package node

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestFSConfigCorruptionFailsNodeStartup(t *testing.T) {
	rootDir := t.TempDir()
	root, err := json.Marshal(rootDir)
	if err != nil {
		t.Fatal(err)
	}
	wider, err := json.Marshal(filepath.VolumeName(rootDir) + string(filepath.Separator))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, content, kind string }{
		{"truncated", `{`, "file"},
		{"duplicate roots", `{"roots":["/allowed"],"roots":["/wider"]}`, "file"},
		{"duplicate case variant", `{"roots":["/allowed"],"Roots":["/wider"]}`, "file"},
		{"escaped key", `{"\u0072oots":["/allowed"]}`, "file"},
		{"case variant", `{"Roots":["/allowed"]}`, "file"},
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
				err = os.WriteFile(path, []byte(strings.ReplaceAll(strings.ReplaceAll(tc.content, `"/allowed"`, string(root)), `"/wider"`, string(wider))), 0600)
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
