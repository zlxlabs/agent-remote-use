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
	Run        func(*Env, map[string]string) error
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
	gateway := fs.String("gateway", os.Getenv("ARU_GATEWAY"), "")
	token := fs.String("token", os.Getenv("ARU_TOKEN"), "")
	vals := make(map[string]*string)
	bools := make(map[string]*bool)
	for _, p := range op.Params {
		if p.Schema == "bool" {
			bools[p.Name] = fs.Bool(p.Flag, false, "")
			continue
		}
		vals[p.Name] = fs.String(p.Flag, "", "")
	}
	if err := fs.Parse(filtered); err != nil {
		return 2
	}
	if op.Positional != "" {
		if positional == "" {
			fmt.Fprintf(os.Stderr, "usage: aru %s <%s>\n", op.Use, op.Positional)
			return 2
		}
	}
	got := make(map[string]string)
	for _, p := range op.Params {
		if p.Schema == "bool" {
			if *bools[p.Name] {
				got[p.Name] = "1"
			}
			continue
		}
		got[p.Name] = *vals[p.Name]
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
