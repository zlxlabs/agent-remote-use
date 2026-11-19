package client

import (
	"fmt"
	"io"
	"sort"
	"text/tabwriter"
	"time"

	"github.com/zlxlabs/agent-remote-use/lease"
)

// clearScreenANSI 把光标移回左上角并清屏，仅 --watch 重绘用。
const clearScreenANSI = "\033[H\033[2J"

// statusWatchInterval 是 --watch 的清屏重绘间隔。
const statusWatchInterval = 2 * time.Second

func statusField(m map[string]any, key string) string {
	s, _ := m[key].(string)
	return s
}

// statusRemaining 把租约剩余时间格式化成人可读时长；已过期返回 expired。
func statusRemaining(now, expires time.Time) string {
	d := expires.Sub(now).Round(time.Second)
	if d <= 0 {
		return "expired"
	}
	return d.String()
}

// renderStatusTable 把 /v1/status 响应渲染成人可读表格，只在 CLI 且
// stdout 是终端时调用。字段名以 gateway/routes_status.go 的实际响应为准：
// devices[].{name,status,resources[].{resource,state,reason,caused_by_lease,
// caused_by_holder,holder_user,holder_token_id,expires_at}}。设备按名称排序；
// 资源保持网关返回顺序（网关已按资源名排序）。holder 优先显示用户名，
// 无用户时回退 token id；隔离行追加触发租约与持有者标签（#236）；
// expires_at 是 Unix 秒（store.go 以 time.Unix(expires,0) 回读）。
func renderStatusTable(w io.Writer, status map[string]any, now time.Time) error {
	devices, _ := status["devices"].([]any)
	sort.Slice(devices, func(i, j int) bool {
		di, _ := devices[i].(map[string]any)
		dj, _ := devices[j].(map[string]any)
		return statusField(di, "name") < statusField(dj, "name")
	})
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "DEVICE\tSTATUS\tRESOURCE\tSTATE\tHOLDER\tLEASE")
	for _, dv := range devices {
		dev, _ := dv.(map[string]any)
		name := statusField(dev, "name")
		deviceStatus := statusField(dev, "status")
		resources, _ := dev["resources"].([]any)
		if len(resources) == 0 {
			fmt.Fprintf(tw, "%s\t%s\t\t\t\t\n", name, deviceStatus)
			continue
		}
		for i, rv := range resources {
			res, _ := rv.(map[string]any)
			holder := statusField(res, "holder_user")
			if holder == "" {
				holder = statusField(res, "holder_token_id")
			}
			state := statusField(res, "state")
			// 隔离行标注触发租约与持有者（#236）：caused_by_lease 是历史租约，
			// 不是「还有人占着」；旧租约无标签时省略 holder。
			if state == lease.StateToolUnavail || state == "unavailable" {
				if reason := statusField(res, "reason"); reason != "" {
					state += " (" + reason + ")"
				}
			}
			if state == lease.StateQuarantined {
				detail := statusField(res, "reason")
				if cl := statusField(res, "caused_by_lease"); cl != "" {
					if detail != "" {
						detail += ", "
					}
					detail += "caused by " + cl
					if h := statusField(res, "caused_by_holder"); h != "" {
						detail += " holder=" + h
					}
				}
				if detail != "" {
					state = state + " (" + detail + ")"
				}
			}
			leaseCol := ""
			if exp, ok := res["expires_at"].(float64); ok {
				leaseCol = statusRemaining(now, time.Unix(int64(exp), 0))
			}
			// 设备名与状态只在第一个资源行出现，其余行留空。
			rowName, rowStatus := "", ""
			if i == 0 {
				rowName, rowStatus = name, deviceStatus
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n", rowName, rowStatus,
				statusField(res, "resource"), state, holder, leaseCol)
		}
	}
	return tw.Flush()
}

// runStatusWatch 每收到一个 tick 就清屏重绘；fetch 与 now 可注入供测试。
// ticks 关闭即返回（生产用 time.Ticker，其 channel 不会关闭，循环直到
// fetch 失败上抛或 Ctrl-C 终止进程）。
func runStatusWatch(w io.Writer, fetch func() (map[string]any, error), ticks <-chan time.Time, now func() time.Time) error {
	for {
		out, err := fetch()
		if err != nil {
			return err
		}
		fmt.Fprint(w, clearScreenANSI)
		if err := renderStatusTable(w, out, now()); err != nil {
			return err
		}
		if _, ok := <-ticks; !ok {
			return nil
		}
	}
}
