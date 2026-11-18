package gateway

import "net/http"

const healthzBody = "ok"

// handleHealthz 是网关进程级 liveness 探针：不检查数据库或节点状态，
// 也不输出版本、设备、地址等任何信息，仅在监听存活时返回固定短文本。
func handleHealthz(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(healthzBody))
}
