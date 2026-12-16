package client

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/zlxlabs/agent-remote-use/internal/tlspin"
	"github.com/zlxlabs/agent-remote-use/proto"
)

type Param struct {
	Name     string
	Flag     string
	Required bool
	Schema   string
	Help     string
}

type Env struct {
	connections *connectionHolder
	Gateway     string
	Token       string
	Context     context.Context
	// Pin 是可选的网关公钥指纹（ARU_GATEWAY_PIN / --gateway-pin）。
	Pin    string
	Stdout io.Writer
	Stderr io.Writer
	// StdoutTTY 表示 Stdout 连着交互终端，只在 CLI 入口（RunCLI）判定后
	// 传入；MCP（aru mcp）恒为 false——它的 stdio 是 JSON-RPC 通道，
	// 不是给人看的输出。操作表 Run 只认这个字段，不自己探测终端。
	StdoutTTY bool
}

type Op struct {
	Name    string
	Use     string
	Summary string
	Params  []Param
	// Positional 是可选的单个位置参数名（如 `aru file put <路径>`），
	// 命中后塞进 args 再交给 Run；设计 CLI 允许 flag 写在位置参数之后。
	Positional     string
	PositionalHelp string
	// ArgsName 非空时，flag 解析后的剩余参数（含 -- 终止符之后的全部）
	// 以 \x00 连接塞进 args[ArgsName]，供变长参数的操作（aru exec 的 argv）。
	ArgsName string
	Run      func(*Env, map[string]string) error
}

// multiValue 累计可重复 flag 的每次出现（--secret-arg name=value），
// 以 \x00 连接。唯一消费者是 exec 的 --secret-arg（真值可含任意字符）。
type multiValue struct{ parts []string }

func (m *multiValue) String() string { return strings.Join(m.parts, "\x00") }

func (m *multiValue) Set(v string) error {
	m.parts = append(m.parts, v)
	return nil
}

var table []Op

func Register(op Op) { table = append(table, op) }

func Table() []Op { return append([]Op(nil), table...) }

func match(args []string) (*Op, []string) {
	var best *Op
	bestN := 0
	for i := range table {
		parts := strings.Split(table[i].Use, " ")
		if len(args) < len(parts) {
			continue
		}
		ok := true
		for j, p := range parts {
			if args[j] != p {
				ok = false
				break
			}
		}
		if ok && len(parts) > bestN {
			best = &table[i]
			bestN = len(parts)
		}
	}
	if best == nil {
		return nil, args
	}
	return best, args[bestN:]
}

func envParams() []Param {
	return []Param{
		{Name: "gateway", Flag: "gateway", Schema: "string", Help: "gateway URL (env ARU_GATEWAY)"},
		{Name: "token", Flag: "token", Schema: "string", Help: "token (env ARU_TOKEN)"},
		{Name: "gateway-pin", Flag: "gateway-pin", Schema: "string", Help: "gateway TLS pin, sha256:<64 hex> (env ARU_GATEWAY_PIN)"},
	}
}

// client carries the session connection holder into each ordinary operation.
func (env *Env) client() *Client {
	return &Client{Gateway: env.Gateway, Token: env.Token, Pin: env.Pin, connections: env.connections}
}

// envClient 用 CLI/MCP 环境的网关与 pin 构造带超时的客户端，操作表 Run
// 共用这一个构造点（唯一的例外入口都在 tlspin.PinnedHTTPClient）。
func envClient(env *Env, timeout time.Duration) (*Client, error) {
	c := env.client()
	if err := c.missingConnection(); err != nil {
		return nil, err
	}
	var hc *http.Client
	var err error
	if env.connections == nil {
		hc, err = tlspin.PinnedHTTPClient(env.Gateway, env.Pin, timeout)
	} else {
		hc, err = c.http()
	}
	if err != nil {
		return nil, err
	}
	requestClient := *hc
	requestClient.Timeout = timeout
	c.HTTP = &requestClient
	return c, nil
}

func flagTakesValue(op *Op, name string) (known, takes bool) {
	if name == "h" || name == "help" {
		return true, false
	}
	if name == "gateway" || name == "token" || name == "gateway-pin" {
		return true, true
	}
	for _, p := range op.Params {
		if p.Flag == name {
			return true, p.Schema != "bool"
		}
	}
	return false, false
}

func parseFlagToken(tok string) (name, inline string, hasInline, isFlag bool) {
	if tok == "-" || !strings.HasPrefix(tok, "-") {
		return "", "", false, false
	}
	s := tok
	if strings.HasPrefix(s, "--") {
		s = s[2:]
	} else {
		s = s[1:]
	}
	if s == "" {
		return "", "", false, false
	}
	if i := strings.IndexByte(s, '='); i >= 0 {
		return s[:i], s[i+1:], true, true
	}
	return s, "", false, true
}

// splitCLIArgs 先按旗标定义消费旗标及其值，再收集位置参数。
// 这样 `aru file put --lease L1 ./a.txt` 不会把 L1 当成文件名。
func splitCLIArgs(op *Op, rest []string) (flags, positionals []string, help bool) {
	i := 0
	sawPositional := false
	for i < len(rest) {
		a := rest[i]
		if a == "--" {
			positionals = append(positionals, rest[i+1:]...)
			break
		}
		name, _, hasInline, isFlag := parseFlagToken(a)
		if isFlag && !(op.ArgsName != "" && sawPositional) {
			if name == "h" || name == "help" {
				return nil, nil, true
			}
			known, takes := flagTakesValue(op, name)
			flags = append(flags, a)
			if hasInline || !takes || !known || i+1 >= len(rest) {
				i++
				continue
			}
			flags = append(flags, rest[i+1])
			i += 2
			continue
		}
		positionals = append(positionals, a)
		sawPositional = true
		i++
	}
	return flags, positionals, false
}

func cliExitError(err error) int {
	fmt.Fprintln(os.Stderr, err.Error())
	return 2
}

// stdoutIsTerminal 探测 w 是否交互终端；Stat 失败按非终端处理（走 JSON）。
func stdoutIsTerminal(w *os.File) bool {
	fi, err := w.Stat()
	return err == nil && fi.Mode()&os.ModeCharDevice != 0
}

func RunCLI(args []string) int {
	op, rest := match(args)
	if op == nil {
		fmt.Fprintf(os.Stderr, "unknown command: %s\n", strings.Join(args, " "))
		return 2
	}
	flags, positionals, help := splitCLIArgs(op, rest)
	if help {
		WriteOpHelp(os.Stdout, *op)
		return 0
	}
	fs := flag.NewFlagSet(op.Use, flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	fs.Usage = func() {}
	gateway := fs.String("gateway", "", "")
	gatewayPin := fs.String("gateway-pin", "", "")
	token := fs.String("token", "", "")
	vals := make(map[string]*string)
	bools := make(map[string]*bool)
	multis := make(map[string]*multiValue)
	for _, p := range op.Params {
		switch p.Schema {
		case "bool":
			bools[p.Name] = fs.Bool(p.Flag, false, "")
		case "multi":
			multis[p.Name] = &multiValue{}
			fs.Var(multis[p.Name], p.Flag, "")
		default:
			vals[p.Name] = fs.String(p.Flag, "", "")
		}
	}
	if err := fs.Parse(flags); err != nil {
		if err == flag.ErrHelp {
			WriteOpHelp(os.Stdout, *op)
			return 0
		}
		return 2
	}
	if leftover := fs.Args(); len(leftover) > 0 {
		return cliExitError(proto.NewError(proto.BAD_REQUEST, "unexpected argument "+leftover[0]))
	}
	// 连接三字段的唯一解析点：标志 > 环境变量 > config.json（§4）。
	// CLI 与 MCP（aru mcp op）都经此处，坏配置 fail fast。
	gw, tok, pin, err := resolveConn(*gateway, *token, *gatewayPin)
	if err != nil {
		return cliExitError(err)
	}
	*gateway, *token, *gatewayPin = gw, tok, pin
	if op.Positional != "" {
		switch len(positionals) {
		case 0:
			fmt.Fprintf(os.Stderr, "usage: aru %s <%s>\n", op.Use, op.Positional)
			return 2
		case 1:
		default:
			return cliExitError(proto.NewError(proto.BAD_REQUEST, "unexpected argument "+positionals[1]))
		}
	} else if op.ArgsName == "" && len(positionals) > 0 {
		return cliExitError(proto.NewError(proto.BAD_REQUEST, "unexpected argument "+positionals[0]))
	}
	got := make(map[string]string)
	for _, p := range op.Params {
		switch p.Schema {
		case "bool":
			if *bools[p.Name] {
				got[p.Name] = "1"
			}
		case "multi":
			if s := multis[p.Name].String(); s != "" {
				got[p.Name] = s
			}
		default:
			got[p.Name] = *vals[p.Name]
		}
	}
	if op.ArgsName != "" {
		got[op.ArgsName] = strings.Join(positionals, "\x00")
	}
	fillEnvDefaults(got)
	for _, p := range op.Params {
		if p.Required && got[p.Name] == "" {
			fmt.Fprintf(os.Stderr, "missing --%s\n", p.Flag)
			return 2
		}
	}
	if op.Positional != "" {
		got[op.Positional] = positionals[0]
	}
	// 终端判定只在 CLI 层完成：单命令按 stdout 是否终端分流；mcp 模式
	// 即使 stdout 连着终端，也视作 JSON-RPC 通道而非给人看的输出。
	tty := stdoutIsTerminal(os.Stdout) && op.Name != "mcp"
	env := &Env{Gateway: *gateway, Token: *token, Pin: *gatewayPin, Stdout: os.Stdout, Stderr: os.Stderr, StdoutTTY: tty}
	// status --watch 每两秒清屏重绘，只在人看的终端有意义；非终端报
	// 参数错误（exit 2）。MCP 工具调用不经此处，由 Run 内的非终端分支兜底。
	if op.Name == "status" && got["watch"] == "1" && !tty {
		return cliExitError(proto.NewError(proto.BAD_REQUEST, "--watch requires a terminal stdout"))
	}
	if err := op.Run(env, got); err != nil {
		fmt.Fprintln(os.Stderr, err.Error())
		return 1
	}
	return 0
}

func includeEnvFlags(op Op) bool {
	if op.Run == nil {
		return false
	}
	for _, p := range op.Params {
		if p.Flag == "gateway" || p.Flag == "token" {
			return false
		}
	}
	return true
}

func WriteOpHelp(w io.Writer, op Op) {
	usage := "aru " + op.Use
	if op.Positional != "" {
		usage += " <" + op.Positional + ">"
	}
	if op.ArgsName != "" {
		usage += " -- <command> [args...]"
	}
	fmt.Fprintf(w, "usage: %s\n", usage)
	if op.Summary != "" {
		fmt.Fprintf(w, "\n%s\n", op.Summary)
	}
	if op.Positional != "" || op.ArgsName != "" {
		fmt.Fprintln(w, "\nArguments:")
		if op.Positional != "" {
			fmt.Fprintf(w, "  <%-12s> %s (required)\n", op.Positional, op.PositionalHelp)
		}
		if op.ArgsName != "" {
			help := "command and arguments after --"
			for _, p := range op.Params {
				if p.Name == op.ArgsName && p.Help != "" {
					help = p.Help
				}
			}
			fmt.Fprintf(w, "  <command> ... %s (required)\n", help)
		}
	}
	params := append([]Param(nil), op.Params...)
	if includeEnvFlags(op) {
		params = append(params, envParams()...)
	}
	var shown []Param
	for _, p := range params {
		if p.Flag == "" || (op.ArgsName != "" && p.Name == op.ArgsName) {
			continue
		}
		shown = append(shown, p)
	}
	if len(shown) == 0 {
		return
	}
	fmt.Fprintln(w, "\nFlags:")
	for _, p := range shown {
		kind := "string"
		switch p.Schema {
		case "bool":
			kind = ""
		case "json":
			kind = "json"
		case "multi":
			kind = "string"
		}
		req := ""
		if p.Required {
			req = " (required)"
		}
		label := "--" + p.Flag
		if kind != "" {
			label += " " + kind
		}
		fmt.Fprintf(w, "  %-22s %s%s\n", label, p.Help, req)
	}
}

var helpGroupOrder = []string{
	"gateway", "node", "admin", "lease", "call", "file", "exec", "evidence", "device", "status", "mcp", "version",
}

func helpGroup(use string) string {
	group, _, _ := strings.Cut(use, " ")
	return group
}

func WriteRootHelp(w io.Writer, extras []Op) {
	fmt.Fprintln(w, "usage: aru <command> [flags]")
	fmt.Fprintln(w, "")
	fmt.Fprintln(w, "Use aru <command> --help for flag details.")
	writeHelpRows(w, append(append([]Op(nil), extras...), Table()...))
}

func WriteHelpList(w io.Writer, usage string, ops []Op) {
	fmt.Fprintln(w, "usage: "+usage)
	fmt.Fprintln(w, "")
	fmt.Fprintln(w, "Use aru <command> --help for flag details.")
	writeHelpRows(w, ops)
}

func writeHelpRows(w io.Writer, ops []Op) {
	type row struct{ group, use, summary string }
	var rows []row
	for _, op := range ops {
		rows = append(rows, row{helpGroup(op.Use), op.Use, op.Summary})
	}
	rank := make(map[string]int, len(helpGroupOrder))
	for i, g := range helpGroupOrder {
		rank[g] = i
	}
	groupRank := func(g string) int {
		if i, ok := rank[g]; ok {
			return i
		}
		return len(rank)
	}
	sort.SliceStable(rows, func(i, j int) bool {
		ri, rj := groupRank(rows[i].group), groupRank(rows[j].group)
		if ri != rj {
			return ri < rj
		}
		return rows[i].use < rows[j].use
	})
	cur := ""
	for _, r := range rows {
		if r.group != cur {
			cur = r.group
			fmt.Fprintf(w, "\n%s\n", cur)
		}
		fmt.Fprintf(w, "  %-28s %s\n", r.use, r.summary)
	}
}

// fillEnvDefaults 把操作表里空的 lease 参数填成 ARU_LEASE。
// 显式值（CLI --lease / MCP arguments.lease）优先；操作表无 lease 参数时不写入。
func fillEnvDefaults(got map[string]string) {
	if _, ok := got["lease"]; ok && got["lease"] == "" {
		got["lease"] = os.Getenv("ARU_LEASE")
	}
}

func printJSON(env *Env, v any) error {
	enc := json.NewEncoder(env.Stdout)
	enc.SetEscapeHTML(false)
	return enc.Encode(v)
}
