package node

// stubLocked is the pre-E-T5 lock-screen probe.
// 未实测：真实平台锁屏检测方法留到 E-T5，本实现恒返回未锁屏。
func stubLocked() (bool, error) {
	return false, nil
}
