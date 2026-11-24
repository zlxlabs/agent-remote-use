package node

import (
	"reflect"
	"strings"
	"testing"

	"github.com/zlxlabs/agent-remote-use/adapter/desktop"
	"github.com/zlxlabs/agent-remote-use/adapter/echo"
	"github.com/zlxlabs/agent-remote-use/adapter/exec"
	"github.com/zlxlabs/agent-remote-use/adapter/webbridge"
)

type undeclaredInvoker struct{}

func (undeclaredInvoker) Invoke(string, []byte) ([]byte, error) { return nil, nil }

type cleanupExemptInvoker struct{ reason string }

func (cleanupExemptInvoker) Invoke(string, []byte) ([]byte, error) { return nil, nil }
func (i cleanupExemptInvoker) NoSessionCleanupReason() string      { return i.reason }

type cleanupContractCleaner struct{}

func (cleanupContractCleaner) Invoke(string, []byte) ([]byte, error) { return nil, nil }
func (cleanupContractCleaner) CleanupSession(string, string) error   { return nil }

func TestValidateCleanupContract(t *testing.T) {
	for _, tc := range []struct {
		name    string
		inv     Invoker
		wantErr bool
	}{
		{name: "nil", wantErr: true},
		{name: "undeclared", inv: undeclaredInvoker{}, wantErr: true},
		{name: "blank reason", inv: cleanupExemptInvoker{reason: " \t "}, wantErr: true},
		{name: "cleaner", inv: cleanupContractCleaner{}},
		{name: "explicit exemption", inv: cleanupExemptInvoker{reason: "stateless"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := validateCleanupContract("resource:test", tc.inv)
			if (err != nil) != tc.wantErr {
				t.Fatalf("validateCleanupContract() error=%v wantErr=%t", err, tc.wantErr)
			}
			if err != nil && !strings.Contains(err.Error(), "resource:test") {
				t.Fatalf("error=%q must identify resource", err)
			}
		})
	}
}

func TestNewRejectsRegisteredAdapterWithoutCleanupContract(t *testing.T) {
	for _, tc := range []struct {
		name    string
		inv     Invoker
		wantErr bool
	}{
		{name: "undeclared", inv: undeclaredInvoker{}, wantErr: true},
		{name: "blank reason", inv: cleanupExemptInvoker{reason: "  "}, wantErr: true},
		{name: "cleaner", inv: cleanupContractCleaner{}},
		{name: "explicit exemption", inv: cleanupExemptInvoker{reason: "stateless"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			attacherName := "cleanup-contract-test-" + tc.name
			resource := "cleanup-contract-test:" + tc.name
			registerAdapterAttacher(attacherName, func(n *Node) error {
				n.inv[resource] = tc.inv
				return nil
			})
			defer delete(adapterAttachers, attacherName)

			n, err := New(Config{GatewayURL: "http://127.0.0.1:1", Token: "t", Device: "d"})
			if (err != nil) != tc.wantErr {
				t.Fatalf("New() error=%v wantErr=%t", err, tc.wantErr)
			}
			if err == nil && n.inv[resource] != tc.inv {
				t.Fatalf("registered invoker=%T want %T", n.inv[resource], tc.inv)
			}
		})
	}
}

func TestEnableEchoHasExplicitNoSessionCleanup(t *testing.T) {
	n, err := New(Config{GatewayURL: "http://127.0.0.1:1", Token: "t", Device: "d", EnableEcho: true})
	if err != nil {
		t.Fatal(err)
	}
	exempt, ok := n.inv["echo"].(NoSessionCleanup)
	if !ok || exempt.NoSessionCleanupReason() != "echo adapter is stateless" {
		t.Fatalf("echo cleanup exemption=%v ok=%t", exempt, ok)
	}
	if got := desktop.New(desktop.Config{}).NoSessionCleanupReason(); got != "agent-desktop has no session cleanup; abnormal end quarantines desktop per design" {
		t.Fatalf("desktop no-cleanup reason=%q", got)
	}
}

func TestResourceAdaptersComeFromAdapterDeclarations(t *testing.T) {
	browser, err := webbridge.New(webbridge.Config{
		DataDir: t.TempDir(), Profile: webbridge.Profile{Name: "work", Command: "webbridge"},
	})
	if err != nil {
		t.Fatal(err)
	}
	got := resourceAdaptersOf(map[string]Invoker{
		"echo": &echo.Adapter{}, "exec": exec.New(t.TempDir()), "desktop:agent-desktop": desktop.New(desktop.Config{}),
		"browser:webbridge:work": browser, "undeclared": undeclaredInvoker{},
	})
	want := map[string]string{"echo": "echo", "exec": "exec", "desktop:agent-desktop": "desktop", "browser:webbridge:work": "webbridge"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("resourceAdapters=%v, want declaration names %v", got, want)
	}
}
