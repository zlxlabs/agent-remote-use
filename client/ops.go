package client

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
)

type Param struct {
	Name     string
	Flag     string
	Required bool
	Schema   string
}

type Env struct {
	Gateway string
	Token   string
	Stdout  io.Writer
	Stderr  io.Writer
}

type Op struct {
	Name   string
	Use    string
	Params []Param
	// Positional 是可选的单个位置参数名（如 `aru file put <路径>`），
	// 命中后塞进 args 再交给 Run；设计 CLI 允许 flag 写在位置参数之后。
	Positional string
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

func RunCLI(args []string) int {
	op, rest := match(args)
	if op == nil {
		fmt.Fprintf(os.Stderr, "unknown command: %s\n", strings.Join(args, " "))
		return 2
	}
	// 提取位置参数：标准库 flag 在首个非 flag 参数处停止解析，
	// 而设计语法允许 flag 写在位置参数之后（aru file put ./app.zip --lease x）
	positional := ""
	filtered := make([]string, 0, len(rest))
	for _, a := range rest {
		if op.Positional != "" && positional == "" && !strings.HasPrefix(a, "-") {
			positional = a
			continue
		}
		filtered = append(filtered, a)
	}
	fs := flag.NewFlagSet(op.Use, flag.ContinueOnError)
	gateway := fs.String("gateway", "", "")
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
	if err := fs.Parse(filtered); err != nil {
		return 2
	}
	if *gateway == "" {
		*gateway = os.Getenv("ARU_GATEWAY")
	}
	if *token == "" {
		*token = os.Getenv("ARU_TOKEN")
	}
	if op.Positional != "" {
		if positional == "" {
			fmt.Fprintf(os.Stderr, "usage: aru %s <%s>\n", op.Use, op.Positional)
			return 2
		}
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
		got[op.ArgsName] = strings.Join(fs.Args(), "\x00")
	}
	fillEnvDefaults(got)
	for _, p := range op.Params {
		if p.Required && got[p.Name] == "" {
			fmt.Fprintf(os.Stderr, "missing --%s\n", p.Flag)
			return 2
		}
	}
	if op.Positional != "" {
		got[op.Positional] = positional
	}
	env := &Env{Gateway: *gateway, Token: *token, Stdout: os.Stdout, Stderr: os.Stderr}
	if err := op.Run(env, got); err != nil {
		fmt.Fprintln(os.Stderr, err.Error())
		return 1
	}
	return 0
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
