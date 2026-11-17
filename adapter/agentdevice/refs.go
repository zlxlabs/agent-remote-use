package agentdevice

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/zlxlabs/agent-remote-use/proto"
)

// callerFrame 是调用方最近一次成功 snapshot 看到的界面：代数与每个 ref
// 的身份（type/label/identifier/rect，字段取自录制）。内部 snapshot 不
// 写入这里——调用方必须自己再 snapshot 才能拿新 ref。
type callerFrame struct {
	Generation int64
	Nodes      map[string]refIdentity
}

type refIdentity struct {
	Type, Label, Identifier string
	Rect                    refRect
}

type refRect struct {
	X, Y, Width, Height float64
}

func (a *refIdentity) same(b refIdentity) bool {
	return a.Type == b.Type && a.Label == b.Label && a.Identifier == b.Identifier && a.Rect == b.Rect
}

func (a *Adapter) framesMap() map[string]*callerFrame {
	if a.life.frames == nil {
		a.life.frames = map[string]*callerFrame{}
	}
	return a.life.frames
}

func (a *Adapter) callerFrame(session string) *callerFrame {
	a.life.framesMu.Lock()
	defer a.life.framesMu.Unlock()
	return a.framesMap()[session]
}

func (a *Adapter) rememberSnapshot(session string, out []byte) {
	frame, err := parseSnapshotFrame(out)
	if err != nil {
		// 解析失败不能留下一份更早的界面：调用方刚拿到这次 snapshot
		// 的成功响应，再用新 ref 时应对「请先 snapshot」，而不是拿旧树比对。
		a.forgetSession(session)
		proto.Log("-", strings.TrimPrefix(session, sessionPrefix), a.resource,
			"snapshot tree unparsable; dropped callerFrame")
		return
	}
	a.life.framesMu.Lock()
	a.framesMap()[session] = frame
	a.life.framesMu.Unlock()
}

func (a *Adapter) forgetSession(session string) {
	a.life.framesMu.Lock()
	delete(a.framesMap(), session)
	a.life.framesMu.Unlock()
}

func parseSnapshotFrame(out []byte) (*callerFrame, error) {
	var m struct {
		Success *bool `json:"success"`
		Data    *struct {
			RefsGeneration int64            `json:"refsGeneration"`
			Nodes          []map[string]any `json:"nodes"`
		} `json:"data"`
	}
	if json.Unmarshal(out, &m) != nil || m.Success == nil || !*m.Success || m.Data == nil {
		return nil, proto.NewError(proto.RESULT_UNKNOWN, "agent-device snapshot is not a parsable tree")
	}
	nodes := make(map[string]refIdentity, len(m.Data.Nodes))
	for _, n := range m.Data.Nodes {
		ref, _ := n["ref"].(string)
		if ref == "" {
			continue
		}
		nodes[ref] = identityFromNode(n)
	}
	return &callerFrame{Generation: m.Data.RefsGeneration, Nodes: nodes}, nil
}

func identityFromNode(n map[string]any) refIdentity {
	id := refIdentity{
		Type:       jsonString(n["type"]),
		Label:      jsonString(n["label"]),
		Identifier: jsonString(n["identifier"]),
	}
	if raw, ok := n["rect"]; ok {
		b, err := json.Marshal(raw)
		if err == nil {
			var r refRect
			if json.Unmarshal(b, &r) == nil {
				id.Rect = r
			}
		}
	}
	return id
}

func jsonString(v any) string {
	s, _ := v.(string)
	return s
}

func (a *Adapter) pinRef(session string, params []byte, ref string) (string, error) {
	id := strings.TrimPrefix(ref, "@")
	frame := a.callerFrame(session)
	if frame == nil {
		return "", proto.NewError(proto.BAD_REQUEST, "snapshot the screen before using a ref")
	}
	// 漂移（ref 不在最新快照里、身份比对不一致）在本地拒给，动作未派发 →
	// STALE；与从未 snapshot（BAD_REQUEST）区分开。
	want, ok := frame.Nodes[id]
	if !ok {
		return "", proto.NewError(proto.STALE, "界面已变化，请重新 snapshot")
	}
	live, err := a.internalSnapshot(params)
	if err != nil {
		return "", err
	}
	got, ok := live.Nodes[id]
	if !ok || !want.same(got) {
		return "", proto.NewError(proto.STALE, "界面已变化，请重新 snapshot")
	}
	return fmt.Sprintf("@%s~s%d", id, live.Generation), nil
}

func (a *Adapter) internalSnapshot(params []byte) (*callerFrame, error) {
	raw, err := parseObject(params)
	if err != nil {
		return nil, err
	}
	for k := range raw {
		if k != "session" {
			delete(raw, k)
		}
	}
	b, err := json.Marshal(raw)
	if err != nil {
		return nil, err
	}
	c, err := a.buildCall("snapshot", b)
	if err != nil {
		return nil, err
	}
	out, err := a.run(a.cfg.Bin, c.argv)
	if err != nil {
		return nil, err
	}
	if _, err := a.envelope(c, out); err != nil {
		return nil, err
	}
	return parseSnapshotFrame(out)
}
