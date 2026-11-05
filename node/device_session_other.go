//go:build !windows && !darwin

package node

// 其余平台目前没有桌面节点部署目标；骨架行为保持「视为交互会话」，
// cmd/aru 的跨二进制 e2e（在 linux 容器里跑真实节点）依赖这条路径。
func currentSessionState() (sessionState, error) {
	return sessionState{ID: 1, Interactive: true}, nil
}
