# agent-remote-use (aru)

**Status:** alpha / pre-release · **License:** [Apache-2.0](LICENSE) · **[中文说明](README.zh-CN.md)**

`aru` is a thin gateway that lets several AI agents share a few real Windows, macOS,
and Linux machines safely. Agents borrow a device through a lease, drive its desktop
or logged-in browser profiles, exchange files, and return it — and every step is
authenticated and auditable. "Verified on a real Windows box" stops being a verbal
claim and becomes evidence you can check.

## Why

Teams running AI agents need real desktops and real logged-in browsers for verification
and day-to-day work. Today the upstream computer-use and browser-use tools listen on
`127.0.0.1` only, so they are reachable from just one machine; wiring them to a shared
network usually means unauthenticated endpoints and no mutual exclusion. `aru` keeps the
upstream tools exactly where they are and adds a thin layer that does five things and
nothing else:

1. **Authentication** — three token kinds (`agent`, `node`, `admin`), stored hashed,
   revocable.
2. **Leases** — mutual exclusion per device: the desktop lease is exclusive; each
   browser profile has a single holder at a time; different profiles can run in
   parallel.
3. **Forwarding** — tool calls are forwarded to the device's node verbatim; `aru`
   does not invent a unified action vocabulary, adapters do the translation.
4. **Files** — byte-checked upload/download tied to the lease, so builds and
   artifacts reach the device without human copy-run.
5. **Audit** — every call is recorded with who, what, where, and how long.

Desktop and browser actions stay with upstream open-source tools (agent-desktop,
cua-driver, WebBridge, ego), plugged in as adapters.

## When it fits, when it does not

**Fits:**

- Typical path: the Agent runs on a Mac and remotely drives a Windows PC or another
  Mac. You do not install `aru` on a computer that is only used locally.
- Your agents (CLI or MCP clients) need real Windows/macOS/Linux desktops and logged-in
  browser profiles, and several of them share a handful of machines.
- Mobile targets: an iOS simulator, an Android emulator, or a USB-connected Android
  phone, hosted by a Mac node and driven through the agent-device adapter.
- Everything lives in a private overlay network such as Tailscale. The gateway speaks
  plain HTTP and has no built-in TLS; it is meant to sit inside a trusted network with
  ACLs, not on the public internet.

**Does not fit (first version):**

- A single local computer: the Agent and the desktop already share loopback; do not
  install `aru`.
- Public-internet exposure.
- Headless machines: nodes must run inside a logged-in, unlocked desktop session.
  Devices need auto-login and must not auto-lock; on Windows/macOS a locked screen
  reports the device unavailable, while the Linux node does not detect
  lock/non-interactive sessions.
- OIDC/SSO, a web console, live screen viewing or human takeover, gateway
  high-availability, VM snapshot rollback, session handover, fine-grained policy
  engines are explicitly out of scope for v1.

## Architecture

One Go binary, three run modes: `gateway`, `node`, and the client commands. Nodes dial
*out* to the gateway; devices open no inbound ports, and upstream tools only listen on
loopback.

```mermaid
flowchart LR
    AG["AI agents<br/>(aru CLI or stdio MCP)"]
    G["aru gateway<br/>auth / leases / forwarding / files / audit"]
    N["aru node<br/>in the logged-in desktop session"]
    U["upstream tools, loopback only<br/>desktop: agent-desktop, cua-driver<br/>browser: WebBridge, ego<br/>exec: child processes (opt-in)"]
    AG -- "HTTP + agent token<br/>lease / call / file / evidence" --> G
    N -- "outbound WebSocket + node token" --> G
    N -- "127.0.0.1 only" --> U
```

The gateway keeps leases and audit in SQLite plus a file store on local disk. Every
call carries a unique ID and is executed at most once — never automatically retried; a
dropped connection surfaces as `RESULT_UNKNOWN`, and the agent decides what to do next.

## Security model

- Nodes connect out to the gateway; devices expose no ports. Nothing on the device is
  reachable from the network except through the gateway.
- Upstream tools keep listening on `127.0.0.1`; `aru node doctor` verifies this and
  reports the device unavailable otherwise.
- Tokens are stored hashed only, shown once at creation, and revocable.
- Audit stores an HMAC of tool parameters by default; each adapter declares the few
  fields that may be recorded in plaintext.
- `raw` is authorized only by the agent token capability. `exec` (running commands
  on the device) is off by default and only works when both the node and the agent
  token enable it.
- Calls are at-most-once: duplicate call IDs never re-execute, and there are no
  automatic retries anywhere.

The trust boundary is "which token may touch which device"; it guards against mistakes,
not against malicious agents holding legitimate tokens. See the design document for the
full trust model and accepted risks.

## Status and adapters

Alpha / pre-release. The desktop, browser (WebBridge and ego), and cua-driver paths
have been exercised on real macOS and Windows machines; per-release details live on the
[Releases page](https://github.com/zlxlabs/agent-remote-use/releases). Single binaries
build for linux/darwin/windows on amd64/arm64.

| Resource | Adapter | Upstream | Deploy | Notes |
|---|---|---|---|---|
| `desktop:agent-desktop` | built-in | [agent-desktop](https://github.com/vercel-labs/agent-desktop) | [Mac](docs/deploy.md#mac-node) / [Windows](docs/deploy.md#windows-node) | Default desktop backend. Mutually exclusive with `desktop:cua` on the same device. |
| `desktop:cua` | built-in | [cua-driver](https://github.com/trycua/cua) | [cua-driver](docs/deploy.md#cua-driver-desktop-backend-optional) | Optional second desktop backend. Cannot be leased at the same time as agent-desktop. |
| `browser:webbridge:<profile>` | built-in | [WebBridge](https://www.kimi.com/en/features/webbridge) (closed-source) | [WebBridge](docs/deploy.md#webbridge-configuration) | Uses an already-logged-in Chrome plus a browser extension. |
| `browser:ego:<profile>` | built-in | [ego](https://github.com/citrolabs/ego-lite) (ego itself is closed-source; the repo is skills and docs) | [ego](docs/deploy.md#ego-browser-configuration) | Each profile has its own data directory. The node needs `--allow-exec`, and the token needs the `exec` capability. |
| `ios-sim` / `android-emu` / `android-phone` | built-in | [agent-device](https://github.com/callstack/agent-device) | [agentdevice](docs/deploy.md#agentdevice-ios-simulator-android-emulator-android-phone-optional) | Hosted by the Mac node; Android phone over USB. |
| `exec` | built-in | — | — | process execution, opt-in on both ends |
| `echo` | built-in | — | — | test double used by the test suite and the quick start below |

## Quick start, no real devices needed

You can run the whole loop — lease, call, release — on one machine with the
built-in echo adapter. No desktop, browser, or upstream tool involved.
The `--platform linux` device below is just a label for this echo demo; no real desktop
node is involved.

Build a binary for the current host (no local Go needed). Pass the host OS/arch
into Docker; if the host already has Go 1.25, run `CGO_ENABLED=0 go build -o aru ./cmd/aru`
instead (on Windows the output is `aru.exe`).

Docker `-e GOOS=` / `-e GOARCH=` values: Linux `linux`/`amd64` or `arm64`; macOS
`darwin`/`arm64` (Intel: `amd64`); Windows `windows`/`amd64`.

```bash
docker run --rm --user "$(id -u):$(id -g)" -e HOME=/tmp -e GOFLAGS=-buildvcs=false \
  -e GOOS=<host-goos> -e GOARCH=<host-goarch> \
  -v "$PWD":/src -w /src golang:1.25 \
  bash -ec 'CGO_ENABLED=0 go build -o aru ./cmd/aru'
./aru version   # → aru dev protocol 4
```

Initialize and start a gateway (terminal 1):

```bash
./aru gateway init --data-dir "$HOME/aru-demo/gw"
# prints the admin token once and writes it to "$HOME/aru-demo/gw/admin.token" (0600)
./aru gateway run --listen 127.0.0.1:8090 --data-dir "$HOME/aru-demo/gw"
# … listening on 127.0.0.1:8090
```

Register a demo device and an agent token (terminal 2, admin token required):

```bash
export ARU_GATEWAY=http://127.0.0.1:8090 ARU_TOKEN=<admin token>
./aru admin device add --name dev1 --platform linux
# {"name":"dev1","platform":"linux","tags":null,"token":"aru_node_…"}
./aru admin token create --kind agent --user agent-a --resources dev1:echo
# {…,"token":"aru_agent_…"}
```

Start a node that offers only the echo resource (terminal 3):

```bash
./aru node run --gateway http://127.0.0.1:8090 \
  --token <node token from device add> --device dev1 \
  --data-dir "$HOME/aru-demo/node" --enable-echo
# … device=dev1 connected boot_id=boot_…
```

Run the loop (terminal 2, agent token):

```bash
export ARU_GATEWAY=http://127.0.0.1:8090 ARU_TOKEN=<agent token>
./aru lease acquire --device dev1 --resource echo
# {"lease_id":"l_…","resources":["echo"],"ttl_seconds":900,…}
./aru call --lease <lease-id> --resource echo --tool echo \
  --params '{"message":"hello from aru"}'
# {"call_id":"c_…","result":{"params":{"message":"hello from aru"},"tool":"echo"},
#  "status":"SUCCEEDED"}
./aru lease release --lease <lease-id>
# {…"reclaim_pending":true,"reclaim_reason":"release"…}
./aru status
# dev1 shows status "online"
```

Ctrl-C stops the gateway and node; `rm -rf "$HOME/aru-demo"` cleans up. Tokens are
shown once — save them before moving on.

## Real deployment

Typical two-machine path: run the gateway in the foreground on the Mac that hosts the
Agent (`aru gateway init` / `gateway run`), and put the node on Windows
(`install-node.ps1`) or another Mac. The gateway listens on the overlay address — never
give the remote node `127.0.0.1`. Agent tokens stay on the Mac. Closing the Mac lid
suspends the gateway without the startup downtime extension, so leases that pass their
expiry during sleep are lost. Borrowing the local desktop on that same Mac is allowed
but not the recommended default: a reboot, a closed lid, or an Agent action on that
machine takes the gateway and the node down together.

24-hour always-on still uses a Linux gateway with systemd. Gateway, node, and client
must use the same Release and are upgraded as a group; mismatched versions are
unsupported. Windows nodes:
`.\install-node.ps1 -Gateway http://<mac-overlay-ip>:8080 -Device win1 -TokenFile <token-file> -AgentDesktopExe <agent-desktop.exe> -AruExe aru_<version>_windows_<arch>.exe`
(add `-AllowExec` only if agents should run commands). Clients that cannot run a CLI
can attach via stdio MCP (`aru mcp`); see
[docs/deploy.md](docs/deploy.md#mcp-stdio) for the config shape and `initialize` /
`tools/list` check. Short path:
**[docs/deploy.md](docs/deploy.md#short-path-mac-controlling-windows-or-another-mac)**.
24-hour Linux:
**[docs/deploy.md](docs/deploy.md#gateway-always-on-linux-single-binary-with-systemd)**.

## Third-party upstream components

Versions are the ones [docs/deploy.md](docs/deploy.md) currently pins or documents;
fixed versions keep checksum verification and rollbacks possible.

| Component | Purpose | Needed for | Pinned version | License |
|---|---|---|---|---|
| [agent-desktop](https://github.com/vercel-labs/agent-desktop) | `desktop:agent-desktop` resource | desktop control | 1.0.2 | see upstream |
| [cua-driver](https://github.com/trycua/cua) | optional second desktop backend | `desktop:cua` | `cua-driver-rs-v0.41.2` | MIT |
| [WebBridge](https://www.kimi.com/en/features/webbridge) daemon + browser extension (closed-source) | `browser:webbridge:<profile>` | browser control | daemon 2.0.32, see docs/deploy.md | closed-source |
| [ego](https://github.com/citrolabs/ego-lite) (ego itself is closed-source; the repo is skills and docs) | alternative `browser:ego:<profile>` backend | browser control | unverified, see docs/deploy.md | closed-source |

## Development

No Go toolchain on the host required — both targets run in a Docker `golang:1.25`
image:

```bash
make lint   # gofmt, go vet, cross-builds for the three release targets
make test   # go test -race ./...
```

`make dist VERSION=x.y.z` produces the six release binaries and a `SHA256SUMS`. See
[CONTRIBUTING.md](CONTRIBUTING.md) to get started, and the
[design document](docs/designs/agent-remote-use.md) for the authoritative design,
acceptance counter-examples, and real-device verification records.

## License

Licensed under [Apache-2.0](LICENSE). Please report security issues responsibly via
[SECURITY.md](SECURITY.md) instead of opening a public issue.
