package gateway

import (
	"bytes"
	"errors"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"syscall"
	"testing"
)

func TestRunListenFailureLeavesStoreUntouched(t *testing.T) {
	dir := t.TempDir()
	_, before := seedCLIRecoverableState(t, dir)
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	files := map[string][]byte{}
	for _, e := range entries {
		if !e.IsDir() {
			files[e.Name()], err = os.ReadFile(filepath.Join(dir, e.Name()))
			if err != nil {
				t.Fatal(err)
			}
		}
	}
	occupied, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer occupied.Close()
	free, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := free.Addr().String()
	if err := free.Close(); err != nil {
		t.Fatal(err)
	}
	err = Run([]string{addr}, []string{occupied.Addr().String()}, dir, 0, false)
	if !errors.Is(err, syscall.EADDRINUSE) {
		t.Fatalf("expected address in use, got %v", err)
	}
	released, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatalf("first listener not released: %v", err)
	}
	released.Close()
	after := readCLIGatewayState(t, dir)
	if before != after {
		t.Errorf("state changed: before=%+v after=%+v", before, after)
	}
	entriesAfter, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var namesBefore, namesAfter []string
	for _, e := range entries {
		namesBefore = append(namesBefore, e.Name())
	}
	for _, e := range entriesAfter {
		namesAfter = append(namesAfter, e.Name())
	}
	if !reflect.DeepEqual(namesBefore, namesAfter) {
		t.Errorf("directory changed: %v => %v", namesBefore, namesAfter)
	}
	for name, want := range files {
		got, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, want) {
			t.Errorf("file %s changed", name)
		}
	}
}
