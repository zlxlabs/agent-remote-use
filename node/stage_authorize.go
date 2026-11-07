package node

import (
	"encoding/json"
	"strings"

	execdecl "github.com/zlxlabs/agent-remote-use/adapter/exec/decl"
	"github.com/zlxlabs/agent-remote-use/lease"
	"github.com/zlxlabs/agent-remote-use/proto"
)

type authorizeStage struct{}

func (authorizeStage) name() string { return "authorize" }

func (authorizeStage) run(env *callEnv) error {
	if env.LeaseID == "" || env.Resource == "" {
		return proto.NewError(proto.LEASE_EXPIRED, "missing lease")
	}
	if env.Resource == execResource {
		if err := prepareExec(env); err != nil {
			return err
		}
	}
	if inv, ok := env.n.invoker(env.Resource); ok {
		if declarer, ok := inv.(declSource); ok && declarer.Decl().Name == "ego" {
			if err := prepareEgo(env); err != nil {
				return err
			}
		}
	}
	// 复核与在途登记在同一把锁内：回收在锁内移除租约后，新调用进不来；
	// 已登记的调用若在启动上游前被回收标记，invoke 阶段拒绝启动。
	return env.n.beginInflight(env)
}

// prepareExec 是 exec 资源的 authorize（设计能力分级：节点校验设备配置；
// 适配器表：exec 必须持有桌面租约）：
//   - 设备配置不允许 exec 时 CAPABILITY_DENIED（反例 5 的设备侧一半）；
//   - 租约必须持有任一桌面类资源（desktop 或 desktop:<后端>；exec 不是独立物理资源，借用桌面互斥）；
//   - argv 里的 aru-secret:<name> 先全部校验（真值存在），再拉文件——
//     注定被拒的调用不触发下载（security-exec-secrets-validate-before-fetch）；
//   - aru-file: 占位符换成租约目录内绝对路径（含 argv[0]），其他元素原样
//     传递，不做字面路径拒绝（设计：无法区分路径和普通参数）；
//   - 租约目录/租约/调用标识由节点注入执行信封（execdecl.Internal）：
//     调用方 JSON 无法注入内部字段，租约目录始终用租约目录覆盖
//     （correctness-exec-lease-dir-overwrite）。
func prepareExec(env *callEnv) error {
	if !env.n.cfg.AllowExec {
		return proto.NewError(proto.CAPABILITY_DENIED, "exec capability is not allowed on this device")
	}
	entry, ok := env.n.lookupLease(env.LeaseID)
	if !ok || !lease.WantsDesktop(wireResources(&entry.wire)) {
		return proto.NewError(proto.UNAUTHORIZED, "exec requires the desktop resource on the same lease")
	}
	var p execdecl.Params
	if len(env.Params) > 0 && string(env.Params) != "null" {
		if err := json.Unmarshal(env.Params, &p); err != nil {
			return proto.NewError(proto.BAD_REQUEST, "exec params must be a JSON object")
		}
	}
	if len(p.Argv) == 0 || p.Argv[0] == "" {
		return proto.NewError(proto.BAD_REQUEST, "exec requires a non-empty argv")
	}
	// 先校验全部 secret 引用：不合法时直接拒绝，不执行有副作用的下载。
	for _, arg := range p.Argv {
		if name, ok := strings.CutPrefix(arg, execdecl.SecretRefPrefix); ok {
			if _, ok := p.Secrets[name]; !ok {
				return proto.NewError(proto.BAD_REQUEST, "missing --secret-arg value for "+name)
			}
		}
	}
	for i, arg := range p.Argv {
		if fileID, ok := proto.ParseFileRef(arg); ok {
			path, err := env.n.fetchInputFile(env, fileID)
			if err != nil {
				return err
			}
			p.Argv[i] = path
		}
	}
	if env.n.cfg.DataDir == "" {
		return proto.NewError(proto.BAD_REQUEST, "node data-dir required for exec calls")
	}
	b, err := json.Marshal(execdecl.Internal{
		Params:     p,
		LeaseDir:   env.n.leaseDir(env.LeaseID),
		LeaseID:    env.LeaseID,
		DispatchID: env.DispatchID,
	})
	if err != nil {
		return err
	}
	env.Params = b
	return nil
}

// wireHolds 兼容单资源时期的旧推送（Resources 为空时回退读 Resource）。
func wireHolds(l *proto.LeaseWire, resource string) bool {
	if len(l.Resources) == 0 {
		return l.Resource == resource
	}
	for _, r := range l.Resources {
		if r == resource {
			return true
		}
	}
	return false
}
