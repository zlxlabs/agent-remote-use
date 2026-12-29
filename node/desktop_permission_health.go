package node

import (
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/zlxlabs/agent-remote-use/proto"
)

// permissionObservationErr checks the permission guide's observation before probing agent-desktop.
// 读取节点数据目录的 permissions.json 并判定。
// 文件不存在返回 nil；文件存在但解析失败按未就绪处理——观察读不出来就证明
// 不了就绪，与 join 等待的 fail closed 一致。
func (n *Node) permissionObservationErr() error {
	n.permissionGuideProgress.observationMu.Lock()
	defer n.permissionGuideProgress.observationMu.Unlock()
	if n.permissionGuideProgress.observing {
		if err := n.permissionGuideProgress.observationErr; err != nil {
			return proto.NewError(proto.PERMISSION_MISSING, "desktop permission observation failed: "+err.Error())
		}
		if !permissionReady(n.permissionGuideProgress.items) {
			return proto.NewError(proto.PERMISSION_MISSING, permissionMissingReason(n.permissionGuideProgress.items))
		}
		return nil
	}
	if n.cfg.DataDir == "" {
		// 与 shouldRunPermissionGuide 的启动条件对齐：没有数据目录就没有授权观察。
		return nil
	}
	f, err := ReadPermissionStateFile(n.cfg.DataDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return proto.NewError(proto.PERMISSION_MISSING, "desktop permission observation unreadable: "+err.Error())
	}
	if f.Error != "" {
		return proto.NewError(proto.PERMISSION_MISSING, "desktop permission observation failed: "+f.Error)
	}
	if permissionReady(f.Items) {
		return nil
	}
	return proto.NewError(proto.PERMISSION_MISSING, permissionMissingReason(f.Items))
}

// permissionMissingReason 列出未 granted 的必授权项及其观察值，让 Reason
// 直接指出要授权哪一项。
func permissionMissingReason(states map[string]string) string {
	var missing []string
	for _, item := range permissionRequiredItems {
		if states[item] != "granted" {
			missing = append(missing, fmt.Sprintf("%s=%q", item, states[item]))
		}
	}
	return "desktop permission not granted yet: " + strings.Join(missing, ", ") +
		"; grant accessibility and screen recording to the aru node binary in System Settings"
}
