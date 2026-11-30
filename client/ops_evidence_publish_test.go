package client

import (
	"errors"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"testing"
)

func TestPublishEvidenceRollsBack(t *testing.T) {
	injected := errors.New("injected file publish failure")
	for _, tc := range []struct {
		name string
		want error
	}{
		{"link error", injected},
		{"late collision", fs.ErrExist},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := t.TempDir()
			root, err := os.OpenRoot(out)
			if err != nil {
				t.Fatal(err)
			}
			defer root.Close()
			const stage = ".aru-evidence-stage"
			for _, dir := range []string{stage + "/files/new/nested", "files"} {
				if err := root.MkdirAll(dir, 0o700); err != nil {
					t.Fatal(err)
				}
			}
			const firstArtifact = "files/new/nested/a.txt"
			const lastArtifact = "files/z.txt"
			for _, path := range []string{stage + "/evidence.json", stage + "/" + firstArtifact, stage + "/" + lastArtifact, "files/keep.txt"} {
				if err := root.WriteFile(path, []byte(path), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			want := evidenceOutputSnapshot(t, out)
			err = publishEvidence(root, stage, func(src, dst string) error {
				if dst != lastArtifact {
					return root.Link(src, dst)
				}
				// 故障在已有多个成员实际可读之后发生，不能误测成预检拒绝。
				for _, name := range []string{"evidence.json", firstArtifact} {
					if data, err := root.ReadFile(name); err != nil || string(data) != stage+"/"+name {
						t.Fatalf("earlier member %s not published: %q (%v)", name, data, err)
					}
				}
				if tc.want == injected {
					return injected
				}
				const late = "created by another writer"
				if err := root.WriteFile(dst, []byte(late), 0o600); err != nil {
					t.Fatal(err)
				}
				want[dst] = "file:" + late
				return root.Link(src, dst)
			})
			if !errors.Is(err, tc.want) {
				t.Errorf("err=%v, want %v", err, tc.want)
			}
			if got := evidenceOutputSnapshot(t, out); !maps.Equal(got, want) {
				t.Errorf("output not restored: want=%q got=%q", want, got)
			}
		})
	}
}

func evidenceOutputSnapshot(t *testing.T, dir string) map[string]string {
	t.Helper()
	out := make(map[string]string)
	err := fs.WalkDir(os.DirFS(dir), ".", func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		path := filepath.Join(dir, filepath.FromSlash(name))
		switch {
		case entry.IsDir():
			out[name] = "dir"
		case entry.Type()&os.ModeSymlink != 0:
			target, err := os.Readlink(path)
			if err != nil {
				return err
			}
			out[name] = "symlink:" + target
		default:
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			out[name] = "file:" + string(data)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}
