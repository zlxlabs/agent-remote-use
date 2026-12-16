package desktop

import (
	"bytes"
	"errors"
	"log"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/zlxlabs/agent-remote-use/proto"
)

// transientFixture 是真实上游的 surface_read + ax_error=-25211 录制形状。
var transientFixture []byte

func loadTransientFixture(t *testing.T) string {
	t.Helper()
	if transientFixture == nil {
		raw, err := os.ReadFile("testdata/surface_read_retry_safe.json")
		if err != nil {
			t.Fatal(err)
		}
		transientFixture = bytes.TrimSpace(raw)
	}
	return string(transientFixture)
}

// probeStep 是测试预置的一次上游应答。
type probeStep struct {
	rawOut  []byte
	execErr error
}

// stepProbe 返回按预置序列应答的 Adapter：探活每次恰好调一次 list-windows，
// 序列耗尽即失败，防止测试静默少跑探活。
func stepProbe(t *testing.T, steps []probeStep) *Adapter {
	t.Helper()
	i := 0
	return &Adapter{
		lookBin: func() (string, error) { return "agent-desktop", nil },
		execer: func(_ string, argv []string) ([]byte, error) {
			if !reflect.DeepEqual(argv, []string{"list-windows"}) {
				t.Fatalf("upstream argv = %v, want [list-windows]", argv)
			}
			if i >= len(steps) {
				t.Fatalf("unexpected extra probe call #%d", i)
			}
			s := steps[i]
			i++
			return s.rawOut, s.execErr
		},
	}
}

func TestProbeDebounceHoldsSingleTransientThenFailsOnRepeat(t *testing.T) {
	transient := loadTransientFixture(t)
	// 判定只认真实上游形状：-25211 录制形状必须被分类为 transient。
	if out := healthProbeFailure("list-windows", []byte(transient), errors.New("exit status 1")); !out.transient || !proto.Is(out.err, proto.PERMISSION_MISSING) {
		t.Fatalf("-25211 fixture classification = %+v, want transient PERMISSION_MISSING", out)
	}
	ok := probeStep{rawOut: []byte(`{"data":[{"id":"window-1","accessible":true}]}`)}
	bad := probeStep{rawOut: []byte(transient), execErr: errors.New("exit status 1")}
	a := stepProbe(t, []probeStep{ok, bad, bad, ok, bad, bad, bad})
	d := NewProbeDebounce(a, "mac1", nil)

	// 首次成功：记录健康结论。
	if err := d.Health(); err != nil {
		t.Fatalf("first probe = %v, want nil", err)
	}
	// 上次成功后首次 -25211：不降级（去抖保留）。
	if err := d.Health(); err != nil {
		t.Fatalf("single transient after success = %v, want nil (held)", err)
	}
	// 连续第 2 次：降级为 permission_missing，错误原文保留。
	err := d.Health()
	if !proto.Is(err, proto.PERMISSION_MISSING) || !strings.Contains(err.Error(), "authorization does not match") {
		t.Fatalf("second transient = %v, want PERMISSION_MISSING with upstream reason", err)
	}
	// 中间夹一次成功：计数清零，单次 -25211 再次被保留。
	if err := d.Health(); err != nil {
		t.Fatalf("recovery probe = %v, want nil", err)
	}
	if err := d.Health(); err != nil {
		t.Fatalf("transient after reset = %v, want nil (held)", err)
	}
	if err := d.Health(); !proto.Is(err, proto.PERMISSION_MISSING) {
		t.Fatalf("transient after reset repeat = %v, want PERMISSION_MISSING", err)
	}
	// 降级后继续失败仍是 PERMISSION_MISSING。
	if err := d.Health(); !proto.Is(err, proto.PERMISSION_MISSING) {
		t.Fatalf("continuing transient = %v, want PERMISSION_MISSING", err)
	}
}

func TestProbeDebounceColdStartTransientFailsImmediately(t *testing.T) {
	transient := loadTransientFixture(t)
	bad := probeStep{rawOut: []byte(transient), execErr: errors.New("exit status 1")}
	a := stepProbe(t, []probeStep{bad, bad})
	d := NewProbeDebounce(a, "mac1", nil)
	// 未经成功就首次 -25211（启动即失败）：直接降级，不去抖。
	if err := d.Health(); !proto.Is(err, proto.PERMISSION_MISSING) {
		t.Fatalf("cold start transient = %v, want PERMISSION_MISSING", err)
	}
	if err := d.Health(); !proto.Is(err, proto.PERMISSION_MISSING) {
		t.Fatalf("cold start transient repeat = %v, want PERMISSION_MISSING", err)
	}
}

func TestProbeDebounceOtherFailuresImmediateAndResetRun(t *testing.T) {
	transient := loadTransientFixture(t)
	ok := probeStep{rawOut: []byte(`{"data":[{"id":"window-1","accessible":true}]}`)}
	denied := probeStep{rawOut: []byte(`{"error":{"code":"PERM_DENIED","message":"denied"}}`), execErr: errors.New("exit status 1")}
	bad := probeStep{rawOut: []byte(transient), execErr: errors.New("exit status 1")}
	a := stepProbe(t, []probeStep{ok, bad, denied, bad, bad})
	d := NewProbeDebounce(a, "mac1", nil)
	if err := d.Health(); err != nil {
		t.Fatalf("first probe = %v, want nil", err)
	}
	if err := d.Health(); err != nil {
		t.Fatalf("transient before denial = %v, want nil (held)", err)
	}
	// 明确 denied：即使正在去抖也立即生效。
	if err := d.Health(); !proto.Is(err, proto.PERMISSION_MISSING) || strings.Contains(err.Error(), "authorization does not match") {
		t.Fatalf("explicit denial = %v, want immediate PERMISSION_MISSING without debounce", err)
	}
	// 非 -25211 失败后，瞬时错误继续报告失败。
	if err := d.Health(); !proto.Is(err, proto.PERMISSION_MISSING) {
		t.Fatalf("transient after denial = %v, want PERMISSION_MISSING", err)
	}
	if err := d.Health(); !proto.Is(err, proto.PERMISSION_MISSING) {
		t.Fatalf("transient repeat after denial = %v, want PERMISSION_MISSING", err)
	}
}

func TestProbeDebounceLogsHeldTransient(t *testing.T) {
	transient := loadTransientFixture(t)
	ok := probeStep{rawOut: []byte(`{"data":[{"id":"window-1","accessible":true}]}`)}
	bad := probeStep{rawOut: []byte(transient), execErr: errors.New("exit status 1")}
	a := stepProbe(t, []probeStep{ok, bad, bad})
	d := NewProbeDebounce(a, "macbook-9", nil)
	var buf bytes.Buffer
	old := log.Writer()
	log.SetOutput(&buf)
	defer log.SetOutput(old)
	if err := d.Health(); err != nil {
		t.Fatalf("first probe = %v, want nil", err)
	}
	if err := d.Health(); err != nil {
		t.Fatalf("held transient = %v, want nil", err)
	}
	logged := buf.String()
	if !strings.Contains(logged, "desktop_probe_transient") || !strings.Contains(logged, "device=macbook-9") {
		t.Fatalf("held transient log = %q, want desktop_probe_transient with device", logged)
	}
	buf.Reset()
	if err := d.Health(); !proto.Is(err, proto.PERMISSION_MISSING) {
		t.Fatalf("repeated transient = %v, want PERMISSION_MISSING", err)
	}
	if strings.Contains(buf.String(), "desktop_probe_transient") {
		t.Fatalf("degraded probe must not log desktop_probe_transient, got %q", buf.String())
	}
}
