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

func extraHelpOps() []client.Op {
	return []client.Op{
		{Use: "gateway init", Summary: "Initialize gateway data and print the admin token."},
		{Use: "gateway run", Summary: "Run the gateway HTTP server."},
		{Use: "gateway tls-pin", Summary: "Print the pin of the gateway TLS identity in a data directory."},
		{Use: "node run", Summary: "Run a device node and connect to the gateway."},
		{Use: "node doctor", Summary: "Check desktop permissions and print a JSON report."},
		{Use: "node request-permissions", Summary: "Request macOS permissions needed by the node."},
		{Use: "version", Summary: "Print aru and protocol version."},
	}
}

func wantsHelp(args []string) bool {
	for _, a := range args {
		if a == "--" {
			return false
		}
		if a == "--help" || a == "-h" {
			return true
		}
	}
	return false
}

func parseOrHelp(fs *flag.FlagSet, use, summary string, args []string) int {
	if wantsHelp(args) {
		fmt.Fprintf(os.Stdout, "usage: aru %s\n\n%s\n", use, summary)
		fs.SetOutput(os.Stdout)
		fs.PrintDefaults()
		return 0
	}
	if err := fs.Parse(args); err != nil {
		return 2
	}
	return -1
}

func run(args []string) int {
	if len(args) == 0 || (len(args) == 1 && (args[0] == "--help" || args[0] == "-h" || args[0] == "help")) {
		client.WriteRootHelp(os.Stdout, extraHelpOps())
		return 0
	}
	switch args[0] {
	case "version":
		if wantsHelp(args[1:]) {
			client.WriteOpHelp(os.Stdout, extraHelpOps()[6])
			return 0
		}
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
		fmt.Fprintln(os.Stderr, "usage: aru gateway <init|run|tls-pin>")
		return 2
	}
	switch args[0] {
	case "init":
		{
			fs := flag.NewFlagSet("gateway init", flag.ContinueOnError)
			dataDir := fs.String("data-dir", "", "gateway data directory")
			if code := parseOrHelp(fs, "gateway init", extraHelpOps()[0].Summary, args[1:]); code >= 0 {
				return code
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
			listen := fs.String("listen", "", "listen address, for example 127.0.0.1:0")
			dataDir := fs.String("data-dir", "", "gateway data directory")
			storageLimit := fs.Int64("storage-limit", 0, "storage limit in bytes, default 20GiB")
			tlsEnabled := fs.Bool("tls", false, "serve HTTPS with a self-generated long-lived identity (key and cert under <data-dir>/tls/)")
			if code := parseOrHelp(fs, "gateway run", extraHelpOps()[1].Summary, args[1:]); code >= 0 {
				return code
			}
			if err := gateway.Run(*listen, *dataDir, *storageLimit, *tlsEnabled); err != nil {
				fmt.Fprintln(os.Stderr, err.Error())
				return 1
			}
			return 0
		}
	case "tls-pin":
		{
			fs := flag.NewFlagSet("gateway tls-pin", flag.ContinueOnError)
			dataDir := fs.String("data-dir", "", "gateway data directory")
			if code := parseOrHelp(fs, "gateway tls-pin", extraHelpOps()[2].Summary, args[1:]); code >= 0 {
				return code
			}
			if *dataDir == "" {
				fmt.Fprintln(os.Stderr, "gateway tls-pin requires --data-dir")
				return 2
			}
			pin, err := gateway.TLSPin(*dataDir)
			if err != nil {
				fmt.Fprintln(os.Stderr, err.Error())
				return 1
			}
			fmt.Println(pin)
			return 0
		}
	default:
		if args[0] == "--help" || args[0] == "-h" {
			client.WriteHelpList(os.Stdout, "aru gateway <init|run|tls-pin>", extraHelpOps()[:3])
			return 0
		}
		fmt.Fprintln(os.Stderr, "usage: aru gateway <init|run|tls-pin>")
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
		gw := fs.String("gateway", "", "gateway URL")
		token := fs.String("token", "", "node token (env ARU_TOKEN)")
		device := fs.String("device", "", "device name this node registers as")
		dataDir := fs.String("data-dir", "", "node data directory")
		enableEcho := fs.Bool("enable-echo", false, "enable the echo adapter")
		desktopBin := fs.String("desktop-bin", "", "path to the agent-desktop binary")
		allowExec := fs.Bool("allow-exec", false, "allow the exec adapter")
		gatewayPin := fs.String("gateway-pin", "", "gateway TLS pin, sha256:<64 hex>; refuse to connect without a matching certificate (env ARU_GATEWAY_PIN)")
		if code := parseOrHelp(fs, "node run", extraHelpOps()[3].Summary, args[1:]); code >= 0 {
			return code
		}
		nodeToken := resolveNodeToken(*token, os.Getenv("ARU_TOKEN"))
		if nodeToken == "" {
			fmt.Fprintln(os.Stderr, "node run requires --token or ARU_TOKEN")
			return 2
		}
		pin := *gatewayPin
		if pin == "" {
			pin = os.Getenv("ARU_GATEWAY_PIN")
		}
		n, err := node.New(node.Config{
			GatewayURL: *gw,
			Token:      nodeToken,
			Device:     *device,
			DataDir:    *dataDir,
			EnableEcho: *enableEcho,
			DesktopBin: *desktopBin,
			AllowExec:  *allowExec,
			GatewayPin: pin,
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
		bin := fs.String("desktop-bin", "", "path to the agent-desktop binary")
		if code := parseOrHelp(fs, "node doctor", extraHelpOps()[4].Summary, args[1:]); code >= 0 {
			return code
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
		dataDir := fs.String("data-dir", "", "node data directory")
		if code := parseOrHelp(fs, "node request-permissions", extraHelpOps()[5].Summary, args[1:]); code >= 0 {
			return code
		}
		if *dataDir == "" {
			fmt.Fprintln(os.Stderr, "node request-permissions requires --data-dir")
			return 2
		}
		return node.RequestPermissions(*dataDir)
	default:
		if args[0] == "--help" || args[0] == "-h" {
			client.WriteHelpList(os.Stdout, "aru node <run|doctor|request-permissions>", extraHelpOps()[3:6])
			return 0
		}
		fmt.Fprintln(os.Stderr, "usage: aru node <run|doctor|request-permissions>")
		return 2
	}
}
