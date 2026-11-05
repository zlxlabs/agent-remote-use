package client

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/zlxlabs/agent-remote-use/proto"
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
	Run    func(*Env, map[string]string) error
}

var table []Op

func Register(op Op) { table = append(table, op) }

func Table() []Op { return append([]Op(nil), table...) }

func lookup(name string) *Op {
	for i := range table {
		if table[i].Name == name {
			return &table[i]
		}
	}
	return nil
}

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
	fs := flag.NewFlagSet(op.Use, flag.ContinueOnError)
	gateway := fs.String("gateway", os.Getenv("ARU_GATEWAY"), "")
	token := fs.String("token", os.Getenv("ARU_TOKEN"), "")
	vals := make(map[string]*string)
	for _, p := range op.Params {
		def := ""
		vals[p.Name] = fs.String(p.Flag, def, "")
	}
	if err := fs.Parse(rest); err != nil {
		return 2
	}
	got := make(map[string]string)
	for _, p := range op.Params {
		got[p.Name] = *vals[p.Name]
		if p.Required && got[p.Name] == "" {
			fmt.Fprintf(os.Stderr, "missing --%s\n", p.Flag)
			return 2
		}
	}
	env := &Env{Gateway: *gateway, Token: *token, Stdout: os.Stdout, Stderr: os.Stderr}
	if err := op.Run(env, got); err != nil {
		fmt.Fprintln(os.Stderr, err.Error())
		if proto.Is(err, proto.CALL_ID_CONFLICT) || proto.Is(err, proto.BUSY) {
			return 1
		}
		return 1
	}
	return 0
}

func printJSON(env *Env, v any) error {
	enc := json.NewEncoder(env.Stdout)
	enc.SetEscapeHTML(false)
	return enc.Encode(v)
}
