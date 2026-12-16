package gateway

import (
	"bufio"
	"bytes"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestRunStartupPreservesState(t *testing.T) {
	if dir := os.Getenv("ARU_TEST_RUN_TLS_DIR"); dir != "" {
		if err := Run([]string{"127.0.0.1:0"}, nil, dir, 0, true); err != nil {
			t.Fatal(err)
		}
		return
	}
	for _, scenario := range []string{"occupied", "invalid TLS", "last listener"} {
		t.Run(scenario, func(t *testing.T) {
			if runtime.GOOS != "linux" && scenario != "occupied" {
				t.Skip("127.0.0.2 is not guaranteed to be a loopback address outside Linux")
			}
			dir := t.TempDir()
			g, err := openStore(dir, nil)
			if err != nil {
				t.Fatal(err)
			}
			now := time.Now().Unix()
			for _, query := range []string{
				`INSERT INTO devices(name, node_token_id, status, reported_status, created_at) VALUES ('device', 'node', 'online', 'online', 100)`,
				fmt.Sprintf(`INSERT INTO leases(id, device, holder_token_id, ttl_seconds, created_at, expires_at) VALUES ('lease', 'device', 'holder', 900, %d, %d)`, now-300, now+600),
				fmt.Sprintf(`INSERT INTO gateway_state(key, value) VALUES ('last_alive', %d)`, now-600),
			} {
				if _, err := g.db.Exec(query); err != nil {
					t.Fatal(err)
				}
			}
			snapshot := func(db *sql.DB, table string) []any {
				t.Helper()
				rows, err := db.Query("SELECT * FROM " + table)
				if err != nil {
					t.Fatal(err)
				}
				defer rows.Close()
				cols, err := rows.Columns()
				if err != nil {
					t.Fatal(err)
				}
				var result []any
				for rows.Next() {
					values := make([]any, len(cols))
					ptrs := make([]any, len(cols))
					for i := range values {
						ptrs[i] = &values[i]
					}
					if err := rows.Scan(ptrs...); err != nil {
						t.Fatal(err)
					}
					result = append(result, values)
				}
				if err := rows.Err(); err != nil {
					t.Fatal(err)
				}
				if len(result) != 1 {
					t.Fatalf("%s: expected one row, got %d", table, len(result))
				}
				return result
			}
			beforeDevice, beforeLease := snapshot(g.db, "devices"), snapshot(g.db, "leases")
			if err := g.Close(); err != nil {
				t.Fatal(err)
			}
			occupied, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer occupied.Close()
			address := occupied.Addr().String()
			addresses := []string{address}
			useTLS := false
			var first string
			if scenario == "invalid TLS" {
				if _, err := EnsureTLSIdentity(dir); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dir, "tls", "gateway-key.pem"), []byte("invalid key"), 0o600); err != nil {
					t.Fatal(err)
				}
				_, port, err := net.SplitHostPort(address)
				if err != nil {
					t.Fatal(err)
				}
				first = net.JoinHostPort("127.0.0.2", port)
				addresses = []string{first}
				useTLS = true
			}
			if scenario == "last listener" {
				_, port, err := net.SplitHostPort(address)
				if err != nil {
					t.Fatal(err)
				}
				first = net.JoinHostPort("127.0.0.2", port)
				addresses = []string{first, address}
			}
			if err := Run(addresses, nil, dir, 0, useTLS); err == nil {
				t.Fatal("Run succeeded unexpectedly")
			}
			if first != "" {
				ln, err := net.Listen("tcp", first)
				if err != nil {
					t.Fatalf("first listener not closed: %v", err)
				}
				ln.Close()
			}
			db, err := sql.Open("sqlite", sqliteDSN(filepath.Join(dir, "aru.db")))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			if got := snapshot(db, "devices"); !reflect.DeepEqual(got, beforeDevice) {
				t.Errorf("device changed: before=%v after=%v", beforeDevice, got)
			}
			if got := snapshot(db, "leases"); !reflect.DeepEqual(got, beforeLease) {
				t.Errorf("lease changed: before=%v after=%v", beforeLease, got)
			}
		})
	}
	t.Run("occupied port leaves missing TLS directory untouched", func(t *testing.T) {
		occupied, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer occupied.Close()
		dir := filepath.Join(t.TempDir(), "missing")
		err = Run([]string{"127.0.0.1:0", occupied.Addr().String()}, nil, dir, 0, true)
		var opErr *net.OpError
		if !errors.As(err, &opErr) || opErr.Op != "listen" {
			t.Fatalf("expected listen error, got %v", err)
		}
		if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("data directory must remain absent: %v", err)
		}
	})
	t.Run("Open failure closes listener without readiness", func(t *testing.T) {
		if runtime.GOOS != "linux" {
			t.Skip("127.0.0.2 is not guaranteed to be a loopback address outside Linux")
		}
		t.Setenv("ARU_CALL_TIMEOUT", "invalid")
		occupied, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer occupied.Close()
		_, port, err := net.SplitHostPort(occupied.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		address := net.JoinHostPort("127.0.0.2", port)
		var logs bytes.Buffer
		previous := log.Writer()
		log.SetOutput(&logs)
		defer log.SetOutput(previous)
		if err := Run([]string{address}, nil, t.TempDir(), 0, true); err == nil {
			t.Fatal("expected Open failure")
		}
		if strings.Contains(logs.String(), "tls pin=") || strings.Contains(logs.String(), "listening on") {
			t.Fatalf("unexpected startup logs: %s", logs.String())
		}
		ln, err := net.Listen("tcp", address)
		if err != nil {
			t.Fatalf("listener not closed after Open failure: %v", err)
		}
		ln.Close()
	})
	t.Run("new TLS directory and readiness", func(t *testing.T) {
		root := t.TempDir()
		baseline := filepath.Join(root, "baseline")
		g, err := Open(baseline, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := EnsureTLSIdentity(baseline); err != nil {
			t.Fatal(err)
		}
		if err := g.Close(); err != nil {
			t.Fatal(err)
		}
		dir := filepath.Join(root, "new")
		cmd := exec.Command(os.Args[0], "-test.run=^TestRunStartupPreservesState$", "-test.v")
		cmd.Env = append(os.Environ(), "ARU_TEST_RUN_TLS_DIR="+dir)
		pipe, err := cmd.StderrPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }()
		lines := make(chan string, 32)
		go func() {
			scanner := bufio.NewScanner(pipe)
			for scanner.Scan() {
				lines <- scanner.Text()
			}
			close(lines)
		}()
		pin := false
		timer := time.NewTimer(15 * time.Second)
		defer timer.Stop()
	ready:
		for {
			select {
			case line, ok := <-lines:
				if !ok {
					t.Fatal("gateway exited before readiness")
				}
				if strings.Contains(line, "tls pin=") {
					pin = true
				}
				if strings.Contains(line, "listening on") {
					if !pin {
						t.Fatal("readiness logged before TLS pin")
					}
					break ready
				}
			case <-timer.C:
				t.Fatal("gateway did not become ready")
			}
		}
		for _, suffix := range []string{"", "tls"} {
			want, err := os.Stat(filepath.Join(baseline, suffix))
			if err != nil {
				t.Fatal(err)
			}
			got, err := os.Stat(filepath.Join(dir, suffix))
			if err != nil {
				t.Fatal(err)
			}
			if got.Mode().Perm() != want.Mode().Perm() {
				t.Errorf("%s permissions: got %o, want %o", suffix, got.Mode().Perm(), want.Mode().Perm())
			}
		}
	})
}
