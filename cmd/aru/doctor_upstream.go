package main

import (
	"fmt"
	"strings"

	"github.com/zlxlabs/agent-remote-use/adapter/webbridge"
)

// doctorWebbridgeLoopbackCheck 是节点组检查项名，与 node-service /
// node-gateway 同层。
const doctorWebbridgeLoopbackCheck = "node-webbridge-loopback"

// doctorWebbridgeLoopbackNext 是外绑时的唯一修法：节点 Start 会以同一判定
// 拒绝启动，把绑定契约改回回环后重启节点服务。
const doctorWebbridgeLoopbackNext = "在 webbridge.json 对应 profile 的 args 加 --addr 127.0.0.1:{port}，然后重启节点服务"

// checkNodeWebbridgeLoopback 对节点数据目录的 webbridge.json 做与节点侧同一
// 判定（webbridge.CheckLoopbackBinding，即节点 Start 前置检查的同一函数）：
// 每个 profile 必须用 --addr 显式只绑回环。webbridge.json 由部署者写、节点
// 与 doctor 共读，读取走节点同一个 LoadProfiles；文件不存在时 LoadProfiles
// 返回空，节点本来就不挂载浏览器适配器，此时不输出检查项（返回 nil）——
// permissions.json 缺失要 warn 是因为「该做没做」，这里只是「没装」。读取
// 失败或绑定不合规记 fail；失败原因沿用节点错误文本，只含地址类别不含地址。
func checkNodeWebbridgeLoopback(dataDir string) *doctorCheck {
	profiles, err := webbridge.LoadProfiles(dataDir)
	if err != nil {
		return &doctorCheck{Status: "fail", Name: doctorWebbridgeLoopbackCheck,
			Detail: "webbridge.json 读取失败：" + err.Error()}
	}
	if len(profiles) == 0 {
		return nil
	}
	var bad []string
	for _, p := range profiles {
		if err := webbridge.CheckLoopbackBinding(p.Args); err != nil {
			bad = append(bad, "profile "+p.Name+"：绑定 off loopback（"+err.Error()+"）")
		}
	}
	if len(bad) > 0 {
		return &doctorCheck{Status: "fail", Name: doctorWebbridgeLoopbackCheck,
			Detail: "WebBridge 绑定契约不合规：" + strings.Join(bad, "；"),
			Next:   doctorWebbridgeLoopbackNext}
	}
	return &doctorCheck{Status: "ok", Name: doctorWebbridgeLoopbackCheck,
		Detail: fmt.Sprintf("WebBridge 绑定契约合规：%d 个 profile 只绑回环", len(profiles))}
}
