package lease

import (
	"testing"
	"time"

	"github.com/zlxlabs/agent-remote-use/proto"
)

var base = time.Date(2026, 11, 5, 12, 0, 0, 0, time.UTC)

func hold(id, device, holder string, resources ...string) Holding {
	return Holding{LeaseID: id, Device: device, Holder: holder, Resources: resources}
}

func TestMutexMatrix(t *testing.T) {
	cases := []struct {
		name     string
		wants    []string
		holdings []Holding
		states   []ResourceState
		wantErr  string
	}{
		{name: "desktop vs desktop", wants: []string{"desktop:agent-desktop"}, holdings: []Holding{hold("l1", "mac1", "t1", "desktop:agent-desktop")}, wantErr: proto.BUSY},
		{name: "cua vs agent desktop", wants: []string{"desktop:cua"}, holdings: []Holding{hold("l1", "mac1", "t1", "desktop:agent-desktop")}, wantErr: proto.BUSY},
		{name: "agent desktop vs cua", wants: []string{"desktop:agent-desktop"}, holdings: []Holding{hold("l1", "mac1", "t1", "desktop:cua")}, wantErr: proto.BUSY},
		{name: "cua vs agent desktop (alternate)", wants: []string{"desktop:cua"}, holdings: []Holding{hold("l1", "mac1", "t1", "desktop:agent-desktop")}, wantErr: proto.BUSY},
		{name: "agent desktop vs cua (alternate)", wants: []string{"desktop:agent-desktop"}, holdings: []Holding{hold("l1", "mac1", "t1", "desktop:cua")}, wantErr: proto.BUSY},
		{name: "cua vs browser", wants: []string{"desktop:cua"}, holdings: []Holding{hold("l1", "mac1", "t1", "browser:webbridge:work")}, wantErr: proto.BUSY},
		{name: "browser vs cua", wants: []string{"browser:webbridge:work"}, holdings: []Holding{hold("l1", "mac1", "t1", "desktop:cua")}, wantErr: proto.BUSY},
		{name: "cua vs echo", wants: []string{"desktop:cua"}, holdings: []Holding{hold("l1", "mac1", "t1", "echo")}, wantErr: proto.BUSY},
		{name: "echo vs cua", wants: []string{"echo"}, holdings: []Holding{hold("l1", "mac1", "t1", "desktop:cua")}, wantErr: proto.BUSY},
		{name: "desktop vs browser", wants: []string{"desktop:agent-desktop"}, holdings: []Holding{hold("l1", "mac1", "t1", "browser:webbridge:work")}, wantErr: proto.BUSY},
		{name: "browser vs desktop", wants: []string{"browser:webbridge:work"}, holdings: []Holding{hold("l1", "mac1", "t1", "desktop:agent-desktop")}, wantErr: proto.BUSY},
		{name: "same browser profile", wants: []string{"browser:webbridge:work"}, holdings: []Holding{hold("l1", "mac1", "t1", "browser:webbridge:work")}, wantErr: proto.BUSY},
		{name: "different browser profiles parallel", wants: []string{"browser:webbridge:work"}, holdings: []Holding{hold("l1", "mac1", "t1", "browser:webbridge:personal")}},
		{name: "same adapter resource", wants: []string{"echo"}, holdings: []Holding{hold("l1", "mac1", "t1", "echo")}, wantErr: proto.BUSY},
		{name: "adapter resource vs browser parallel", wants: []string{"echo"}, holdings: []Holding{hold("l1", "mac1", "t1", "browser:webbridge:work")}},
		{name: "other device unaffected", wants: []string{"desktop:agent-desktop"}, holdings: []Holding{hold("l1", "mac2", "t1", "desktop:agent-desktop")}},
		{name: "released resource not blocking", wants: []string{"desktop:agent-desktop"}, holdings: []Holding{hold("l1", "mac1", "t1")}},
		{name: "quarantined desktop blocks browser", wants: []string{"browser:webbridge:work"}, states: []ResourceState{{Device: "mac1", Resource: "desktop:agent-desktop", State: StateQuarantined}}, wantErr: proto.DEVICE_UNAVAILABLE},
		{name: "quarantined cua blocks browser", wants: []string{"browser:webbridge:work"}, states: []ResourceState{{Device: "mac1", Resource: "desktop:cua", State: StateQuarantined}}, wantErr: proto.DEVICE_UNAVAILABLE},
		{name: "quarantined agent desktop blocks cua", wants: []string{"desktop:cua"}, states: []ResourceState{{Device: "mac1", Resource: "desktop:agent-desktop", State: StateQuarantined}}, wantErr: proto.DEVICE_UNAVAILABLE},
		{name: "draining desktop blocks browser with BUSY", wants: []string{"browser:webbridge:work"}, states: []ResourceState{{Device: "mac1", Resource: "desktop:agent-desktop", State: StateDraining}}, wantErr: proto.BUSY},
		{name: "draining cua blocks browser with BUSY", wants: []string{"browser:webbridge:work"}, states: []ResourceState{{Device: "mac1", Resource: "desktop:cua", State: StateDraining}}, wantErr: proto.BUSY},
		{name: "draining cua blocks agent desktop with BUSY", wants: []string{"desktop:agent-desktop"}, states: []ResourceState{{Device: "mac1", Resource: "desktop:cua", State: StateDraining}}, wantErr: proto.BUSY},
		{name: "quarantined browser blocks desktop", wants: []string{"desktop:agent-desktop"}, states: []ResourceState{{Device: "mac1", Resource: "browser:webbridge:work", State: StateQuarantined}}, wantErr: proto.DEVICE_UNAVAILABLE},
		{name: "draining browser blocks same browser with BUSY", wants: []string{"browser:webbridge:work"}, states: []ResourceState{{Device: "mac1", Resource: "browser:webbridge:work", State: StateDraining}}, wantErr: proto.BUSY},
		{name: "draining resource itself queues with BUSY", wants: []string{"echo"}, states: []ResourceState{{Device: "mac1", Resource: "echo", State: StateDraining}}, wantErr: proto.BUSY},
		{name: "quarantined beats draining on mixed mutex", wants: []string{"desktop:agent-desktop"}, states: []ResourceState{{Device: "mac1", Resource: "echo", State: StateDraining}, {Device: "mac1", Resource: "browser:webbridge:work", State: StateQuarantined}}, wantErr: proto.DEVICE_UNAVAILABLE},
		{name: "quarantined browser does not block sibling profile", wants: []string{"browser:webbridge:personal"}, states: []ResourceState{{Device: "mac1", Resource: "browser:webbridge:work", State: StateQuarantined}}},
		{name: "tool_unavailable blocks only itself", wants: []string{"desktop:agent-desktop"}, states: []ResourceState{{Device: "mac1", Resource: "browser:webbridge:work", State: StateToolUnavail}}},
		{name: "tool_unavailable blocks own resource", wants: []string{"browser:webbridge:work"}, states: []ResourceState{{Device: "mac1", Resource: "browser:webbridge:work", State: StateToolUnavail}}, wantErr: proto.DEVICE_UNAVAILABLE},
		{name: "state on other device ignored", wants: []string{"browser:webbridge:work"}, states: []ResourceState{{Device: "mac2", Resource: "desktop:agent-desktop", State: StateQuarantined}}},
		{name: "state unavailable beats busy", wants: []string{"desktop:agent-desktop", "browser:webbridge:work"}, holdings: []Holding{hold("l1", "mac1", "t1", "desktop:agent-desktop")}, states: []ResourceState{{Device: "mac1", Resource: "browser:webbridge:work", State: StateQuarantined}}, wantErr: proto.DEVICE_UNAVAILABLE},
		{name: "all-or-nothing busy on second resource", wants: []string{"echo", "desktop:agent-desktop"}, holdings: []Holding{hold("l1", "mac1", "t1", "desktop:agent-desktop")}, wantErr: proto.BUSY},
		{name: "multi-resource free grant", wants: []string{"desktop:agent-desktop", "browser:webbridge:work", "echo"}},
		{name: "multi-resource vs multi-resource", wants: []string{"desktop:agent-desktop", "browser:webbridge:work"}, holdings: []Holding{hold("l1", "mac1", "t1", "desktop:agent-desktop", "browser:webbridge:work")}, wantErr: proto.BUSY},
		{name: "duplicate wants rejected", wants: []string{"echo", "echo"}, wantErr: proto.BAD_REQUEST},
		{name: "empty wants rejected", wants: nil, wantErr: proto.BAD_REQUEST},
		{name: "desktop vs desktop:cua", wants: []string{"desktop:cua"}, holdings: []Holding{hold("l1", "mac1", "t1", "desktop:agent-desktop")}, wantErr: proto.BUSY},
		{name: "desktop:cua vs desktop", wants: []string{"desktop:agent-desktop"}, holdings: []Holding{hold("l1", "mac1", "t1", "desktop:cua")}, wantErr: proto.BUSY},
		{name: "desktop:cua vs browser", wants: []string{"desktop:cua"}, holdings: []Holding{hold("l1", "mac1", "t1", "browser:webbridge:work")}, wantErr: proto.BUSY},
		{name: "browser vs desktop:cua", wants: []string{"browser:webbridge:work"}, holdings: []Holding{hold("l1", "mac1", "t1", "desktop:cua")}, wantErr: proto.BUSY},
		{name: "desktop:cua vs echo", wants: []string{"echo"}, holdings: []Holding{hold("l1", "mac1", "t1", "desktop:cua")}, wantErr: proto.BUSY},
		{name: "quarantined desktop:cua blocks browser", wants: []string{"browser:webbridge:work"}, states: []ResourceState{{Device: "mac1", Resource: "desktop:cua", State: StateQuarantined}}, wantErr: proto.DEVICE_UNAVAILABLE},
		{name: "draining desktop:cua blocks desktop with BUSY", wants: []string{"desktop:agent-desktop"}, states: []ResourceState{{Device: "mac1", Resource: "desktop:cua", State: StateDraining}}, wantErr: proto.BUSY},
		{name: "quarantined desktop blocks desktop:cua", wants: []string{"desktop:cua"}, states: []ResourceState{{Device: "mac1", Resource: "desktop:agent-desktop", State: StateQuarantined}}, wantErr: proto.DEVICE_UNAVAILABLE},
		{name: "tool_unavailable desktop:cua does not block desktop", wants: []string{"desktop:agent-desktop"}, states: []ResourceState{{Device: "mac1", Resource: "desktop:cua", State: StateToolUnavail}}},
		{name: "tool_unavailable desktop:cua blocks itself", wants: []string{"desktop:cua"}, states: []ResourceState{{Device: "mac1", Resource: "desktop:cua", State: StateToolUnavail}}, wantErr: proto.DEVICE_UNAVAILABLE},
		{name: "webbridge and ego same profile parallel", wants: []string{"browser:webbridge:work"}, holdings: []Holding{hold("l1", "mac1", "t1", "browser:ego:work")}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := CheckAcquire("mac1", tc.wants, tc.holdings, tc.states)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("want grant, got %v", err)
				}
				return
			}
			if !proto.Is(err, tc.wantErr) {
				t.Fatalf("want %s, got %v", tc.wantErr, err)
			}
		})
	}
}

func TestAcquireActorlessQuarantineKeepsOnlyOriginalResourceBlocked(t *testing.T) {
	const browser = "browser:webbridge:work"
	const desktop = "desktop:agent-desktop"
	const device = "mac1"
	states := []ResourceState{{Device: device, Resource: browser, State: StateQuarantined, LeaseID: "l_browser", ActorAbsent: true}}
	held := []Holding{{LeaseID: "l_browser", Device: device, Resources: []string{browser}}}
	if err := CheckAcquire(device, []string{desktop}, held, states); err != nil {
		t.Fatalf("actorless quarantine still blocks desktop: %v", err)
	}
	if err := CheckAcquire(device, []string{browser}, held, states); !proto.Is(err, proto.DEVICE_UNAVAILABLE) {
		t.Fatalf("actorless quarantine should still block its own resource, got %v", err)
	}
	held[0].LeaseID = "l_other"
	if err := CheckAcquire(device, []string{desktop}, held, states); !proto.Is(err, proto.BUSY) {
		t.Fatalf("actorless quarantine must not waive occupancy of an unrelated lease, got %v", err)
	}
	states[0].Resource = desktop
	if err := CheckAcquire(device, []string{browser}, nil, states); !proto.Is(err, proto.DEVICE_UNAVAILABLE) {
		t.Fatalf("quarantined desktop must always block browser, got %v", err)
	}
}

func TestIsMobile(t *testing.T) {
	cases := []struct {
		resource string
		want     bool
	}{
		{resource: "ios-sim", want: true},
		{resource: "android-emu", want: true},
		{resource: "android-phone", want: true},
		{resource: "ios-sim:target-1", want: true},
		{resource: "android-emu:emulator_2", want: true},
		{resource: "android-phone:usb-3", want: true},
		{resource: "ios-sim:"},
		{resource: "android-emu: target"},
		{resource: "android-phone:target:extra"},
		{resource: "ios-simulator:target"},
		{resource: "desktop:cua"},
	}
	for _, tc := range cases {
		t.Run(tc.resource, func(t *testing.T) {
			if got := IsMobile(tc.resource); got != tc.want {
				t.Fatalf("IsMobile(%q)=%t want %t", tc.resource, got, tc.want)
			}
		})
	}
}

func TestDesktopOnlyAllows(t *testing.T) {
	cases := []struct {
		resource string
		want     bool
	}{
		{resource: "browser:webbridge:work", want: true},
		{resource: "desktop:cua", want: true},
		{resource: ResourceDesktop},
		// exec/fs 是 headless 资源，DesktopOnly 下仍可用（#313）。
		{resource: "exec", want: true},
		{resource: ResourceFS, want: true},
		{resource: "echo"},
		{resource: "ios-sim", want: true},
		{resource: "android-emu", want: true},
		{resource: "android-phone", want: true},
		{resource: "ios-sim:target-1", want: true},
		{resource: "android-emu:target-2", want: true},
		{resource: "android-phone:target-3", want: true},
		{resource: "ios-sim:"},
		{resource: "android-emu: target"},
		{resource: "android-phone:target:extra"},
	}
	for _, tc := range cases {
		t.Run(tc.resource, func(t *testing.T) {
			if got := DesktopOnlyAllows(tc.resource); got != tc.want {
				t.Fatalf("DesktopOnlyAllows(%q)=%t want %t", tc.resource, got, tc.want)
			}
		})
	}
}

// IsHeadlessCapable 只对 exec/fs 为真：不依赖屏幕与桌面会话的资源。
// 改坏 IsHeadlessCapable 的资源集合（如把 desktop 或 browser 加进来）会红。
func TestIsHeadlessCapable(t *testing.T) {
	cases := []struct {
		resource string
		want     bool
	}{
		{resource: "exec", want: true},
		{resource: ResourceFS, want: true},
		{resource: ResourceDesktop},
		{resource: "desktop:cua"},
		{resource: "browser:webbridge:work"},
		{resource: "echo"},
		{resource: "ios-sim"},
		{resource: ""},
	}
	for _, tc := range cases {
		t.Run(tc.resource, func(t *testing.T) {
			if got := IsHeadlessCapable(tc.resource); got != tc.want {
				t.Fatalf("IsHeadlessCapable(%q)=%t want %t", tc.resource, got, tc.want)
			}
		})
	}
}

func TestValidateResource(t *testing.T) {
	ok := []string{"desktop", "desktop:agent-desktop", "desktop:cua", "browser:work", "browser:webbridge:work", "browser:ego:work", "echo", "webbridge"}
	bad := []string{"", " browser:webbridge:work", "browser:", "foo:bar", ":", "desktop:", "desktop:foo:bar", "desktop: cua"}
	for _, r := range ok {
		if err := ValidateResource(r); err != nil {
			t.Fatalf("%q want ok, got %v", r, err)
		}
	}
	for _, r := range bad {
		if err := ValidateResource(r); !proto.Is(err, proto.BAD_REQUEST) {
			t.Fatalf("%q want BAD_REQUEST, got %v", r, err)
		}
	}
}

func TestCompanionResourcesNeverConflict(t *testing.T) {
	if !IsCompanion(ResourceFS) || IsCompanion("echo") || IsCompanion("fs:other") {
		t.Fatalf("IsCompanion mismatch for ResourceFS=%q", ResourceFS)
	}
	for _, held := range []string{"fs", "browser:webbridge:p1", "desktop:agent-desktop", "echo"} {
		for _, want := range []string{"fs", "browser:webbridge:p2", "desktop:agent-desktop", "echo"} {
			if want == "fs" || held == "fs" {
				if Conflicts(want, held) {
					t.Errorf("companion must not conflict: want=%q held=%q", want, held)
				}
			}
		}
	}
	if !Conflicts("echo", "echo") || !Conflicts("desktop:agent-desktop", "echo") {
		t.Fatal("ordinary same-resource and desktop conflicts must remain")
	}
	holdings := []Holding{hold("l1", "mac1", "t1", "browser:webbridge:p1", ResourceFS)}
	if err := CheckAcquire("mac1", []string{"browser:webbridge:p2", ResourceFS}, holdings, nil); err != nil {
		t.Fatalf("parallel browser + fs acquisition blocked: %v", err)
	}
	states := []ResourceState{{Device: "mac1", Resource: ResourceFS, State: StateQuarantined}}
	if err := CheckAcquire("mac1", []string{ResourceFS}, nil, states); err != nil {
		t.Fatalf("stale companion quarantine must not block acquisition: %v", err)
	}
}

func TestFairnessBlocked(t *testing.T) {
	queuedDesktop := [][]string{{"desktop:agent-desktop"}}
	queuedBrowser := [][]string{{"browser:webbridge:work"}}
	if !FairnessBlocked([]string{"browser:webbridge:work"}, queuedDesktop) {
		t.Fatal("browser must not jump queued desktop")
	}
	if FairnessBlocked([]string{"desktop:agent-desktop"}, queuedDesktop) {
		t.Fatal("desktop request never fairness-blocked")
	}
	if FairnessBlocked([]string{"browser:webbridge:work"}, queuedBrowser) {
		t.Fatal("browser behind browser needs no fairness block")
	}
	if !FairnessBlocked([]string{"browser:webbridge:work"}, [][]string{{"echo"}, {"desktop:agent-desktop"}}) {
		t.Fatal("desktop queued after other entries still blocks browsers")
	}
	if FairnessBlocked([]string{"desktop:agent-desktop", "browser:webbridge:work"}, queuedDesktop) {
		t.Fatal("desktop-carrying request never fairness-blocked")
	}
	// 可达场景：X 持 browser:webbridge:work，Y 因桌面被 X 阻塞而排队，
	// Z 申请空闲且不冲突的 browser:webbridge:personal——必须被拦下不插队。
	if !FairnessBlocked([]string{"browser:webbridge:personal"}, queuedDesktop) {
		t.Fatal("free sibling profile must not jump queued desktop")
	}
	queuedCua := [][]string{{"desktop:cua"}}
	if !FairnessBlocked([]string{"browser:webbridge:work"}, queuedCua) {
		t.Fatal("browser must not jump queued desktop:cua")
	}
	if FairnessBlocked([]string{"desktop:cua"}, queuedDesktop) {
		t.Fatal("desktop:cua request never fairness-blocked")
	}
	if FairnessBlocked([]string{"desktop:agent-desktop"}, queuedCua) {
		t.Fatal("desktop request never fairness-blocked by queued desktop:cua")
	}
}

func TestAcquireConstruction(t *testing.T) {
	l := Acquire(base, "l1", "mac1", "tok1", []string{"desktop:agent-desktop", "browser:webbridge:work"}, 0)
	if l.TTL != DefaultTTL {
		t.Fatalf("default ttl=%v", l.TTL)
	}
	if l.ExpiresAt != base.Add(DefaultTTL) {
		t.Fatalf("expires=%v", l.ExpiresAt)
	}
	if got := ActiveResources(l); len(got) != 2 || got[0] != "desktop:agent-desktop" || got[1] != "browser:webbridge:work" {
		t.Fatalf("active=%v", got)
	}
	big := Acquire(base, "l2", "mac1", "tok1", []string{"echo"}, 24*time.Hour)
	if big.TTL != HardCap {
		t.Fatalf("ttl clamp=%v", big.TTL)
	}
}

func TestCheckUsableAndRenew(t *testing.T) {
	l := Acquire(base, "l1", "mac1", "tok1", []string{"desktop:agent-desktop"}, time.Minute)
	if err := CheckUsable(base.Add(30*time.Second), l); err != nil {
		t.Fatalf("usable lease rejected: %v", err)
	}
	if !proto.Is(CheckUsable(base.Add(2*time.Minute), l), proto.LEASE_EXPIRED) {
		t.Fatal("expired lease must be LEASE_EXPIRED")
	}
	rel := Release(base, l)
	if !proto.Is(CheckUsable(base, rel), proto.LEASE_EXPIRED) {
		t.Fatal("released lease must be LEASE_EXPIRED")
	}
	pending := MarkReclaimPending(base, l, ReclaimOffline)
	if !proto.Is(CheckUsable(base, pending), proto.LEASE_EXPIRED) {
		t.Fatal("pending-reclaim lease must be LEASE_EXPIRED")
	}

	r, err := Renew(base.Add(30*time.Second), l, 5*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if r.ExpiresAt != base.Add(30*time.Second+5*time.Minute) {
		t.Fatalf("renewed expires=%v", r.ExpiresAt)
	}
	if r.TTL != l.TTL {
		t.Fatalf("renew must not rewrite lease ttl: got %v want %v", r.TTL, l.TTL)
	}

	// 硬上限：总寿命从创建时刻起 4 小时。
	longLived := Acquire(base, "l2", "mac1", "tok1", []string{"echo"}, HardCap)
	r2, err := Renew(base.Add(HardCap-time.Minute), longLived, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if r2.ExpiresAt != base.Add(HardCap) {
		t.Fatalf("hard cap expires=%v want %v", r2.ExpiresAt, base.Add(HardCap))
	}
	if _, err := Renew(base.Add(2*time.Minute), longLived, 0); err != nil {
		t.Fatalf("mid-life default renew: %v", err)
	}
	if _, err := Renew(base.Add(2*time.Minute), longLived, -1); err != nil {
		t.Fatalf("non-positive ttl falls back to lease ttl: %v", err)
	}
}

// TestRenewImplicitNeverPullsExpiryBack 锁死 #500：未指定 ttl 的隐式续期（工具
// 调用、无参 renew、只加资源的 extend）到期点取「原到期」与「now+基准 TTL」的
// 较晚者，不得把持有者刚显式延长的租约拉回 now+基准 TTL；显式 ttl（含更短）
// 照指定值；两者都不越过创建起 4 小时硬上限。把 Renew 改回无条件写 now+ttl，
// implicit 两行变红；去掉上限钳制，hard cap 两行变红。
func TestRenewImplicitNeverPullsExpiryBack(t *testing.T) {
	l := Acquire(base, "l1", "mac1", "tok1", []string{"echo"}, 0)
	// T0+1m 显式续 1 小时：到期点 E=T0+61m，基准 TTL 仍是 15 分钟。
	extended, err := Renew(base.Add(time.Minute), l, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	e := base.Add(61 * time.Minute)
	// T0+1m 显式续 3h55m：到期点 T0+3h56m，逼近硬上限。
	nearCap, err := Renew(base.Add(time.Minute), l, 235*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name string
		l    *Lease
		now  time.Time
		ttl  time.Duration
		want time.Time
	}{
		{name: "implicit keeps explicitly extended expiry", l: extended, now: base.Add(2 * time.Minute), want: e},
		{name: "negative ttl is implicit", l: extended, now: base.Add(2 * time.Minute), ttl: -time.Minute, want: e},
		{name: "implicit extends when baseline reaches further", l: extended, now: e, want: e.Add(DefaultTTL)},
		{name: "explicit shorter ttl shrinks", l: extended, now: base.Add(2 * time.Minute), ttl: 5 * time.Minute, want: base.Add(7 * time.Minute)},
		{name: "explicit longer ttl extends", l: extended, now: base.Add(2 * time.Minute), ttl: 2 * time.Hour, want: base.Add(122 * time.Minute)},
		{name: "implicit does not cross hard cap", l: nearCap, now: base.Add(230 * time.Minute), want: base.Add(HardCap)},
		{name: "explicit does not cross hard cap", l: nearCap, now: base.Add(230 * time.Minute), ttl: time.Hour, want: base.Add(HardCap)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r, err := Renew(tc.now, tc.l, tc.ttl)
			if err != nil {
				t.Fatal(err)
			}
			if !r.ExpiresAt.Equal(tc.want) {
				t.Fatalf("expires=%v want %v", r.ExpiresAt, tc.want)
			}
			if r.TTL != tc.l.TTL {
				t.Fatalf("renew rewrote baseline ttl: %v want %v", r.TTL, tc.l.TTL)
			}
		})
	}
}

func TestReleaseResource(t *testing.T) {
	l := Acquire(base, "l1", "mac1", "tok1", []string{"desktop:agent-desktop", "browser:webbridge:work"}, time.Minute)
	out, done, err := ReleaseResource(base.Add(time.Second), l, "desktop:agent-desktop")
	if err != nil || done {
		t.Fatalf("partial release err=%v done=%v", err, done)
	}
	if got := ActiveResources(out); len(got) != 1 || got[0] != "browser:webbridge:work" {
		t.Fatalf("active after partial=%v", got)
	}
	if out.ReleasedAt != nil {
		t.Fatal("partial release must not end lease")
	}
	if out.Resources[0].HolderReleasedAt == nil || out.Resources[0].ReleasedAt != nil {
		t.Fatal("partial release must record holder relinquishment without releasing occupancy")
	}
	if _, _, err := ReleaseResource(base, out, "echo"); !proto.Is(err, proto.NOT_FOUND) {
		t.Fatalf("unknown resource=%v", err)
	}
	again, done, err := ReleaseResource(base.Add(2*time.Second), out, "desktop:agent-desktop")
	if err != nil || done || !again.Resources[0].HolderReleasedAt.Equal(base.Add(time.Second)) {
		t.Fatalf("double release must preserve first release time and keep lease active: done=%v err=%v", done, err)
	}
	full, done, err := ReleaseResource(base.Add(2*time.Second), out, "browser:webbridge:work")
	if err != nil || !done {
		t.Fatalf("final release err=%v done=%v", err, done)
	}
	if full.ReleasedAt == nil {
		t.Fatal("final release must stamp released_at")
	}
}

func TestMarkExpired(t *testing.T) {
	l := Acquire(base, "l1", "mac1", "tok1", []string{"desktop:agent-desktop"}, time.Minute)
	if _, changed := MarkExpired(base.Add(30*time.Second), l); changed {
		t.Fatal("unexpired lease must not be marked")
	}
	m, changed := MarkExpired(base.Add(2*time.Minute), l)
	if !changed || m.ReclaimPendingAt == nil || m.ReclaimReason != ReclaimExpired {
		t.Fatalf("changed=%v reason=%q", changed, m.ReclaimReason)
	}
	m2, changed := MarkExpired(base.Add(3*time.Minute), m)
	if changed || m2.ReclaimReason != ReclaimExpired {
		t.Fatal("mark must be idempotent")
	}
}

func TestMarkReclaimPendingKeepsFirstReason(t *testing.T) {
	l := Acquire(base, "l1", "mac1", "tok1", []string{"desktop:agent-desktop"}, time.Minute)
	off := MarkReclaimPending(base.Add(time.Second), l, ReclaimOffline)
	if off.ReleasedAt == nil || off.ReclaimPendingAt == nil || off.ReclaimReason != ReclaimOffline {
		t.Fatalf("offline release=%+v", off)
	}
	again := MarkReclaimPending(base.Add(2*time.Second), off, ReclaimExpired)
	if again.ReclaimReason != ReclaimOffline {
		t.Fatalf("reason overwritten: %q", again.ReclaimReason)
	}
	// 放手后持有者不能使用，但原资源行仍未解除占用。
	if got := ActiveResources(again); len(got) != 0 {
		t.Fatalf("pending lease must not expose holder resources, got %v", got)
	}
	if len(again.Resources) != 1 || again.Resources[0].Name != "desktop:agent-desktop" || again.Resources[0].ReleasedAt != nil {
		t.Fatalf("pending lease must keep occupancy, got %+v", again.Resources)
	}
}

func TestRecover(t *testing.T) {
	created := base
	l := Acquire(created, "l1", "mac1", "tok1", []string{"desktop:agent-desktop"}, time.Hour)
	// expiry = created+1h; alive at created+40min; restart at created+50min → remaining 20min
	alive := created.Add(40 * time.Minute)
	now := created.Add(50 * time.Minute)
	r, changed := Recover(now, alive, l)
	if !changed {
		t.Fatal("lease must be extended")
	}
	if r.ExpiresAt != now.Add(20*time.Minute) {
		t.Fatalf("expires=%v want %v", r.ExpiresAt, now.Add(20*time.Minute))
	}

	// 不少于 60 秒：剩余只剩 10 秒也要补到 60 秒。
	short := Acquire(created, "l2", "mac1", "tok1", []string{"echo"}, time.Minute)
	r2, changed := Recover(created.Add(59*time.Second+50*time.Second), created.Add(50*time.Second), short)
	if !changed {
		t.Fatal("short lease must be extended")
	}
	if got := r2.ExpiresAt.Sub(r2.CreatedAt.Add(59*time.Second + 50*time.Second)); got != MinRecoverRemaining {
		t.Fatalf("min remaining=%v want %v", got, MinRecoverRemaining)
	}

	// 硬上限含顺延。
	long := Acquire(created, "l3", "mac1", "tok1", []string{"echo"}, HardCap)
	r3, changed := Recover(created.Add(10*time.Minute), created.Add(5*time.Minute), long)
	if !changed {
		t.Fatal("long lease must change")
	}
	if r3.ExpiresAt != created.Add(HardCap) {
		t.Fatalf("capped expires=%v want %v", r3.ExpiresAt, created.Add(HardCap))
	}

	// 上限吃光剩余时间 → 不复活。
	lastBreath := Acquire(created, "l4", "mac1", "tok1", []string{"echo"}, HardCap)
	if _, changed := Recover(created.Add(HardCap+time.Hour), created.Add(HardCap-time.Second), lastBreath); changed {
		t.Fatal("hard-cap exhausted lease must stay expired")
	}

	// 已过期（剩余 <= 0）不复活。
	if _, changed := Recover(created.Add(2*time.Hour), created.Add(2*time.Hour), l); changed {
		t.Fatal("non-positive remaining must not extend")
	}

	// 待回收不参与恢复（标记时刻在过期之后、恢复询问之前）。
	pending, _ := MarkExpired(created.Add(61*time.Minute), l)
	if _, changed := Recover(created.Add(70*time.Minute), created.Add(40*time.Minute), pending); changed {
		t.Fatal("pending-reclaim lease must not participate in recovery")
	}

	// 已归还不参与恢复。
	rel := Release(created.Add(time.Minute), l)
	if _, changed := Recover(now, alive, rel); changed {
		t.Fatal("released lease must not participate in recovery")
	}
}

func TestDeclarationMatchesBackendTemplates(t *testing.T) {
	cases := []struct {
		declared, resource string
		want               bool
	}{
		{declared: "desktop:agent-desktop", resource: "desktop:agent-desktop", want: true},
		{declared: "desktop:agent-desktop", resource: "desktop", want: false},
		{declared: "desktop:cua", resource: "desktop:cua", want: true},
		{declared: "browser:webbridge:*", resource: "browser:webbridge:work", want: true},
		{declared: "browser:webbridge:*", resource: "browser:webbridge:work#2", want: true},
		{declared: "browser:webbridge:*", resource: "browser:work", want: false},
		{declared: "browser:webbridge:*", resource: "browser:ego:work", want: false},
		{declared: "browser:webbridge:*", resource: "browser:webbridge:", want: false},
		{declared: "browser:ego:*", resource: "browser:ego:work", want: true},
		{declared: "browser:ego:*", resource: "browser:webbridge:work", want: false},
		{declared: "echo", resource: "echo", want: true},
	}
	for _, tc := range cases {
		if got := DeclarationMatches(tc.declared, tc.resource); got != tc.want {
			t.Errorf("DeclarationMatches(%q, %q)=%v want %v", tc.declared, tc.resource, got, tc.want)
		}
	}
}

func TestIsDesktopRejectsBareName(t *testing.T) {
	if IsDesktop("desktop") {
		t.Fatal("old name desktop must not classify as desktop")
	}
	if !IsDesktop("desktop:agent-desktop") || !IsDesktop("desktop:cua") {
		t.Fatal("desktop:<backend> must classify as desktop")
	}
	if IsBrowser("desktop:agent-desktop") || !IsBrowser("browser:webbridge:work") || !IsBrowser("browser:ego:work#2") {
		t.Fatal("browser:<backend>:<profile> classification")
	}
}
