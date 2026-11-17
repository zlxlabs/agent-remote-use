# agent-remote-use (aru)

**Status:** alpha / pre-release · **License:** [FSL-1.1-MIT](LICENSE) · **[中文说明](README.zh-CN.md)**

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
- Everything lives in a private network — a LAN, or an overlay such as Tailscale
  for cross-network access. The gateway serves HTTPS with a self-generated TLS
  identity on private addresses only (never the public internet); clients and
  nodes pin that identity.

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
    AG -- "HTTPS + agent token<br/>lease / call / file / evidence" --> G
    N -- "outbound WSS + node token" --> G
    N -- "127.0.0.1 only" --> U
```

The gateway keeps leases and audit in SQLite plus a file store on local disk. Every
call carries a unique ID and is executed at most once — never automatically retried; a
dropped connection surfaces as `RESULT_UNKNOWN`, and the agent decides what to do next.

## Security model

- Nodes connect out to the gateway; devices expose no ports. Nothing on the device is
  reachable from the network except through the gateway.
- `aru up --run` and `gateway run --tls` serve HTTPS with a self-generated long-lived
  TLS identity; clients and nodes pin that identity (SHA-256 of its public key) and
  refuse to connect on mismatch — no plaintext fallback, no silent acceptance of new
  certificates. `gateway run` without `--tls` stays plain HTTP behind your own TLS
  reverse proxy.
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

Two machines, five steps. The **control machine** — a Mac (or Linux box) where your
agent runs — hosts the gateway; the **target machine** (Windows, macOS, or Linux) is
the device your agent drives. On the same network, private LAN addresses work;
for cross-network access install [Tailscale](https://tailscale.com) on both
machines — `aru up` uses Tailscale addresses automatically when `tailscale` is
available. The gateway serves HTTPS with a self-generated TLS identity and
listens only on private addresses (never a public one); every client and node
connection is pinned to that identity.

1. **Control machine: install aru and start the gateway** (installs to
   `~/.local/bin`; add it to `PATH` if needed):

   ```bash
   curl -fsSL https://github.com/zlxlabs/agent-remote-use/releases/latest/download/install.sh | sh
   aru up --run
   ```

   `aru up --run` prepares the gateway data directory (admin token, agent token,
   TLS identity), prints the `listening on …` lines (default port 8443), and serves
   HTTPS in the foreground. Keep this terminal open. On a Mac, the first install
   automatically runs the local signing setup once (a system confirm dialog
   trusts the local self-signed certificate) before installing. Closing the Mac
   lid suspends the gateway; leases that pass their expiry during
   sleep are lost.

2. **Control machine: create the invitation** — in a second terminal:

   ```bash
   aru pair
   ```

   It prints one invite string starting with `aru1:` and then waits. Copy the
   string to the target machine; it is single-use and expires after 10 minutes.

3. **Target machine: install aru and join.**

   Windows (PowerShell; installs to `%LOCALAPPDATA%\aru\bin` and adds it to your
   user `PATH`; the binaries are not code-signed, so a SmartScreen prompt may
   appear — the installer verifies every download against `SHA256SUMS` before
   installing):

   ```powershell
   irm https://github.com/zlxlabs/agent-remote-use/releases/latest/download/install.ps1 | iex
   aru join
   ```

   macOS: run the same `curl … | sh` install command as in step 1, then `aru join`.
   Paste the invite string and press Enter — in a terminal, `aru join` prompts and
   reads one line (piped input works too), so the secret never lands in argv or
   shell history. Join verifies the gateway certificate fingerprint first, registers the
   device, and installs a persistent node service (macOS LaunchAgent / Windows
   scheduled task / Linux systemd user unit). On a device still using the old manual
   setup, running `aru join` replaces the existing macOS LaunchAgent
   `com.zlxlabs.aru-node` or Windows scheduled task `aru-node`—this is the migration
   path; the old node-token file is not deleted. The service definition contains only
   file paths — no tokens, no gateway address, no pin.

4. **Control machine: approve the device.** `aru pair` shows the device name,
   platform, and requested resources, and states what granting means: the agent
   can see the screen, control keyboard and mouse, and uses the logged-in session.
   Answer `y` to approve, `n` to reject. `exec` is never granted through pairing.

5. **Use the device from your agent.** On the control machine the agent token was
   created automatically; CLI and MCP read `~/.config/aru/config.json`, so no
   environment variables or flags are needed:

   ```bash
   aru lease acquire --device <device-name> --resource desktop:agent-desktop
   aru call --lease <lease-id> --resource desktop:agent-desktop --tool list-windows --params '{}'
   aru lease release --lease <lease-id>
   ```

   For MCP clients, `aru mcp install` registers `aru mcp` as a stdio MCP server
   (Claude Code; it previews the change before writing any config). macOS only:
   the first desktop call requires granting Accessibility and Screen Recording to
   the node and agent-desktop in System Settings — automatic permission guidance
   is a later release. Run `aru node doctor` on the target machine to see what is
   missing.

Trust model of this path: the local agent on the control machine is trusted by
construction (same user, tokens on the same disk); the invite string is single-use;
node tokens live only in the target machine's node config, and the gateway stores
hashes only.

### Legacy manual deployment (old scheme)

The manual scheme — hand-registered devices and tokens, `install-node.ps1` on
Windows, `aru-node.zsh` + LaunchAgent plist on macOS — still works; the full guide
is [docs/deploy.md](docs/deploy.md). Windows node via the Release attachment:

```powershell
.\install-node.ps1 -Gateway 'http://<gateway-ip>:8080' -Device win1 -TokenFile 'C:\secure\node-token.txt' -AgentDesktopExe 'C:\tools\agent-desktop-win32-x64.exe' -AruExe aru_<version>_windows_<arch>.exe
```

Add `-AllowExec` only if agents should run commands. Borrowing the control
machine's own desktop is allowed but not the recommended default: a reboot, a
closed lid, or an agent action on that machine takes the gateway and the node
down together. 24-hour always-on still uses a
[Linux gateway with systemd](docs/deploy.md#gateway-always-on-linux-single-binary-with-systemd).
Gateway, node, and client must use the same Release and are upgraded as a group;
mismatched versions are unsupported. Clients that cannot run a CLI can attach
via stdio MCP directly (`aru mcp`); see
[docs/deploy.md](docs/deploy.md#mcp-stdio) for the config shape and `initialize` /
`tools/list` check. Foreground gateway and user-level LaunchAgent maintenance:
[docs/deploy.md](docs/deploy.md#mac-gateway-user-level-launchagent).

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

Licensed under [FSL-1.1-MIT](LICENSE). It permits internal use, modification, and non-competing
purposes, but prohibits offering this software as a competing commercial product or service.
Each version becomes available under MIT two years after its release. Please report security
issues responsibly via [SECURITY.md](SECURITY.md) instead of opening a public issue.
