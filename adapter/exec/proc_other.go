//go:build !linux

package exec

// procStartTime 非 Linux 平台返回 false：lease.json 不写 PID 归属
// （Windows 靠 Job Object kill-on-close，macOS 靠回收时的适配器内存清理），
// 回收时 terminateLeaseProcs 读不到该文件即为 no-op。
func procStartTime(pid int) (string, bool) { return "", false }
