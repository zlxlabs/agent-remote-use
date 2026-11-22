package main

import (
	"runtime"

	"github.com/zlxlabs/agent-remote-use/node"
)

// resolveWindowsInstallDir 把数据目录解析为规范安装身份（Windows 句柄最终
// 路径）；非 Windows 原样返回，行为不变。join 在 Abs/MkdirAll 后、字节 1 前
// 调用；leave/node run 同理，保证取锁前身份统一。
var resolveWindowsInstallDir = func(dir string) (string, error) {
	if runtime.GOOS != "windows" {
		return dir, nil
	}
	return node.ResolveWindowsInstallIdentity(dir)
}

// resolveWindowsInstallConfig 把 config 路径解析为规范身份；非 Windows 原样返回。
var resolveWindowsInstallConfig = func(configPath string) (string, error) {
	if runtime.GOOS != "windows" {
		return configPath, nil
	}
	return node.ResolveWindowsInstallIdentity(configPath)
}

// resolveWindowsJoinConfig 把 join 的标准 node.json 路径解析为规范身份，并要求
// 最终文件名精确等于 node.json；非 Windows 原样返回。
var resolveWindowsJoinConfig = func(configPath string) (string, error) {
	if runtime.GOOS != "windows" {
		return configPath, nil
	}
	return node.ResolveWindowsNodeConfigIdentity(configPath)
}
