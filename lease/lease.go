package lease

import (
	"fmt"
	"strings"
	"time"

	"github.com/zlxlabs/agent-remote-use/proto"
)

const (
	DefaultTTL          = 15 * time.Minute
	HardCap             = 4 * time.Hour
	MinRecoverRemaining = 60 * time.Second

	ResourceDesktop = "desktop:agent-desktop"
	ResourceFS      = "fs"
	desktopPrefix   = "desktop:"
	browserPrefix   = "browser:"

	ReclaimExpired = proto.ReclaimExpired
	ReclaimOffline = "release_offline"
)

// 资源状态（设计「状态分两层」资源层）。网关只消费这些值做互斥延续与可授判定。
// tool_unavailable 由 gateway/resource_readiness.go 在清洁已证明但工具未就绪
// 时写入，并由就绪帧在 available 与 tool_unavailable 之间切换。
const (
	StateAvailable   = "available"
	StateLeased      = "leased"
	StateDraining    = "draining"
	StateQuarantined = "quarantined"
	StateToolUnavail = "tool_unavailable"
)

type ResourceHeld struct {
	Name             string
	HolderReleasedAt *time.Time
	ReleasedAt       *time.Time // 清理解除占用的时间，不是持有者放手的时间。
	ReclaimReason    string     // 部分归还/资源丢失的回收原因。
	// ReclaimFailedAt 非空是伴随资源的回收失败终态（租约级，0409）：占用
	// 保留到 admin clear 重清验证通过。独占资源的失败终态在设备级
	// resource_states，不落这两个字段。
	ReclaimFailedAt *time.Time
	ReclaimError    string
}

type Lease struct {
	ID            string
	Device        string
	HolderTokenID string
	// HolderKeyHash 是持有凭证 secret 的哈希（网关侧 #215）；空表示旧租约，
	// 持有者操作一律拒绝。HolderLabel 是排查用标签，不参与鉴权。
	HolderKeyHash string
	HolderLabel   string
	TTL           time.Duration
	CreatedAt     time.Time
	ExpiresAt     time.Time
	ReleasedAt    *time.Time
	// ReclaimPendingAt 非空表示租约已结束但设备侧清理未完成，互斥继续生效。
	ReclaimPendingAt *time.Time
	ReclaimReason    string
	Resources        []ResourceHeld
}

// Holding 是另一个持有者在某台设备上仍然占有的资源集合，供互斥判定使用。
type Holding struct {
	LeaseID   string
	Holder    string
	Device    string
	Resources []string
	// HolderLabel 与 ExpiresAt 供 BUSY 消息展示持有者标签与到期时间
	//（#215；标签可能为空——旧租约或未记标签）。
	HolderLabel string
	ExpiresAt   time.Time
}

type ResourceState struct {
	Device      string
	Resource    string
	State       string
	LeaseID     string
	ActorAbsent bool
}

// IsCompanion 报告资源是否为伴随资源；伴随资源不参与设备级互斥。
func IsCompanion(resource string) bool { return resource == ResourceFS }

// IsDesktop 对 desktop:<后端> 为真（含默认的 desktop:agent-desktop），互斥/防饿死/排队把桌面类一视同仁。
// 旧名 desktop 不再当作桌面资源。
func IsDesktop(r string) bool {
	return r == ResourceDesktop || desktopBackend(r) != ""
}

// resourceBackend 返回 <prefix>:<后端> 的后缀名。后缀规则与无冒号资源名一致：
// 非空、无首尾空白、不含冒号；不合规则返回空串。
func resourceBackend(r, prefix string) string {
	if !strings.HasPrefix(r, prefix+":") {
		return ""
	}
	suffix := r[len(prefix)+1:]
	if suffix == "" || strings.TrimSpace(suffix) != suffix || strings.Contains(suffix, ":") {
		return ""
	}
	return suffix
}

func desktopBackend(r string) string {
	return resourceBackend(r, strings.TrimSuffix(desktopPrefix, ":"))
}

// IsMobile 报告资源是否为 iOS 模拟器、安卓模拟器或安卓手机；允许带一个
// 非空、无首尾空白且不含冒号的目标后缀，与 desktop:<后端> 使用同一规则。
func IsMobile(r string) bool {
	for _, resource := range []string{"ios-sim", "android-emu", "android-phone"} {
		if r == resource || resourceBackend(r, resource) != "" {
			return true
		}
	}
	return false
}

// IsHeadlessCapable 报告资源是否不依赖桌面会话与屏幕状态：exec 与 fs 在
// 锁屏、桌面探活失败、会话不可用（Session 0/SSH）时仍可授予与执行；
// offline/disabled 是设备级故障，不在此列（#313）。
func IsHeadlessCapable(resource string) bool {
	return resource == "exec" || resource == ResourceFS
}

// DesktopOnlyAllows 报告 agent-desktop 单独探活失败时仍可用的独立资源：
// 浏览器、其它桌面后端、手机，以及 headless 资源（exec/fs，#313）。
func DesktopOnlyAllows(resource string) bool {
	return IsHeadlessCapable(resource) || IsBrowser(resource) || (IsDesktop(resource) && resource != ResourceDesktop) || IsMobile(resource)
}

func IsBrowser(r string) bool {
	return strings.HasPrefix(r, browserPrefix) && len(r) > len(browserPrefix)
}

// ValidateResource 校验单个资源名：desktop:<后端>、browser:<backend>:<profile>、无冒号的适配器资源。
// 旧名 desktop、browser:<profile> 仍能通过格式校验（前者无冒号、后者带 browser: 前缀），
// 由声明/白名单路径 fail fast，不做映射。
func ValidateResource(r string) error {
	if r == "" || strings.TrimSpace(r) != r {
		return proto.NewError(proto.BAD_REQUEST, "invalid resource name")
	}
	if IsBrowser(r) || IsDesktop(r) || !strings.Contains(r, ":") {
		return nil
	}
	return proto.NewError(proto.BAD_REQUEST, "invalid resource name")
}

// DeclarationMatches 判断声明模板是否覆盖资源名。精确名匹配；形如 "<prefix>:*"
// 的模板匹配该前缀加上非空后缀的资源（网关与节点 hello/动作路由共用）。
func DeclarationMatches(declared, resource string) bool {
	if declared == resource {
		return true
	}
	base, ok := strings.CutSuffix(declared, "*")
	if !ok || !strings.HasSuffix(base, ":") {
		return false
	}
	return strings.HasPrefix(resource, base) && resource != base
}

// Conflicts 报告 want 与 held 是否不能由不同持有者在同一设备上同时持有。
// 同名资源唯一持有者；桌面与一切互斥；浏览器 profile 之间、其他资源之间可并行。
func Conflicts(want, held string) bool {
	if IsCompanion(want) || IsCompanion(held) {
		return false
	}
	if want == held {
		return true
	}
	if IsDesktop(want) || IsDesktop(held) {
		return true
	}
	return false
}

// StateBlocksResource 报告某资源状态是否不可排队地拒绝授予（需要管理员介入
// 或等待工具恢复）；draining 是回收中的过渡态，走 BUSY 可排队，不在此列。
func StateBlocksResource(state string) bool {
	switch state {
	case StateQuarantined, StateToolUnavail:
		return true
	}
	return false
}

func normalizeWants(wants []string) ([]string, error) {
	if len(wants) == 0 {
		return nil, proto.NewError(proto.BAD_REQUEST, "at least one resource required")
	}
	seen := make(map[string]bool, len(wants))
	out := make([]string, 0, len(wants))
	for _, w := range wants {
		if err := ValidateResource(w); err != nil {
			return nil, err
		}
		if seen[w] {
			return nil, proto.NewError(proto.BAD_REQUEST, "duplicate resource "+w)
		}
		seen[w] = true
		out = append(out, w)
	}
	return out, nil
}

// CheckAcquire 实现互斥矩阵与状态检查，全部通过返回 nil。
// 全拿或全不拿：任一资源不可授，整个申请失败，错误指明原因。
//   - 资源处于 quarantined/tool_unavailable → DEVICE_UNAVAILABLE（不可排队）
//   - 资源自身或与之互斥的资源处于 draining（回收中，含健康检查设备级失败的
//     draining）→ BUSY（可排队，回收完成后按到达顺序授予）
//   - 与之互斥且仍可能活动的隔离资源 → DEVICE_UNAVAILABLE（互斥延续）
//   - 与其他持有者冲突 → BUSY（可排队）
func CheckAcquire(device string, wants []string, holdings []Holding, states []ResourceState) error {
	wants, err := normalizeWants(wants)
	if err != nil {
		return err
	}
	statesByResource := make(map[string]ResourceState, len(states))
	for _, s := range states {
		if s.Device == device {
			statesByResource[s.Resource] = s
		}
	}
	for _, w := range wants {
		if st := statesByResource[w].State; !IsCompanion(w) && StateBlocksResource(st) {
			return proto.NewError(proto.DEVICE_UNAVAILABLE, "resource "+w+" is "+st)
		}
	}
	// A quarantine with no possible actor blocks its own resource above, but
	// neither the state nor its retained occupancy blocks other resources.
	var busyPhantom, deadPhantom []string
	selfOnly := make(map[string]string)
	for r, s := range statesByResource {
		switch s.State {
		case StateDraining:
			busyPhantom = append(busyPhantom, r)
		case StateQuarantined:
			if s.ActorAbsent && !IsDesktop(r) {
				selfOnly[r] = s.LeaseID
			} else {
				deadPhantom = append(deadPhantom, r)
			}
		}
	}
	for _, w := range wants {
		for _, p := range deadPhantom {
			if Conflicts(w, p) {
				return proto.NewError(proto.DEVICE_UNAVAILABLE, "resource "+p+" is quarantined")
			}
		}
	}
	for _, w := range wants {
		for _, p := range busyPhantom {
			if Conflicts(w, p) {
				return proto.NewError(proto.BUSY, "resource "+p+" is draining")
			}
		}
	}
	for _, h := range holdings {
		if h.Device != device {
			continue
		}
		for _, hr := range h.Resources {
			if owner := selfOnly[hr]; owner != "" && owner == h.LeaseID {
				continue
			}
			for _, w := range wants {
				if Conflicts(w, hr) {
					msg := "resource " + hr + " held by lease " + h.LeaseID
					if h.HolderLabel != "" {
						msg += fmt.Sprintf(" (holder=%s, expires_at=%s)", h.HolderLabel, h.ExpiresAt.Format(time.RFC3339))
					}
					return proto.NewError(proto.BUSY, msg)
				}
			}
		}
	}
	return nil
}

func WantsDesktop(resources []string) bool {
	for _, r := range resources {
		if IsDesktop(r) {
			return true
		}
	}
	return false
}

// FairnessBlocked 实现防饿死：设备上有更早的桌面请求在排队时，
// 不含桌面的申请不得立即授予（不插队）。
// 当前严格 FIFO pump（enqueue/release/hello 全部触发、队首不能授就不越位）
// 加上桌面互斥矩阵已结构性保证这条规则；本判定是把设计原文
// （「有桌面请求在排队时，新的浏览器申请不插队」）显式编码在授予入口，
// 防未来新增授予路径（如 MCP）绕过队列时丢掉这条约束。
func FairnessBlocked(wants []string, queuedWants [][]string) bool {
	if WantsDesktop(wants) {
		return false
	}
	for _, q := range queuedWants {
		if WantsDesktop(q) {
			return true
		}
	}
	return false
}

func ClampTTL(ttl time.Duration) time.Duration {
	if ttl <= 0 {
		return DefaultTTL
	}
	if ttl > HardCap {
		return HardCap
	}
	return ttl
}

func Acquire(now time.Time, id, device, holder string, wants []string, ttl time.Duration) *Lease {
	ttl = ClampTTL(ttl)
	resources := make([]ResourceHeld, 0, len(wants))
	for _, w := range wants {
		resources = append(resources, ResourceHeld{Name: w})
	}
	return &Lease{
		ID:            id,
		Device:        device,
		HolderTokenID: holder,
		TTL:           ttl,
		CreatedAt:     now,
		ExpiresAt:     now.Add(ttl),
		Resources:     resources,
	}
}

// ActiveResources 返回租约持有者仍可用的资源（不用于授予互斥）。
func ActiveResources(l *Lease) []string {
	if l.ReleasedAt != nil || l.ReclaimPendingAt != nil {
		return nil
	}
	var out []string
	for _, r := range l.Resources {
		if r.HolderReleasedAt == nil {
			out = append(out, r.Name)
		}
	}
	return out
}

// Expired 报告租约是否已过到期时间。
func Expired(now time.Time, l *Lease) bool {
	return l.ReleasedAt == nil && now.After(l.ExpiresAt)
}

// CheckUsable 是续期与调用的共用门槛：已归还、待回收、已过期的租约一律 LEASE_EXPIRED。
func CheckUsable(now time.Time, l *Lease) error {
	if l == nil {
		return proto.NewError(proto.NOT_FOUND, "lease not found")
	}
	if l.ReleasedAt != nil {
		return proto.NewError(proto.LEASE_EXPIRED, "lease released")
	}
	if l.ReclaimPendingAt != nil {
		return proto.NewError(proto.LEASE_EXPIRED, "lease pending reclaim")
	}
	if Expired(now, l) {
		return proto.NewError(proto.LEASE_EXPIRED, "lease expired")
	}
	return nil
}

// Renew 刷新到期时间，受创建时刻起 4 小时硬上限约束。显式 ttl（正数）按指定值
// （含比当前到期更短）；ttl 非正是隐式续期（工具调用、无参 renew、只加资源的
// extend），到期点取原到期与 now+租约基准 TTL 的较晚者，不把持有者刚显式延长
// 的租约往回拉（#500）。传入的 ttl 只影响本次到期时间，不改写租约自身 TTL。
func Renew(now time.Time, l *Lease, ttl time.Duration) (*Lease, error) {
	if err := CheckUsable(now, l); err != nil {
		return nil, err
	}
	out := *l
	if ttl > 0 {
		out.ExpiresAt = now.Add(ttl)
	} else if extended := now.Add(l.TTL); l.ExpiresAt.Before(extended) {
		out.ExpiresAt = extended
	}
	if cap := out.CreatedAt.Add(HardCap); out.ExpiresAt.After(cap) {
		out.ExpiresAt = cap
	}
	return &out, nil
}

// ReleaseResource 部分归还；最后一个资源归还时租约整体结束。
func ReleaseResource(now time.Time, l *Lease, resource string) (*Lease, bool, error) {
	if l == nil {
		return nil, false, proto.NewError(proto.NOT_FOUND, "lease not found")
	}
	if l.ReleasedAt != nil {
		return nil, false, proto.NewError(proto.LEASE_EXPIRED, "lease released")
	}
	out := *l
	out.Resources = make([]ResourceHeld, len(l.Resources))
	copy(out.Resources, l.Resources)
	found := false
	for i := range out.Resources {
		if out.Resources[i].Name == resource {
			if out.Resources[i].HolderReleasedAt != nil {
				return l, false, nil
			}
			t := now
			out.Resources[i].HolderReleasedAt = &t
			found = true
			break
		}
	}
	if !found {
		return nil, false, proto.NewError(proto.NOT_FOUND, "resource not held by lease")
	}
	if len(ActiveResources(&out)) == 0 {
		t := now
		out.ReleasedAt = &t
		return &out, true, nil
	}
	return &out, false, nil
}

// Release 全量归还，幂等。
func Release(now time.Time, l *Lease) *Lease {
	out := *l
	if out.ReleasedAt == nil {
		t := now
		out.ReleasedAt = &t
	}
	return &out
}

// MarkExpired 把已过期租约标记为待回收；已标记或未过期时原样返回。
func MarkExpired(now time.Time, l *Lease) (*Lease, bool) {
	if !Expired(now, l) || l.ReclaimPendingAt != nil {
		return l, false
	}
	out := *l
	t := now
	out.ReclaimPendingAt = &t
	out.ReclaimReason = ReclaimExpired
	return &out, true
}

// MarkReclaimPending 用于离线归还/强制回收：立即成功并标记待回收。
func MarkReclaimPending(now time.Time, l *Lease, reason string) *Lease {
	out := *l
	t := now
	if out.ReleasedAt == nil {
		out.ReleasedAt = &t
	}
	if out.ReclaimPendingAt == nil {
		out.ReclaimPendingAt = &t
		out.ReclaimReason = reason
	}
	return &out
}

// Recover 实现网关停机顺延：停机不计入 TTL。
// 原剩余时长 = 到期时间 - 最后存活时间；新到期时间 = 当前时间 + 原剩余时长，
// 不少于 60 秒，不超过创建时刻起 4 小时硬上限。待回收租约不参与恢复。
func Recover(now, lastAlive time.Time, l *Lease) (*Lease, bool) {
	if l.ReleasedAt != nil || l.ReclaimPendingAt != nil {
		return l, false
	}
	remaining := l.ExpiresAt.Sub(lastAlive)
	if remaining <= 0 {
		return l, false
	}
	out := *l
	out.ExpiresAt = now.Add(remaining)
	if min := now.Add(MinRecoverRemaining); out.ExpiresAt.Before(min) {
		out.ExpiresAt = min
	}
	if cap := out.CreatedAt.Add(HardCap); out.ExpiresAt.After(cap) {
		out.ExpiresAt = cap
	}
	if !out.ExpiresAt.After(now) {
		return l, false
	}
	return &out, true
}
