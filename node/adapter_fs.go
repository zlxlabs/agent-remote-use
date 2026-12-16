package node

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"

	"github.com/zlxlabs/agent-remote-use/adapter/fs"
	fsdecl "github.com/zlxlabs/agent-remote-use/adapter/fs/decl"
	"github.com/zlxlabs/agent-remote-use/lease"
	"github.com/zlxlabs/agent-remote-use/proto"
)

func init() {
	registerAdapterAttacher(lease.ResourceFS, attachFS)
	registerCallAdapter(lease.ResourceFS, fsCallAdapter{})
}

// fsResource 把 fs 适配器接到节点 invoker 上并暴露纯声明数据：hello 资源与
// 声明摘要上报、文件字段替换、清理契约校验都经 declSource/NoSessionCleanup
// 消费（fs.Adapter 本体不实现 Decl，声明数据在 decl 包）。
type fsResource struct {
	*fs.Adapter
}

func (fsResource) Decl() proto.AdapterDecl { return fsdecl.Declaration }

// attachFS 在设备配置允许 fs 时挂载伴随资源适配器（node run --allow-fs）。
// fs 不参与设备级互斥（lease.IsCompanion），可与任意租约并存；未允许时不
// 注册，authorize 阶段直接 CAPABILITY_DENIED，不产生调用行。
func attachFS(n *Node) error {
	if !n.cfg.AllowFS {
		return nil
	}
	if _, ok := n.inv[lease.ResourceFS]; ok {
		return nil
	}
	n.inv[lease.ResourceFS] = fsResource{Adapter: &fs.Adapter{}}
	return nil
}

// fsCallAdapter 在适配器边界保留设备配置闸与信封注入；调用方参数的文件输入
// 替换与产物上传走 prepareStage/finishStage 的通用声明字段通道。
type fsCallAdapter struct{}

func (fsCallAdapter) AuthorizeCall(env *callEnv, _ CallContext, _ string, _ []byte) error {
	if !env.n.cfg.AllowFS {
		return proto.NewError(proto.CAPABILITY_DENIED, "fs capability is not allowed on this device")
	}
	// fs 是伴随资源：不要求持有桌面租约，可单独持 fs 或与任意资源同租。
	return nil
}

func (fsCallAdapter) PrepareCall(_ *callEnv, ctx CallContext, _ string, params []byte) ([]byte, error) {
	// pull 产物与 push 输入都落在租约目录（DataDir 之下）；空 DataDir 会让
	// leaseDir 变成相对路径，在进上游前明确拒绝。参数原样返回：push.source
	// 的 aru-file 替换由 prepareStage 的通用声明字段通道在本次调用之后完成。
	if ctx.DataDir == "" {
		return nil, proto.NewError(proto.BAD_REQUEST, "node data-dir required for fs calls")
	}
	return params, nil
}

func (fsCallAdapter) InvokeWithContext(inv Invoker, ctx CallContext, tool string, params []byte) ([]byte, error) {
	return invokeFS(inv, ctx, tool, params, nil)
}

func invokeFS(inv Invoker, ctx CallContext, tool string, params []byte, claimCommit func() error) ([]byte, error) {
	wrapped, err := json.Marshal(fsdecl.Internal{
		Params: params, LeaseDir: ctx.LeaseDir, LeaseID: ctx.LeaseID, DispatchID: ctx.DispatchID,
		DataDir: ctx.DataDir, Roots: ctx.FSRoots,
	})
	if err != nil {
		return nil, err
	}
	upstream, ok := inv.(interface {
		InvokeContext(context.Context, string, []byte, func() error) ([]byte, error)
	})
	if !ok {
		return nil, proto.NewError(proto.INTERNAL, "fs adapter requires context-aware invocation")
	}
	return upstream.InvokeContext(ctx.ctx, tool, wrapped, claimCommit)
}

// resolveFSRoots is the single comparison point for all policy sources.
func resolveFSRoots(dataDir string, legacy, flags []string) ([]string, error) {
	cfg, err := fs.LoadConfig(dataDir)
	if err != nil {
		return nil, err
	}
	var fileRoots []string
	if cfg != nil {
		fileRoots = cfg.Roots
	}
	sources := []struct {
		name  string
		roots []string
	}{
		{"fs.json", fileRoots}, {"node.json.fs_roots", legacy}, {"--fs-root", flags},
	}
	var selected []string
	var name string
	for _, source := range sources {
		if len(source.roots) == 0 {
			continue
		}
		if name != "" && !slices.Equal(selected, source.roots) {
			return nil, fmt.Errorf("%s conflicts with %s", name, source.name)
		}
		selected, name = source.roots, source.name
	}
	return selected, nil
}
