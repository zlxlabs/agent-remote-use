package node

import (
	"os"
	"path/filepath"

	"github.com/zlxlabs/agent-remote-use/adapter/lcu"
	"github.com/zlxlabs/agent-remote-use/proto"
)

func init() {
	registerAdapterAttacher("lcu", attachLcu)
	registerCallAdapter("lcu", lcuCallAdapter{})
}

// lcuTestOptionsForNode is an injection point for node package tests. Production
// keeps the LCU defaults; tests supply only the platform, home and version check.
var lcuTestOptionsForNode = func(*Node) []lcu.Option { return nil }

func attachLcu(n *Node) error {
	cfg, err := lcu.LoadConfig(n.cfg.DataDir)
	if err != nil {
		return err
	}
	if cfg == nil {
		return nil
	}
	options := append([]lcu.Option(nil), lcuTestOptionsForNode(n)...)
	options = append(options, lcu.WithOnLost(n.reportLcuLost))
	adapter, err := lcu.New(*cfg, options...)
	if err != nil {
		return err
	}
	invoker := &lcuInvoker{Adapter: adapter}
	resource := invoker.Decl().Resource
	if _, exists := n.inv[resource]; exists {
		return proto.NewError(proto.BAD_REQUEST, "duplicate resource "+resource)
	}
	n.inv[resource] = invoker
	return nil
}

type lcuInvoker struct{ *lcu.Adapter }

func (*lcuInvoker) Invoke(string, []byte) ([]byte, error) {
	return nil, proto.NewError(proto.INTERNAL, "lcu invoke requires trusted call context")
}

func (n *Node) reportLcuLost(resource, leaseID string) {
	n.reportResourceLost(proto.WSMessage{
		Type: proto.WSResourceLost, Device: n.cfg.Device, Resource: resource, LeaseID: leaseID,
	})
}

type lcuCallAdapter struct{}

func (lcuCallAdapter) AuthorizeCall(_ *callEnv, ctx CallContext, tool string, _ []byte) error {
	switch tool {
	case "instructions", "js_reset":
	case "js":
		if !filepath.IsAbs(ctx.LeaseDir) {
			return proto.NewError(proto.BAD_REQUEST, "LCU-WIRE-MISSING-LEASEDIR: js requires the node lease directory")
		}
	default:
		return proto.NewError(proto.BAD_REQUEST, "lcu action is not declared")
	}
	return nil
}

func (lcuCallAdapter) PrepareCall(_ *callEnv, ctx CallContext, tool string, params []byte) ([]byte, error) {
	if tool == "js" {
		if err := os.MkdirAll(ctx.LeaseDir, 0o700); err != nil {
			return nil, proto.NewError(proto.INTERNAL, "create LCU lease directory: "+err.Error())
		}
	}
	return params, nil
}

func (lcuCallAdapter) InvokeWithContext(inv Invoker, ctx CallContext, tool string, params []byte) ([]byte, error) {
	invoker, ok := inv.(*lcuInvoker)
	if !ok {
		return nil, proto.NewError(proto.INTERNAL, "lcu call adapter is not backed by an LCU invoker")
	}
	return invoker.Adapter.InvokeCall(lcu.CallInfo{
		LeaseID: ctx.LeaseID, DispatchID: ctx.DispatchID, LeaseDir: ctx.LeaseDir,
	}, tool, params)
}
