// Package desktop 是测试用假 agent-desktop CLI：按录制形状校验 argv 并回放
// 固定 stdout。由消费方测试二进制的 TestMain 在 ARU_TEST_FAKE=desktop 时调用 Main。
package desktop

import (
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// Main 按 argv 写 capture 文件并按 ARU_FAKE_MODE 回放 stdout。argv 允许带
// 测试二进制包装前缀（-test.run=^$ --）。
func Main() {
	argv := unwrapHelperArgs(os.Args[1:])
	if err := validateArgv(argv); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	out := os.Getenv("ARU_ARGV_FILE")
	if out == "" {
		out = filepath.Join(filepath.Dir(os.Args[0]), "argv.bin")
	}
	f, err := os.Create(out)
	if err != nil {
		os.Exit(2)
	}
	for _, a := range argv {
		var n [4]byte
		binary.BigEndian.PutUint32(n[:], uint32(len(a)))
		_, _ = f.Write(n[:])
		_, _ = f.Write([]byte(a))
	}
	_ = f.Close()

	switch os.Getenv("ARU_FAKE_MODE") {
	case "perm":
		// 取自 adapter/desktop/testdata/surface_read_retry_safe.json 的嵌套错误形状；
		// perm 模拟普通拒绝，不回放 AX -25211 专属的详情和重试标记。
		_, _ = os.Stdout.WriteString(`{"command":"list-windows","error":{"code":"PERM_DENIED"},"ok":false,"version":"2.5"}` + "\n")
		os.Exit(1)
	case "probe-error-file":
		data, err := os.ReadFile(os.Getenv("ARU_DESKTOP_PROBE_ERROR_FILE"))
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
		if _, err := os.Stdout.Write(data); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
		os.Exit(1)
	case "offscreen":
		_, _ = os.Stdout.WriteString(`{"ok":false,"code":"ACTION_FAILED","reason":"offscreen"}`)
	case "big":
		blob := strings.Repeat("a", 400*1024)
		_, _ = os.Stdout.WriteString(`{"ok":true,"blob":"` + blob + `"}`)
	case "windows":
		_, _ = os.Stdout.WriteString(`{"command":"list-windows","data":[{"id":"1","title":"Synthetic title","app_name":"Synthetic app","pid":1,"bounds":{},"is_focused":false,"visible":true,"accessible":true,"process_instance":"synthetic-process"}],"ok":true,"version":"1.0.2"}`)
	case "no-accessible":
		_, _ = os.Stdout.WriteString(`{"command":"list-windows","data":[{"id":"synthetic-inaccessible","accessible":false}],"ok":true,"version":"1.0.2"}`)
	case "empty":
		_, _ = os.Stdout.WriteString(`{"command":"list-windows","data":[],"ok":true,"version":"1.0.2"}`)
	case "garbage":
		_, _ = os.Stdout.WriteString("this is not json at all")
	case "nowindows":
		_, _ = os.Stdout.WriteString(`{"command":"list-windows","ok":true,"version":"1.0.2"}`)
	case "no-id":
		_, _ = os.Stdout.WriteString(`{"command":"list-windows","data":[{"title":"Synthetic title"}],"ok":true,"version":"1.0.2"}`)
	case "fail":
		_, _ = os.Stderr.WriteString("upstream backend crashed on startup")
		os.Exit(3)
	default:
		_, _ = os.Stdout.WriteString(`{"ok":true}`)
	}
}

func validateArgv(argv []string) error {
	allowed := map[string]string{
		"list-windows": " --app ", "snapshot": " --window-id --app --max-depth -i ",
		"screenshot": " --window-id --app ", "set-value": " --headed ", "get": " --property ",
		"press": " --app --window-id --headed ", "type": " --headed ", "clear": " ",
		"click": " --headed ", "list-displays": " ", "list-apps": " ",
	}
	if len(argv) == 0 || allowed[argv[0]] == "" {
		return fmt.Errorf("unknown or missing command")
	}
	for i := 1; i < len(argv); i++ {
		arg := argv[i]
		if arg == "--" {
			return nil
		}
		if !strings.HasPrefix(arg, "-") {
			continue
		}
		if arg != "--session" && !strings.Contains(allowed[argv[0]], " "+arg+" ") {
			return fmt.Errorf("unknown option %s", arg)
		}
		if arg != "--headed" && arg != "-i" {
			i++
			if i == len(argv) {
				return fmt.Errorf("missing value for %s", arg)
			}
		}
	}
	return nil
}

func unwrapHelperArgs(args []string) []string {
	for i, a := range args {
		if a == "--" && (i == 0 || strings.HasPrefix(args[0], "-test.")) {
			return args[i+1:]
		}
	}
	return args
}
