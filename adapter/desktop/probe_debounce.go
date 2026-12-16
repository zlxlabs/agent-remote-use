package desktop

import (
	"fmt"
	"sync"

	"github.com/zlxlabs/agent-remote-use/proto"
)

// transientRepeats 是连续出现多少次 surface_read + AX -25211 才降级为
// permission_missing。心跳 5 秒一次，2 次 ≈ 10 秒；按次数不按时间窗口（#273）。
const transientRepeats = 2

// probeOutcome 汇总一次桌面探活的结论。transient 标记 surface_read +
// AX -25211：上游 TCC 缓存刷新期的瞬时失败（开关显示开着也可能无效），
// 是 ProbeDebounce 的去抖判据；其余失败立即生效。
type probeOutcome struct {
	err       error
	transient bool
}

// ProbeDebounce 包装桌面 status 探活（与 a.Health 同一条 list-windows 探活
// 路径），按 #273 去抖：上一次探活成功的前提下首次 -25211 不降级，连续第
// transientRepeats 次才降级；未经成功就首次出现（启动即失败）直接降级；
// 成功与其他失败立即生效并清零连续计数。前置授权观察失败立即生效；
// invoke 不经过这里，仍按当次结果返回。
type ProbeDebounce struct {
	a        *Adapter
	device   string
	precheck func() error
	mu       sync.Mutex
	// lastOK 记录上一次对外结论；冷启动即遇 -25211 不去抖。
	lastOK bool
	// transientRun 是连续 -25211 次数，任何其他结果清零。
	transientRun int
}

func NewProbeDebounce(a *Adapter, device string, precheck func() error) *ProbeDebounce {
	return &ProbeDebounce{a: a, device: device, precheck: precheck}
}

// Health 是 Probe.DesktopHealth 使用的探活入口。
func (d *ProbeDebounce) Health() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.precheck != nil {
		if err := d.precheck(); err != nil {
			d.lastOK = false
			d.transientRun = 0
			return err
		}
	}
	_, out := d.a.health(false)
	if out.err == nil {
		d.lastOK = true
		d.transientRun = 0
		return nil
	}
	if !out.transient {
		d.lastOK = false
		d.transientRun = 0
		return out.err
	}
	if !d.lastOK {
		return out.err
	}
	d.transientRun++
	if d.transientRun >= transientRepeats {
		d.lastOK = false
		return out.err
	}
	// 去抖保留期：设备状态维持上一次结论，只留一行可 grep 的日志（不带工具参数）。
	proto.Log("-", "-", d.device, fmt.Sprintf("desktop_probe_transient run=%d of %d; keep previous device status until it repeats", d.transientRun, transientRepeats))
	return nil
}
