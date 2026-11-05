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

func TestFillEnvDefaultsLeasePriority(t *testing.T) {
	t.Setenv("ARU_LEASE", "l_from_env")
	filled := map[string]string{"lease": ""}
	fillEnvDefaults(filled)
	if filled["lease"] != "l_from_env" {
		t.Fatalf("empty flag should take ARU_LEASE, got %q", filled["lease"])
	}
	explicit := map[string]string{"lease": "l_flag"}
	fillEnvDefaults(explicit)
	if explicit["lease"] != "l_flag" {
		t.Fatalf("explicit --lease must win, got %q", explicit["lease"])
	}
	untouched := map[string]string{"device": ""}
	fillEnvDefaults(untouched)
	if _, ok := untouched["lease"]; ok {
		t.Fatal("ops without lease param must not grow a lease key")
	}
}

func TestCoerceArgsFillsARULease(t *testing.T) {
	t.Setenv("ARU_LEASE", "l_from_env")
	op := Op{
		Name: "call",
		Params: []Param{
			{Name: "lease", Flag: "lease", Required: true, Schema: "string"},
			{Name: "resource", Flag: "resource", Required: true, Schema: "string"},
		},
	}
	got, re := coerceArgs(op, []byte(`{"resource":"echo"}`))
	if re != nil {
		t.Fatalf("coerce: %s", re.Message)
	}
	if got["lease"] != "l_from_env" {
		t.Fatalf("mcp omitted lease should take ARU_LEASE, got %q", got["lease"])
	}
	got, re = coerceArgs(op, []byte(`{"lease":"l_arg","resource":"echo"}`))
	if re != nil {
		t.Fatalf("coerce explicit: %s", re.Message)
	}
	if got["lease"] != "l_arg" {
		t.Fatalf("mcp explicit lease must win, got %q", got["lease"])
	}
	t.Setenv("ARU_LEASE", "")
	_, re = coerceArgs(op, []byte(`{"resource":"echo"}`))
	if re == nil {
		t.Fatal("missing lease without ARU_LEASE must fail")
	}
}
