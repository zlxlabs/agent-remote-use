package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"

	"github.com/zlxlabs/agent-remote-use/client"
	"github.com/zlxlabs/agent-remote-use/gateway"
	"github.com/zlxlabs/agent-remote-use/node"
)

func main() {
	os.Exit(run(os.Args[1:]))
}

func run(args []string) int {
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "usage: aru <gateway|node|admin|lease|call|status|version> ...")
		return 2
	}
	switch args[0] {
	case "version":
		return runVersion()
	case "gateway":
		return runGateway(args[1:])
	case "node":
		return runNode(args[1:])
	default:
		return client.RunCLI(args)
	}
}

func runGateway(args []string) int {
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "usage: aru gateway <init|run>")
		return 2
	}
	switch args[0] {
	case "init":
		{
			fs := flag.NewFlagSet("gateway init", flag.ContinueOnError)
			dataDir := fs.String("data-dir", "", "")
			if err := fs.Parse(args[1:]); err != nil {
				return 2
			}
			if *dataDir == "" {
				fmt.Fprintln(os.Stderr, "gateway init requires --data-dir")
				return 2
			}
			tok, err := gateway.Init(*dataDir)
			if err != nil {
				fmt.Fprintln(os.Stderr, err.Error())
				return 1
			}
			fmt.Println(tok)
			return 0
		}
	case "run":
		{
			fs := flag.NewFlagSet("gateway run", flag.ContinueOnError)
			listen := fs.String("listen", "", "")
			dataDir := fs.String("data-dir", "", "")
			storageLimit := fs.Int64("storage-limit", 0, "storage limit in bytes, default 20GiB")
			if err := fs.Parse(args[1:]); err != nil {
				return 2
			}
			if err := gateway.Run(*listen, *dataDir, *storageLimit); err != nil {
				fmt.Fprintln(os.Stderr, err.Error())
				return 1
			}
			return 0
		}
	default:
		fmt.Fprintln(os.Stderr, "usage: aru gateway <init|run>")
		return 2
	}
}

func resolveNodeToken(flagToken, envToken string) string {
	if flagToken != "" {
		return flagToken
	}
	return envToken
}

func runNode(args []string) int {
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "usage: aru node <run|doctor|request-permissions>")
		return 2
	}
	switch args[0] {
	case "run":
		fs := flag.NewFlagSet("node run", flag.ContinueOnError)
		gw := fs.String("gateway", "", "")
		token := fs.String("token", "", "")
		device := fs.String("device", "", "")
		dataDir := fs.String("data-dir", "", "")
		enableEcho := fs.Bool("enable-echo", false, "")
		desktopBin := fs.String("desktop-bin", "", "")
		allowExec := fs.Bool("allow-exec", false, "")
		if err := fs.Parse(args[1:]); err != nil {
			return 2
		}
		nodeToken := resolveNodeToken(*token, os.Getenv("ARU_TOKEN"))
		if nodeToken == "" {
			fmt.Fprintln(os.Stderr, "node run requires --token or ARU_TOKEN")
			return 2
		}
		n, err := node.New(node.Config{
			GatewayURL: *gw,
			Token:      nodeToken,
			Device:     *device,
			DataDir:    *dataDir,
			EnableEcho: *enableEcho,
			DesktopBin: *desktopBin,
			AllowExec:  *allowExec,
		})
		if err != nil {
			fmt.Fprintln(os.Stderr, err.Error())
			return 1
		}
		if err := n.Run(context.Background()); err != nil {
			fmt.Fprintln(os.Stderr, err.Error())
			return 1
		}
		return 0
	case "doctor":
		fs := flag.NewFlagSet("node doctor", flag.ContinueOnError)
		bin := fs.String("desktop-bin", "", "")
		if err := fs.Parse(args[1:]); err != nil {
			return 2
		}
		rep, err := node.Doctor(*bin)
		if err != nil {
			fmt.Fprintln(os.Stderr, err.Error())
			return 1
		}
		enc := json.NewEncoder(os.Stdout)
		enc.SetEscapeHTML(false)
		if err := enc.Encode(rep); err != nil {
			fmt.Fprintln(os.Stderr, err.Error())
			return 1
		}
		if !rep.OK {
			return 1
		}
		return 0
	case "request-permissions":
		fs := flag.NewFlagSet("node request-permissions", flag.ContinueOnError)
		dataDir := fs.String("data-dir", "", "")
		if err := fs.Parse(args[1:]); err != nil {
			return 2
		}
		if *dataDir == "" {
			fmt.Fprintln(os.Stderr, "node request-permissions requires --data-dir")
			return 2
		}
		return node.RequestPermissions(*dataDir)
	default:
		fmt.Fprintln(os.Stderr, "usage: aru node <run|doctor|request-permissions>")
		return 2
	}
}
