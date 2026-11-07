package node

import (
	"encoding/json"
	"fmt"
	"time"

	"github.com/zlxlabs/agent-remote-use/adapter/ego"
	"github.com/zlxlabs/agent-remote-use/adapter/webbridge"
	"github.com/zlxlabs/agent-remote-use/proto"
)

func init() {
	registerAdapterAttacher("ego", attachEgo)
}

func attachEgo(n *Node) error {
	profiles, err := ego.LoadProfiles(n.cfg.DataDir)
	if err != nil {
		return err
	}
	webProfiles, err := webbridge.LoadProfiles(n.cfg.DataDir)
	if err != nil {
		return err
	}
	webNames := make(map[string]bool, len(webProfiles))
	for _, profile := range webProfiles {
		webNames[profile.Name] = true
	}
	for _, profile := range profiles {
		if webNames[profile.Name] {
			return proto.NewError(proto.BAD_REQUEST, "ego and WebBridge profile names must differ")
		}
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

// prepareEgo wraps caller parameters in node-only lease and dispatch context.
func prepareEgo(env *callEnv) error {
	if env.Tool != "run_script" {
		return proto.NewError(proto.BAD_REQUEST, "ego action is not declared")
	}
	if !env.n.cfg.AllowExec {
		return proto.NewError(proto.CAPABILITY_DENIED, "exec capability is not allowed on this device")
	}
	var params struct {
		Script         string `json:"script"`
		TimeoutSeconds int64  `json:"timeout_seconds"`
	}
	if err := json.Unmarshal(env.Params, &params); err != nil || params.Script == "" {
		return proto.NewError(proto.BAD_REQUEST, "ego run_script requires script")
	}
	if params.TimeoutSeconds > int64(proto.MaxCallTimeout/time.Second) {
		return proto.NewError(proto.BAD_REQUEST, "ego timeout exceeds the 30 minute limit")
	}
	wrapped, err := json.Marshal(ego.Internal{Params: env.Params, LeaseID: env.LeaseID, DispatchID: env.DispatchID})
	if err != nil {
		return err
	}
	env.Params = wrapped
	return nil
}
