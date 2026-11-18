package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// writeDoctorWebbridgeFixture 写部署者形态的真实 webbridge.json 字节（形状同
// docs/deploy.md 示例；doctor 与节点经同一个 webbridge.LoadProfiles 读取，
// 字节级别即消费边界）。
func writeDoctorWebbridgeFixture(t *testing.T, nodeDir, raw string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(nodeDir, "webbridge.json"), []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
}

// doctorNodeTestEnv 建 node 角色环境（linux，避开 darwin 的
// permissions/sleep 检查对 pmset/权限文件的依赖），注入网关可达，返回注入好
// 的 deps 与节点数据目录；webbridge.json 由调用者按需先写进 nodeDir。
func doctorNodeTestEnv(t *testing.T) (deps doctorDeps, nodeDir string) {
	t.Helper()
	_, _, dataDir := doctorTestEnv(t)
	writeDoctorNodeFixture(t, dataDir)
	deps = newDoctorDeps()
	deps.goos = "linux"
	deps.run = &fakeDoctorSeqRunner{outs: [][]byte{[]byte("active\n")}}
	deps.gatewayReach = func(string, string) error { return nil }
	return deps, filepath.Join(dataDir, "aru", "node")
}

func doctorNodeTestReport(t *testing.T, deps doctorDeps) *doctorReport {
	t.Helper()
	rep, err := runDoctorReport(deps, doctorOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return rep
}

func doctorFindCheck(rep *doctorReport, name string) *doctorCheck {
	for i := range rep.Checks {
		if rep.Checks[i].Name == name {
			return &rep.Checks[i]
		}
	}
	return nil
}

func TestDoctorNodeWebbridgeLoopbackAbsent(t *testing.T) {
	deps, _ := doctorNodeTestEnv(t)
	rep := doctorNodeTestReport(t, deps)
	if ck := doctorFindCheck(rep, doctorWebbridgeLoopbackCheck); ck != nil {
		t.Fatalf("check=%+v, want no node-webbridge-loopback check when webbridge.json is absent", ck)
	}
}

func TestDoctorNodeWebbridgeLoopbackCompliant(t *testing.T) {
	deps, nodeDir := doctorNodeTestEnv(t)
	writeDoctorWebbridgeFixture(t, nodeDir,
		`{"profiles":[{"name":"work","port":10086,"command":"/opt/kimi-webbridge","args":["run","--addr","127.0.0.1:{port}"],"health_path":"/status"}]}`)
	rep := doctorNodeTestReport(t, deps)
	ck := doctorFindCheck(rep, doctorWebbridgeLoopbackCheck)
	if ck == nil {
		t.Fatal("missing node-webbridge-loopback check, want ok")
	}
	if ck.Status != "ok" || !strings.Contains(ck.Detail, "1 个 profile") {
		t.Fatalf("check=%+v, want ok with 1 profile", ck)
	}
	if rep.Failed != 0 {
		t.Fatalf("failed=%d, want 0", rep.Failed)
	}
}

func TestDoctorNodeWebbridgeLoopbackExternalBind(t *testing.T) {
	deps, nodeDir := doctorNodeTestEnv(t)
	writeDoctorWebbridgeFixture(t, nodeDir,
		`{"profiles":[{"name":"work","port":10086,"command":"/opt/kimi-webbridge","args":["run","--addr","0.0.0.0:{port}"],"health_path":"/status"}]}`)
	rep := doctorNodeTestReport(t, deps)
	ck := doctorFindCheck(rep, doctorWebbridgeLoopbackCheck)
	if ck == nil {
		t.Fatal("missing node-webbridge-loopback check, want fail")
	}
	if ck.Status != "fail" {
		t.Fatalf("status=%s, want fail", ck.Status)
	}
	for _, want := range []string{"off loopback", "off_loopback", "address_class=unspecified"} {
		if !strings.Contains(ck.Detail, want) {
			t.Fatalf("detail=%q, want reason containing %q", ck.Detail, want)
		}
	}
	if strings.Contains(ck.Detail, "0.0.0.0") {
		t.Fatalf("detail=%q leaks the full bind address", ck.Detail)
	}
	if !strings.Contains(ck.Next, "--addr 127.0.0.1:{port}") {
		t.Fatalf("next=%q, want remediation with explicit loopback addr", ck.Next)
	}
	if rep.Failed == 0 {
		t.Fatalf("failed=%d, want >0 for a failing check", rep.Failed)
	}
	// --json 与 runDoctor 的结构化输出同一形状：状态与原因字段必须原样可见。
	raw, err := json.Marshal(rep)
	if err != nil {
		t.Fatal(err)
	}
	var decoded doctorReport
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	jck := doctorFindCheck(&decoded, doctorWebbridgeLoopbackCheck)
	if jck == nil || jck.Status != "fail" || !strings.Contains(jck.Detail, "off loopback") {
		t.Fatalf("json round-trip check=%+v, want fail with off loopback reason", jck)
	}
}

func TestDoctorNodeWebbridgeLoopbackAddressOmitted(t *testing.T) {
	deps, nodeDir := doctorNodeTestEnv(t)
	writeDoctorWebbridgeFixture(t, nodeDir,
		`{"profiles":[{"name":"work","port":10086,"command":"/opt/kimi-webbridge","args":["run"],"health_path":"/status"}]}`)
	rep := doctorNodeTestReport(t, deps)
	ck := doctorFindCheck(rep, doctorWebbridgeLoopbackCheck)
	if ck == nil || ck.Status != "fail" {
		t.Fatalf("check=%+v, want fail", ck)
	}
	if !strings.Contains(ck.Detail, "upstream_bind_address_unavailable") {
		t.Fatalf("detail=%q, want unavailable-bind reason", ck.Detail)
	}
}

func TestDoctorNodeWebbridgeLoopbackNamesOnlyBadProfiles(t *testing.T) {
	deps, nodeDir := doctorNodeTestEnv(t)
	writeDoctorWebbridgeFixture(t, nodeDir,
		`{"profiles":[`+
			`{"name":"good","port":10086,"command":"/opt/kimi-webbridge","args":["run","--addr","127.0.0.1:{port}"]},`+
			`{"name":"bad","port":10087,"command":"/opt/kimi-webbridge","args":["run","--addr","10.0.0.2:{port}"]}]}`)
	rep := doctorNodeTestReport(t, deps)
	ck := doctorFindCheck(rep, doctorWebbridgeLoopbackCheck)
	if ck == nil || ck.Status != "fail" {
		t.Fatalf("check=%+v, want fail", ck)
	}
	if !strings.Contains(ck.Detail, "profile bad") {
		t.Fatalf("detail=%q, want offending profile named", ck.Detail)
	}
	if strings.Contains(ck.Detail, "good") {
		t.Fatalf("detail=%q names the compliant profile", ck.Detail)
	}
}

func TestDoctorNodeWebbridgeLoopbackUnreadableConfig(t *testing.T) {
	deps, nodeDir := doctorNodeTestEnv(t)
	writeDoctorWebbridgeFixture(t, nodeDir, `{"profiles":[{"name":"work",`)
	rep := doctorNodeTestReport(t, deps)
	ck := doctorFindCheck(rep, doctorWebbridgeLoopbackCheck)
	if ck == nil || ck.Status != "fail" {
		t.Fatalf("check=%+v, want fail", ck)
	}
	if !strings.Contains(ck.Detail, "webbridge.json 读取失败") {
		t.Fatalf("detail=%q, want read-failure reason", ck.Detail)
	}
}
