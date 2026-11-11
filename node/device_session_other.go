//go:build !windows && !darwin

package node

// Linux 是受支持的桌面节点，但当前平台不探测会话/锁屏状态，恒视为交互会话；
// cmd/aru 的跨二进制 e2e（在 linux 容器里跑真实节点）依赖这条路径。
func currentSessionState() (sessionState, error) {
	return sessionState{ID: 1, Interactive: true}, nil
}
