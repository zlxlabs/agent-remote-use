//go:build linux

package fs

import (
	"bytes"
	"context"
	"encoding/binary"
	"os"
	"testing"

	"golang.org/x/sys/unix"
)

func TestPushLinuxAccessACL(t *testing.T) {
	for _, inherited := range []bool{true, false} {
		t.Run(map[bool]string{true: "inherited", false: "existing"}[inherited], func(t *testing.T) {
			root, source, target := pushReplaceFixture(t)
			acl := make([]byte, 4+8*5)
			binary.LittleEndian.PutUint32(acl, 2)
			for i, e := range []struct {
				tag, perm uint16
				id        uint32
			}{{1, 7, ^uint32(0)}, {2, 7, 12345}, {4, 5, ^uint32(0)}, {16, 5, ^uint32(0)}, {32, 5, ^uint32(0)}} {
				b := acl[4+i*8:]
				binary.LittleEndian.PutUint16(b, e.tag)
				binary.LittleEndian.PutUint16(b[2:], e.perm)
				binary.LittleEndian.PutUint32(b[4:], e.id)
			}
			if inherited {
				if err := unix.Setxattr(root, "system.posix_acl_default", acl, 0); err != nil {
					t.Fatalf("default ACL required: %v", err)
				}
				if err := os.Chmod(target, 0644); err != nil {
					t.Fatal(err)
				}
			} else if err := unix.Setxattr(target, pushACL, acl, 0); err != nil {
				t.Fatalf("access ACL required: %v", err)
			}
			before, err := os.Stat(target)
			if err != nil {
				t.Fatal(err)
			}
			f, err := os.Open(target)
			if err != nil {
				t.Fatal(err)
			}
			want, err := readPushACL(f)
			if err != nil {
				t.Fatal(err)
			}
			if err = f.Close(); err != nil {
				t.Fatal(err)
			}
			seen := false
			fsPushModeGate = func(stage string, f *os.File) {
				if stage == "before-rename" {
					seen = true
					info, err := f.Stat()
					if err != nil || info.Mode().Perm() != 0600 {
						t.Fatalf("staging: %v %v", info, err)
					}
					got, err := readPushACL(f)
					if err != nil || got != nil {
						t.Fatalf("staging acl %x: %v", got, err)
					}
				}
			}
			t.Cleanup(func() { fsPushModeGate = nil })
			inspect := func() error {
				names := pushTempNames(t, root)
				if len(names) != 1 {
					t.Fatalf("staging %v", names)
				}
				f, err := os.Open(root + "/" + names[0])
				if err != nil {
					t.Fatal(err)
				}
				defer f.Close()
				info, err := f.Stat()
				if err != nil || info.Mode().Perm() != 0600 {
					t.Fatalf("staging %v %v", info, err)
				}
				got, err := readPushACL(f)
				if err != nil || got != nil {
					t.Fatalf("staging acl %x %v", got, err)
				}
				return nil
			}
			err = pushReplaceErrorClaim(t, source, target, "", contentVersionForTest(t, target), []string{root}, context.Background(), inspect)
			if err != nil {
				t.Fatal(err)
			}
			if !seen {
				t.Fatal("gate missing")
			}
			after, err := os.Stat(target)
			if err != nil || after.Mode().Perm() != before.Mode().Perm() {
				t.Fatalf("mode %v %v", after, err)
			}
			f, err = os.Open(target)
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			got, err := readPushACL(f)
			if err != nil || !bytes.Equal(got, want) {
				t.Fatalf("acl %x want %x: %v", got, want, err)
			}
		})
	}
}
