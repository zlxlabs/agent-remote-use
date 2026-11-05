package client

import "testing"

func TestOpsTable(t *testing.T) {
	want := []string{
		"admin.token.create",
		"admin.token.list",
		"admin.token.revoke",
		"admin.device.add",
		"lease.acquire",
		"lease.release",
		"lease.get",
		"call",
		"status",
	}
	got := map[string]bool{}
	for _, op := range Table() {
		got[op.Name] = true
		if op.Use == "" || op.Run == nil {
			t.Fatalf("op %s missing use or run", op.Name)
		}
	}
	for _, name := range want {
		if !got[name] {
			t.Fatalf("missing op %s", name)
		}
	}
}
