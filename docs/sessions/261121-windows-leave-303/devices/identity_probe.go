//go:build ignore

// identity_probe 是 #303 PR1 的真机身份探针（P-ALIAS2 一部分）：把 PowerShell
// 准备好的别名现场逐例交给生产 resolver，报告 accepted / rejected / not_obtained。
//
// 为什么是 ignore 标签：同目录 process_probe.go 也声明 main，两个文件都排除在
// go build ./... / go vet ./... / go test ./... 的包图之外；Go 在显式文件列表上
// 忽略构建约束，所以只能这样单独交叉编译：
//
//	CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go build -o identity.exe \
//	    docs/sessions/261121-windows-leave-303/devices/identity_probe.go
//
// 职责边界：现场准备（junction/symlink/hardlink/8.3/subst）由 matrix.ps1 负责；
// 本探针只调用 resolver，不读令牌、不联网、不写安装目录。
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"runtime"

	"github.com/zlxlabs/agent-remote-use/node"
)

// caseSpec 是一条别名用例。Expect 只允许 accepted / rejected；CanonicalSameAs
// 指向另一条用例的 id，要求两条规范路径逐字节相同（同名别名必须是同一身份）。
// NotObtainedReason 非空表示现场准备失败（权限/API 不可得），该例不执行，
// 单独计数，既不算 pass 也不算 fail。
type caseSpec struct {
	ID                string `json:"id"`
	Resolver          string `json:"resolver"`
	Path              string `json:"path"`
	Expect            string `json:"expect"`
	CanonicalSameAs   string `json:"canonical_same_as"`
	NotObtainedReason string `json:"not_obtained_reason"`
}

type probeSpec struct {
	Note  string     `json:"note"`
	Cases []caseSpec `json:"cases"`
}

type caseResult struct {
	ID        string `json:"id"`
	Resolver  string `json:"resolver"`
	Expect    string `json:"expect"`
	Status    string `json:"status"` // accepted | rejected | not_obtained
	Canonical string `json:"canonical,omitempty"`
	Error     string `json:"error,omitempty"`
	Detail    string `json:"detail,omitempty"`
}

type probeReport struct {
	Phase       string       `json:"phase"`
	HostOS      string       `json:"host_os"`
	Total       int          `json:"total"`
	Accepted    int          `json:"accepted"`
	Rejected    int          `json:"rejected"`
	NotObtained int          `json:"not_obtained"`
	Failures    int          `json:"failures"`
	Failed      []string     `json:"failed"`
	Skipped     []string     `json:"skipped"`
	Cases       []caseResult `json:"cases"`
	Error       string       `json:"error,omitempty"`
}

// deriveReport 是 matrix.ps1 用来把 data-dir 换成「规范 config + 派生任务名」的
// 输出：PowerShell 不重算 sha256 派生名，避免第二份实现漂移。
type deriveReport struct {
	Phase    string `json:"phase"`
	Config   string `json:"config"`
	DataDir  string `json:"data_dir"`
	TaskName string `json:"task_name"`
	Error    string `json:"error,omitempty"`
}

// writeAndExit 把报告写盘并打印，然后按 code 退出；结构化错误也走同一通道。
func writeAndExit(report any, outPath string, code int) {
	blob, err := json.Marshal(report)
	if err != nil {
		fmt.Fprintf(os.Stderr, "identity_probe: 编码报告失败: %v\n", err)
		os.Exit(3)
	}
	blob = append(blob, '\n')
	os.Stdout.Write(blob)
	if outPath != "" {
		if writeErr := os.WriteFile(outPath, blob, 0o600); writeErr != nil {
			fmt.Fprintf(os.Stderr, "identity_probe: 写 %s 失败: %v\n", outPath, writeErr)
			os.Exit(3)
		}
	}
	os.Exit(code)
}

// deriveTask 输出给定 config 路径的规范身份、数据目录与派生任务名。
func deriveTask(p, outPath string) {
	report := deriveReport{Phase: "derive_task"}
	if runtime.GOOS != "windows" {
		report.Error = "probe-host-not-windows: derive_task 只能在 Windows 上运行"
		writeAndExit(report, outPath, 2)
	}
	canon, err := node.ResolveWindowsInstallIdentity(p)
	if err != nil {
		report.Error = err.Error()
		writeAndExit(report, outPath, 3)
	}
	report.Config = canon
	report.DataDir = filepath.Dir(canon)
	if report.TaskName, err = node.WindowsNodeTaskName(canon); err != nil {
		report.Error = err.Error()
		writeAndExit(report, outPath, 3)
	}
	writeAndExit(report, outPath, 0)
}

func main() {
	specPath := flag.String("spec", "", "用例 JSON 输入路径")
	outPath := flag.String("out", "", "报告 JSON 输出路径（同时打印到 stdout）")
	derivePath := flag.String("derive-task", "", "只输出该 config 路径的规范身份与派生任务名")
	flag.Parse()
	if *derivePath != "" {
		deriveTask(*derivePath, *outPath)
	}

	report := probeReport{
		Phase:   "identity_probe",
		HostOS:  runtime.GOOS,
		Failed:  []string{},
		Skipped: []string{},
		Cases:   []caseResult{},
	}
	// finish 落盘并退出：结构化错误也走同一个 JSON 通道，不吞成空输出。
	finish := func(code int) { writeAndExit(report, *outPath, code) }
	// 非 Windows 上 resolver 退化为纯字符串规范化，会把别名当合法身份；
	// 这种宿主的结论一律不可用，不产出 pass/fail。
	if runtime.GOOS != "windows" {
		report.Error = "probe-host-not-windows: identity_probe 只能在 Windows 上运行"
		finish(2)
	}
	if *specPath == "" {
		report.Error = "missing-spec: 必须提供 -spec"
		finish(2)
	}
	raw, err := os.ReadFile(*specPath)
	if err != nil {
		report.Error = fmt.Sprintf("read-spec: %v", err)
		finish(2)
	}
	var spec probeSpec
	if err := json.Unmarshal(raw, &spec); err != nil {
		report.Error = fmt.Sprintf("decode-spec: %v", err)
		finish(2)
	}
	if len(spec.Cases) == 0 {
		report.Error = "empty-spec: 没有用例"
		finish(2)
	}

	canonicalByID := map[string]string{}
	for _, c := range spec.Cases {
		res := caseResult{ID: c.ID, Resolver: c.Resolver, Expect: c.Expect}
		report.Total++
		if c.ID == "" || (c.Expect != "accepted" && c.Expect != "rejected") {
			report.Error = fmt.Sprintf("bad-spec: 用例 %q 的 id/expect 非法", c.ID)
			finish(2)
		}
		if c.NotObtainedReason != "" {
			res.Status = "not_obtained"
			res.Detail = c.NotObtainedReason
			report.NotObtained++
			report.Skipped = append(report.Skipped, c.ID+": "+c.NotObtainedReason)
			report.Cases = append(report.Cases, res)
			continue
		}
		var canonical string
		var resolveErr error
		switch c.Resolver {
		case "install":
			canonical, resolveErr = node.ResolveWindowsInstallIdentity(c.Path)
		case "config":
			canonical, resolveErr = node.ResolveWindowsNodeConfigIdentity(c.Path)
		default:
			report.Error = fmt.Sprintf("bad-spec: 用例 %q 的 resolver %q 未知", c.ID, c.Resolver)
			finish(2)
		}
		if resolveErr != nil {
			res.Status = "rejected"
			res.Error = resolveErr.Error()
			report.Rejected++
			if c.Expect != "rejected" {
				report.Failures++
				report.Failed = append(report.Failed, fmt.Sprintf("%s: 期望 accepted，实际拒绝: %v", c.ID, resolveErr))
			}
		} else {
			res.Status = "accepted"
			res.Canonical = canonical
			canonicalByID[c.ID] = canonical
			report.Accepted++
			if c.Expect != "accepted" {
				report.Failures++
				report.Failed = append(report.Failed, fmt.Sprintf("%s: 期望 rejected，实际 accepted: %s", c.ID, canonical))
			}
		}
		if c.CanonicalSameAs != "" {
			ref, ok := canonicalByID[c.CanonicalSameAs]
			switch {
			case !ok:
				report.Failures++
				report.Failed = append(report.Failed, fmt.Sprintf("%s: canonical_same_as %q 未被接受，无比较基准", c.ID, c.CanonicalSameAs))
			case res.Status == "accepted" && res.Canonical != ref:
				report.Failures++
				report.Failed = append(report.Failed, fmt.Sprintf("%s: canonical %q 与 %q 的 %q 不一致", c.ID, res.Canonical, c.CanonicalSameAs, ref))
			}
		}
		report.Cases = append(report.Cases, res)
	}
	code := 0
	if report.Failures > 0 {
		code = 1
	}
	finish(code)
}
