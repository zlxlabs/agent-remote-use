package gateway

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/zlxlabs/agent-remote-use/lease"
	"github.com/zlxlabs/agent-remote-use/proto"
)

type listenFile struct {
	Listen []string `json:"listen"`
	Addrs  []string `json:"addrs"`
}

// ReconcileLocal prepares the offline gateway state for `aru up`: gateway/admin
// identity, TLS identity, one reusable local agent token, and listen.json.
func ReconcileLocal(dataDir, agentTokenPath string, listen, addrs []string) (string, error) {
	if dataDir == "" || agentTokenPath == "" || len(listen) == 0 || len(addrs) == 0 || len(listen) != len(addrs) {
		return "", proto.NewError(proto.BAD_REQUEST, "data-dir, token_file and matching listen addresses are required")
	}
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return "", err
	}
	if err := os.Chmod(dataDir, 0o700); err != nil {
		return "", err
	}
	g, err := openStore(dataDir, lease.SystemClock{})
	if err != nil {
		return "", err
	}
	defer g.Close()
	if err := ensureLocalAdminToken(g, dataDir); err != nil {
		return "", err
	}
	if _, err := EnsureTLSIdentity(dataDir); err != nil {
		return "", err
	}
	if err := ensureLocalAgentToken(g, agentTokenPath); err != nil {
		return "", err
	}
	pin, err := TLSPin(dataDir)
	if err != nil {
		return "", err
	}
	if err := writeListenFile(dataDir, listen, addrs); err != nil {
		return "", err
	}
	return pin, nil
}

func ensureLocalAdminToken(g *Gateway, dataDir string) error {
	var count int
	if err := g.db.QueryRow(`SELECT COUNT(1) FROM tokens WHERE kind = ? AND revoked_at IS NULL`, proto.KindAdmin).Scan(&count); err != nil {
		return err
	}
	path := filepath.Join(dataDir, "admin.token")
	if count == 0 {
		if _, err := os.Stat(path); err == nil {
			return fmt.Errorf("admin.token exists but gateway has no active admin token")
		} else if !os.IsNotExist(err) {
			return err
		}
		plain, rec, err := newToken(proto.KindAdmin, "", "")
		if err != nil {
			return err
		}
		if err := g.insertToken(rec); err != nil {
			return err
		}
		return writePrivateFile(path, []byte(plain+"\n"))
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("cannot read existing admin.token: %w", err)
	}
	identity, err := g.lookupToken(strings.TrimSpace(string(data)))
	if err != nil {
		return fmt.Errorf("existing admin.token does not identify an active gateway token: %w", err)
	}
	if identity.kind != proto.KindAdmin {
		return fmt.Errorf("admin.token does not identify an admin token")
	}
	return os.Chmod(path, 0o600)
}

func ensureLocalAgentToken(g *Gateway, path string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	if err := os.Chmod(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	data, err := os.ReadFile(path)
	if err == nil {
		plain := strings.TrimSpace(string(data))
		identity, err := g.lookupToken(plain)
		if err != nil {
			return fmt.Errorf("existing token_file does not identify an active gateway token: %w", err)
		}
		if identity.kind != proto.KindAgent {
			return fmt.Errorf("token_file must contain an active agent token")
		}
		return os.Chmod(path, 0o600)
	}
	if !os.IsNotExist(err) {
		return err
	}
	plain, rec, err := newToken(proto.KindAgent, "local", "")
	if err != nil {
		return err
	}
	if err := g.insertToken(rec); err != nil {
		return err
	}
	return writePrivateFile(path, []byte(plain+"\n"))
}

func writePrivateFile(path string, data []byte) error {
	if err := os.WriteFile(path, data, 0o600); err != nil {
		return err
	}
	return os.Chmod(path, 0o600)
}

func writeListenFile(dataDir string, listen, addrs []string) error {
	data, err := json.Marshal(listenFile{Listen: listen, Addrs: addrs})
	if err != nil {
		return err
	}
	data = append(data, '\n')
	return writePrivateFile(filepath.Join(dataDir, "listen.json"), data)
}

// LocalAgentTokenID returns the id for an active agent token without exposing
// token table details to the command package.
func LocalAgentTokenID(dataDir, plain string) (string, error) {
	g, err := openStore(dataDir, lease.SystemClock{})
	if err != nil {
		return "", err
	}
	defer g.Close()
	identity, err := g.lookupToken(plain)
	if err != nil {
		return "", err
	}
	if identity.kind != proto.KindAgent {
		return "", proto.NewError(proto.BAD_REQUEST, "token_file must contain an active agent token")
	}
	return identity.tokenID, nil
}
