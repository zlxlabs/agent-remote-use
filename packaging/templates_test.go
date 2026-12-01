package packaging

import (
	"encoding/json"
	"encoding/xml"
	"os"
	"regexp"
	"strings"
	"testing"
)

func TestGatewayComposeTemplate(t *testing.T) {
	data := readGatewayTemplate(t, "../deploy/docker-compose.example.yml")
	var inServices, inGateway, foundGateway bool
	var property string
	var command []string
	environment := make(map[string]bool)
	properties := make(map[string]bool)
	bareEnvName := regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

	// Read the template's block-style services and environment list, and its
	// JSON-style command array. Do not count text in comments or other services.
	for i, raw := range strings.Split(string(data), "\n") {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		indent := len(raw) - len(strings.TrimLeft(raw, " "))
		if strings.HasPrefix(raw[indent:], "\t") {
			t.Fatalf("compose line %d: tabs are not supported in indentation", i+1)
		}
		switch {
		case indent == 0:
			inServices, inGateway = line == "services:", false
		case inServices && indent == 2:
			inGateway = line == "gateway:"
			if inGateway {
				if foundGateway {
					t.Fatal("compose: duplicate services.gateway")
				}
				foundGateway = true
			}
		case inGateway && indent == 4:
			key, value, ok := strings.Cut(line, ":")
			if !ok || key == "" || properties[key] {
				t.Fatalf("compose line %d: expected a unique gateway property", i+1)
			}
			properties[key] = true
			property = key
			switch property {
			case "environment":
				if strings.TrimSpace(value) != "" {
					t.Fatal("compose gateway.environment: expected a block list of bare variable names")
				}
			case "command":
				if err := json.Unmarshal([]byte(strings.TrimSpace(value)), &command); err != nil {
					t.Fatalf("compose gateway.command: expected a string array: %v", err)
				}
				for _, arg := range command {
					if arg == "" {
						t.Fatal("compose gateway.command: empty or null argument")
					}
				}
			}
		case inGateway && property == "environment":
			name, ok := strings.CutPrefix(line, "- ")
			if indent != 6 || !ok || !bareEnvName.MatchString(name) || environment[name] {
				t.Fatalf("compose line %d: expected a unique bare environment variable in gateway.environment", i+1)
			}
			environment[name] = true
		case inGateway && (indent < 4 || property == "" || property == "command"):
			t.Fatalf("compose line %d: unexpected indentation in services.gateway", i+1)
		}
	}
	if !foundGateway {
		t.Fatal("compose: missing block-style services.gateway")
	}
	for _, name := range []string{"ARU_CALL_TIMEOUT", "ARU_ALERT_WEBHOOK_URL"} {
		if !environment[name] {
			t.Errorf("compose gateway.environment: missing %s passthrough", name)
		}
	}
	listen := gatewayTemplateFlag(t, command, "--listen")
	reason, ok := strings.CutPrefix(listen, "${ARU_LISTEN:?")
	if end := strings.IndexByte(reason, '}'); !ok || end < 0 || end != len(reason)-1 {
		t.Errorf("compose gateway.command --listen = %q, want ${ARU_LISTEN:?...}", listen)
	}
}

func TestGatewayPlistTemplate(t *testing.T) {
	data := readGatewayTemplate(t, "macos/com.zlxlabs.aru-gateway.plist")
	var plist struct {
		XMLName xml.Name `xml:"plist"`
		Items   []struct {
			XMLName xml.Name
			Entries []struct {
				XMLName  xml.Name
				Text     string     `xml:",chardata"`
				Children []struct{} `xml:",any"`
			} `xml:",any"`
		} `xml:",any"`
	}
	if err := xml.Unmarshal(data, &plist); err != nil {
		t.Fatalf("gateway plist: %v", err)
	}
	if len(plist.Items) != 1 || plist.Items[0].XMLName != (xml.Name{Local: "dict"}) {
		t.Fatal("gateway plist: expected a single top-level dict")
	}
	entries := plist.Items[0].Entries
	if len(entries)%2 != 0 {
		t.Fatal("gateway plist: expected alternating dict keys and values")
	}
	seen := make(map[string]bool)
	for i := 0; i < len(entries); i += 2 {
		key, value := entries[i], entries[i+1]
		if key.XMLName != (xml.Name{Local: "key"}) || len(key.Children) != 0 || strings.TrimSpace(key.Text) == "" || seen[key.Text] {
			t.Fatalf("gateway plist dict entry %d: expected a unique key", i/2+1)
		}
		seen[key.Text] = true
		switch value.XMLName {
		case xml.Name{Local: "string"}, xml.Name{Local: "array"}, xml.Name{Local: "true"}, xml.Name{Local: "false"}:
		default:
			t.Fatalf("gateway plist dict key %s: unsupported value element %q", key.Text, value.XMLName.Local)
		}
		if key.Text == "StandardOutPath" || key.Text == "StandardErrorPath" {
			if value.XMLName != (xml.Name{Local: "string"}) || len(value.Children) != 0 || strings.TrimSpace(value.Text) == "" {
				t.Errorf("gateway plist dict key %s: expected a nonempty string path", key.Text)
			}
		}
	}
	for _, key := range []string{"StandardOutPath", "StandardErrorPath"} {
		if !seen[key] {
			t.Errorf("gateway plist dict: missing %s", key)
		}
	}
}

func TestGatewaySystemdTemplate(t *testing.T) {
	data := readGatewayTemplate(t, "linux/aru-gateway.service")
	var section string
	var argv []string
	for i, raw := range strings.Split(string(data), "\n") {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			section = line
			continue
		}
		if section != "[Service]" {
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		if !ok || strings.HasSuffix(line, `\`) {
			t.Fatalf("gateway systemd line %d: expected a single-line assignment in [Service]", i+1)
		}
		if strings.TrimSpace(key) != "ExecStart" {
			continue
		}
		// This template uses a single executable and unquoted arguments.
		if argv != nil || strings.ContainsAny(value, "\\\"'") {
			t.Fatal("gateway systemd: expected a single ExecStart with unquoted arguments")
		}
		argv = strings.Fields(value)
		if len(argv) == 0 || !strings.HasPrefix(argv[0], "/") {
			t.Fatal("gateway systemd ExecStart: expected an absolute executable path")
		}
	}
	if argv == nil {
		t.Fatal("gateway systemd: missing [Service] ExecStart")
	}
	if listen := gatewayTemplateFlag(t, argv, "--listen"); listen != "${ARU_LISTEN}" {
		t.Errorf("gateway systemd ExecStart --listen = %q, want ${ARU_LISTEN}", listen)
	}
	gatewayTemplateFlag(t, argv, "--data-dir")
}

func readGatewayTemplate(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func gatewayTemplateFlag(t *testing.T, argv []string, flag string) string {
	t.Helper()
	var value string
	for i, arg := range argv {
		if arg == "--" {
			break
		}
		if arg == flag {
			if value != "" || i+1 == len(argv) || argv[i+1] == "" || strings.HasPrefix(argv[i+1], "-") {
				t.Fatalf("template argv: expected one %s with a value", flag)
			}
			value = argv[i+1]
		}
	}
	if value == "" {
		t.Fatalf("template argv: missing %s", flag)
	}
	return value
}
