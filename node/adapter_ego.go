package node

import (
	"encoding/json"
	"fmt"
	"time"

	"github.com/zlxlabs/agent-remote-use/adapter/ego"
	"github.com/zlxlabs/agent-remote-use/proto"
)

func init() {
	registerAdapterAttacher("ego", attachEgo)
	registerCallAdapter("ego", egoCallAdapter{})
}

func attachEgo(n *Node) error {
	profiles, err := ego.LoadProfiles(n.cfg.DataDir)
	if err != nil {
		return err
	}
	if !n.cfg.AllowExec {
		return nil
	}
	for _, profile := range profiles {
		adapter, err := ego.New(ego.Config{DataDir: n.cfg.DataDir, Profile: profile, OnLost: n.reportEgoLost})
		if err != nil {
			return fmt.Errorf("attach ego profile: %w", err)
		}
		for _, slot := range ego.OpenSlots(adapter) {
			resource := slot.Resource()
			if _, exists := n.inv[resource]; exists {
				return proto.NewError(proto.BAD_REQUEST, "duplicate browser resource "+resource)
			}
			n.inv[resource] = slot
		}
	}
	return nil
}

func (n *Node) reportEgoLost(resource, leaseID string) {
	n.reportResourceLost(proto.WSMessage{
		Type: proto.WSResourceLost, Device: n.cfg.Device, Resource: resource, LeaseID: leaseID,
	})
}

type egoCallAdapter struct{}

func (egoCallAdapter) AuthorizeCall(_ *callEnv, ctx CallContext, tool string, params []byte) error {
	if tool != "run_script" {
		return proto.NewError(proto.BAD_REQUEST, "ego action is not declared")
	}
	if !ctx.AllowExec {
		return proto.NewError(proto.CAPABILITY_DENIED, "exec capability is not allowed on this device")
	}
	var p struct {
		Script         string `json:"script"`
		TimeoutSeconds int64  `json:"timeout_seconds"`
	}
	if err := json.Unmarshal(params, &p); err != nil || p.Script == "" {
		return proto.NewError(proto.BAD_REQUEST, "ego run_script requires script")
	}
	if p.TimeoutSeconds > int64(proto.MaxCallTimeout/time.Second) {
		return proto.NewError(proto.BAD_REQUEST, "ego timeout exceeds the 30 minute limit")
	}
	return nil
}

func (egoCallAdapter) PrepareCall(_ *callEnv, _ CallContext, _ string, params []byte) ([]byte, error) {
	return params, nil
}

func (egoCallAdapter) InvokeWithContext(inv Invoker, ctx CallContext, tool string, params []byte) ([]byte, error) {
	wrapped, err := json.Marshal(ego.Internal{
		Params: params, CallID: ctx.CallID, Device: ctx.Device, LeaseID: ctx.LeaseID, DispatchID: ctx.DispatchID,
	})
	if err != nil {
		return nil, err
	}
	return invokeWithCallContext(inv, ctx.ctx, tool, wrapped)
}
