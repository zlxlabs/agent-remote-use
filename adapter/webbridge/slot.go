package webbridge

import (
	"context"
	"strconv"
	"strings"

	webbridgedecl "github.com/zlxlabs/agent-remote-use/adapter/webbridge/decl"
	"github.com/zlxlabs/agent-remote-use/proto"
)

func (p Profile) slotCount() int {
	if p.Slots == nil {
		return 1
	}
	return *p.Slots
}

// Slot is a single-holder resource on a shared profile daemon.
type Slot struct {
	daemon   *Adapter
	slotName string
}

func (s *Slot) Resource() string { return resourceName(s.slotName) }

func (s *Slot) Decl() proto.AdapterDecl {
	d := webbridgedecl.Declaration
	d.Resource = s.Resource()
	d.Actions = append([]proto.ActionDecl(nil), d.Actions...)
	return d
}

func (s *Slot) Start() error  { return s.daemon.Start() }
func (s *Slot) Close() error  { return s.daemon.Close() }
func (s *Slot) Health() error { return s.daemon.Health() }

// ReadinessGroup identifies slots sharing one daemon health probe.
func (s *Slot) ReadinessGroup() any { return s.daemon }

// ForgetUnsentSession removes the proof that a replayed lease was untouched.
func (s *Slot) ForgetUnsentSession(leaseID string) {
	s.daemon.mu.Lock()
	s.daemon.sent[leaseID+":"+s.slotName] = true
	s.daemon.mu.Unlock()
}

func (s *Slot) Invoke(tool string, params []byte) ([]byte, error) {
	return s.daemon.Invoke(tool, params)
}

func (s *Slot) LeaseGranted(leaseID string) {
	s.daemon.mu.Lock()
	s.daemon.sessions[leaseID+":"+s.slotName] = struct{}{}
	session := leaseID + ":" + s.slotName
	if _, known := s.daemon.sent[session]; !known {
		s.daemon.sent[session] = false
	}
	s.daemon.mu.Unlock()
}

func (s *Slot) LeaseReleased(leaseID string) {
	s.daemon.mu.Lock()
	delete(s.daemon.sessions, leaseID+":"+s.slotName)
	s.daemon.mu.Unlock()
}

func (s *Slot) CleanupSession(leaseID, resource string) error {
	return s.CleanupSessionContext(context.Background(), leaseID, resource)
}

// CleanupSessionContext 实现节点回收的 contextSessionCleaner：把回收截止
// 带到本槽位 close_session 的 HTTP 请求上（#465）。
func (s *Slot) CleanupSessionContext(ctx context.Context, leaseID, resource string) error {
	if resource != s.Resource() {
		return proto.NewError(proto.BAD_REQUEST, "WebBridge cleanup resource does not match profile")
	}
	return s.daemon.cleanupOwnedSession(ctx, leaseID, s.slotName)
}

func (s *Slot) ClearSession(leaseID, resource string) error {
	if resource != s.Resource() {
		return proto.NewError(proto.BAD_REQUEST, "WebBridge clear resource does not match profile")
	}
	return s.daemon.clearOwnedSession(leaseID, s.slotName)
}

// OpenSlots returns one slot object per configured slot sharing adapter's daemon.
// slots=1 keeps resource browser:webbridge:<profile>; slots>1 yields browser:webbridge:<profile>#1..N.
func OpenSlots(a *Adapter) []*Slot {
	n := a.cfg.Profile.slotCount()
	if n <= 1 {
		return []*Slot{{daemon: a, slotName: a.cfg.Profile.Name}}
	}
	out := make([]*Slot, n)
	for i := 0; i < n; i++ {
		out[i] = &Slot{daemon: a, slotName: a.cfg.Profile.Name + "#" + strconv.Itoa(i+1)}
	}
	return out
}

// SlotNameFromResource returns the session suffix: profile, or profile#N for a slot resource.
func SlotNameFromResource(resource string) (string, bool) {
	rest, ok := strings.CutPrefix(resource, resourcePrefix)
	if !ok || rest == "" || strings.ContainsAny(rest, `/\:`) {
		return "", false
	}
	name, slot, found := strings.Cut(rest, "#")
	if name == "" || name == "." || name == ".." || strings.ContainsAny(name, `/\:#`) {
		return "", false
	}
	if !found {
		return name, true
	}
	n, err := strconv.Atoi(slot)
	if err != nil || n < 1 || n > maxProfileSlots || strconv.Itoa(n) != slot {
		return "", false
	}
	return rest, true
}

func sessionParts(session, profileName string) (leaseID, slotName string, ok bool) {
	if profileName == "" || !strings.Contains(session, ":") {
		return "", "", false
	}
	if strings.HasSuffix(session, ":"+profileName) {
		return strings.TrimSuffix(session, ":"+profileName), profileName, true
	}
	prefix := ":" + profileName + "#"
	idx := strings.LastIndex(session, prefix)
	if idx < 0 {
		return "", "", false
	}
	slotName = session[idx+1:]
	num := strings.TrimPrefix(slotName, profileName+"#")
	n, err := strconv.Atoi(num)
	if err != nil || n < 1 || n > maxProfileSlots || strconv.Itoa(n) != num {
		return "", "", false
	}
	return session[:idx], slotName, true
}
