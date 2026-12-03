# agent-remote-use (aru)

**Status:** 0.x · **License:** [FSL-1.1-MIT](LICENSE) · **[中文说明](README.zh-CN.md)**

`aru` is a thin gateway that lets several AI agents share a few real Windows, macOS,
and Linux machines safely. Agents borrow a device through a lease, drive its desktop
or logged-in browser profiles, exchange files, and return it — and every step is
authenticated and auditable. "Verified on a real Windows box" stops being a verbal
claim and becomes evidence you can check.

https://github.com/user-attachments/assets/7c5720c7-59cb-4893-84f4-94fa19864445

<sub>60-second overview. The animation illustrates the flow; it is not a live demo. [Download MP4](https://github.com/zlxlabs/agent-remote-use/releases/download/v0.1.0/aru-intro-en.mp4)</sub>

## Why

Teams running AI agents need real desktops and real logged-in browsers for verification
and day-to-day work. Configure upstream computer-use and browser-use tools to listen on
`127.0.0.1` before connecting them to `aru`: WebBridge's profile arguments must specify
a loopback `--addr`, and missing or non-loopback values make that resource unavailable;
the node does not scan operating-system sockets, so verify other upstreams' binding
behavior during deployment. Exposing an unauthenticated endpoint on a shared network
risks access without mutual exclusion.
`aru` keeps the upstream tools where they are and adds a thin layer that does five things
and nothing else:

1. **Authentication** — three token kinds (`agent`, `node`, `admin`), stored hashed,
   revocable.
2. **Leases** — mutual exclusion per device: the desktop lease is exclusive; each
   browser profile has a single holder at a time; different profiles can run in
   parallel.
3. **Forwarding** — tool calls are forwarded to the device's node verbatim; `aru`
   does not invent a unified action vocabulary, adapters do the translation.
4. **Files** — byte-checked upload/download tied to the lease, so builds and
   artifacts reach the device without human copy-run.
5. **Audit** — every call is recorded with who, what, where, when, and the outcome.

Desktop and browser actions stay with upstream tools (agent-desktop, cua-driver,
WebBridge, ego, and amontlabs/lcu), plugged in as adapters. The optional `desktop:lcu`
backend requires the locally installed official ChatGPT desktop app, which provides its
Codex Computer Use runtime, and supports Apple Silicon macOS only.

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
- Headless Linux machines can run gateway and client roles. Nodes that use desktop tools
  must run inside a logged-in, unlocked desktop session; Linux nodes do not detect
  lock/non-interactive sessions.
- OIDC/SSO, a web console, live screen viewing or human takeover, gateway
  high-availability, VM snapshot rollback, session handover, fine-grained policy
  engines are explicitly out of scope for v1.

## Architecture

One Go binary, three run modes: `gateway`, `node`, and the client commands. Nodes dial
*out* to the gateway; devices open no inbound ports. WebBridge's profile arguments must
specify a loopback `--addr` (missing or non-loopback values make that resource
unavailable); the node does not scan operating-system sockets, so verify other
upstreams' binding behavior during deployment.

```mermaid
flowchart LR
    AG["AI agents<br/>(aru CLI or stdio MCP)"]
    G["aru gateway<br/>auth / leases / forwarding / files / audit"]
    N["aru node<br/>in the logged-in desktop session"]
    U["upstream tools<br/>WebBridge --addr must be loopback; verify other upstreams at deploy<br/>desktop: agent-desktop, cua-driver, lcu (Apple Silicon macOS only)<br/>browser: WebBridge, ego<br/>exec: child processes (opt-in)"]
    AG -- "HTTPS + agent token<br/>lease / call / file / evidence" --> G
    N -- "outbound WSS + node token" --> G
    N -- "upstream connection; WebBridge --addr must be loopback" --> U
```

The gateway keeps leases and audit in SQLite plus a file store on local disk. Every
call carries a unique ID and is executed at most once — never automatically retried; a
dropped connection surfaces as `RESULT_UNKNOWN`, and the agent decides what to do next.

## Security model

- Nodes connect out to the gateway; devices expose no ports. Nothing on the device is
  reachable from the network except through the gateway.
- `aru up --install`, `aru up --run`, and `gateway run --tls` serve HTTPS with a
  self-generated long-lived TLS identity; clients and nodes pin that identity (SHA-256
  of its public key) and
  refuse to connect on mismatch — no plaintext fallback, no silent acceptance of new
  certificates. `gateway run` without `--tls` stays plain HTTP behind your own TLS
  reverse proxy.
- WebBridge's profile arguments must specify a loopback `--addr`; missing or
  non-loopback values make that resource unavailable. The node does not scan
  operating-system sockets, so verify other upstreams' binding behavior during
  deployment. `aru doctor` applies the same loopback check to the node's
  `webbridge.json` (check item `node-webbridge-loopback`; the item is omitted
  when no webbridge.json is configured).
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

For agent integration, see [Connect an agent](skills/aru/SKILL.md) and the [upgrade guide](docs/deploy.md#upgrades).

0.x software. The desktop, browser (WebBridge and ego), and cua-driver paths
have been exercised on real macOS and Windows machines; per-release details live on the
[Releases page](https://github.com/zlxlabs/agent-remote-use/releases). Single binaries
build for linux/darwin/windows on amd64/arm64.

| Resource | Adapter | Upstream | Deploy | Notes |
|---|---|---|---|---|
| `desktop:agent-desktop` | built-in | [agent-desktop](https://github.com/vercel-labs/agent-desktop) | [Mac](docs/deploy.md#mac-node) / [Windows](docs/deploy.md#windows-node) | Default desktop backend. Mutually exclusive with `desktop:cua` on the same device. |
| `desktop:cua` | built-in | [cua-driver](https://github.com/trycua/cua) | [cua-driver](docs/deploy.md#cua-driver-desktop-backend-optional) | Optional second desktop backend. Cannot be leased at the same time as agent-desktop. |
| `desktop:lcu` | built-in | [amontlabs/lcu](https://github.com/amontlabs/lcu) | [macOS `desktop:lcu`](docs/deploy.md#macos-desktoplcu-backend-optional) | Optional; Apple Silicon macOS only; mutually exclusive with `desktop:agent-desktop` and `desktop:cua`; verified LCU version `0.15.0`. |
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
./aru version   # → aru dev protocol 5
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
./aru lease acquire --device dev1 --resource echo --holder demo-a
# {"lease_id":"l_…","lease":"…","resources":["echo"],"ttl_seconds":900,…}
# lease_id is the trace identifier; lease is the handle used by call/release.
./aru call --lease <lease-handle> --resource echo --tool echo \
  --params '{"message":"hello from aru"}'
# {"call_id":"c_…","result":{"params":{"message":"hello from aru"},"tool":"echo"},
#  "status":"SUCCEEDED"}
./aru lease release --lease <lease-handle>
# {…"reclaim_pending":true,"reclaim_reason":"release"…}
./aru status
# dev1 shows status "online"
```

Ctrl-C stops the gateway and node; `rm -rf "$HOME/aru-demo"` cleans up. Tokens are
shown once — save them before moving on.

## Let your Agent set it up

Ask Claude Code, Codex, or Cursor to handle the control-machine work. Keep the trust-root steps in your hands:

```text
Set up aru as a control machine for me. Start by reading the deployment guide at https://raw.githubusercontent.com/zlxlabs/agent-remote-use/main/docs/deploy.md and the Agent Skill at https://raw.githubusercontent.com/zlxlabs/agent-remote-use/main/skills/aru/SKILL.md. The public repository is https://github.com/zlxlabs/agent-remote-use. Install the control role with:
curl -fsSL https://github.com/zlxlabs/agent-remote-use/releases/latest/download/install.sh | ARU_ROLE=control sh
Then help me inspect this machine and install and start the aru control endpoint and its MCP/Skill integration. If I need to approve `aru pair`, run `aru join` on another device, or respond to an operating-system permission prompt, stop and give me the exact command or approval needed. After I confirm, help me verify with `aru doctor --device <name> --test`. Do not bypass certificate pinning or security prompts.
```

| Agent can do | You must do |
|---|---|
| Install/control gateway, configure MCP, run diagnostics, create scoped tokens | Approve `aru pair`; run `aru join` with the one-time invitation; approve macOS signing/TCC (Accessibility and Screen Recording) and Windows SmartScreen/UAC or interactive-desktop prompts |

After setup, see the [daily-use quick reference](docs/usage.md). Full deployment steps: [Real deployment](docs/deploy.md).

## Real deployment

Use five steps across the control machine, target device, and client; install the
same release on all three before pairing. The **control machine** (Mac or Linux)
hosts the gateway; the **target machine** (Windows, macOS, or Linux) is driven by
your agent. `aru up` uses [Tailscale](https://tailscale.com) addresses when available
and serves HTTPS with its own pinned TLS identity on private addresses. For cross-network
access, install Tailscale on every machine that needs to reach the gateway.

1. **Control machine: install aru and keep the gateway running** (`~/.local/bin`; add
   the directory to `PATH` if needed):

   ```bash
   curl -fsSL https://github.com/zlxlabs/agent-remote-use/releases/latest/download/install.sh | ARU_ROLE=control sh
   aru up --install
   ```

   The control install skips agent-desktop and code-signing setup. `aru up --install`
   installs a macOS user LaunchAgent or Linux systemd user service and starts the TLS
   gateway; it keeps running after the terminal closes. User services need automatic
   login: after reboot, the gateway returns only after you log in. Closing the lid
   suspends the Mac and leases that expire during sleep are lost. Use `aru up --run`
   only for foreground debugging.

2. **Control machine: create an invitation.**

   ```bash
   aru pair
   ```

   `aru pair` first prints macOS and Windows install commands pinned to the control
   binary's release, then prints the single-use `aru1:` invitation and waits. Use the
   printed command on the target to keep versions aligned; the invite expires after
   10 minutes.

3. **Target machine: install that release and join.** Run the install command printed
   by step 2, then:

   ```bash
   aru join
   ```

   On Windows, the installer verifies the aru binary against `SHA256SUMS` and the
   agent-desktop archive against its pinned SHA-256; the binaries are unsigned and
   SmartScreen may prompt. On macOS, the node install also installs agent-desktop,
   verifies its pinned SHA-256, and checks local signing setup (a system confirmation
   dialog appears only if the certificate is not yet trusted). Paste the invitation into
   `aru join`; it reads from stdin, verifies the
   gateway certificate pin, registers the device, and installs a persistent service.
   On macOS the node LaunchAgent also starts the permission guide: it sends one
   permission request per process start and opens the matching System Settings page
   once for each not-yet-granted item, while `aru join` displays progress for up to
   10 minutes. In System Settings, grant Accessibility and Screen Recording to the
   aru binary itself — the TCC responsible process; agent-desktop runs as its
   subprocess and inherits the grant — not to agent-desktop. If permissions remain
   incomplete, the service still runs and you can diagnose it later. Re-running `aru join` on an old manual Mac/Windows setup replaces its
   `com.zlxlabs.aru-node` LaunchAgent or `aru-node` scheduled task; the old node-token
   file is not deleted. Service definitions contain no
   tokens, gateway address, or pin. Pair prints install commands for macOS and
   Windows; for Linux, install the same release before `aru join`.

4. **Control machine: approve the device.** `aru pair` shows the device, platform,
   requested resources, and that approval lets the agent see the screen, control the
   keyboard and mouse, and use the logged-in session. Answer `y` to approve (`exec` is
   never granted through pairing).
   After approval it waits up to 60 seconds for the node and prints `节点已连接` and
   the next-step command. If it times out, approval remains in effect; run `aru doctor`
   on the target machine to check its service and gateway connection.

5. **Verify and use the device.** Run one real desktop call; the test reports only the
   number of windows and releases the lease:

   ```bash
   aru doctor --device <device-name> --test
   aru status
   aru status --watch
   ```

   On a terminal, `aru status` displays a table and `--watch` refreshes it every two
   seconds; in a pipe or with `--json`, it outputs JSON. CLI lease and call example:

   ```bash
   aru lease acquire --device <device-name> --resource desktop:agent-desktop --holder demo-a
   aru call --lease <lease-handle> --resource desktop:agent-desktop --tool list-windows --params '{}'
   aru lease release --lease <lease-handle>
   ```

   For MCP clients, `aru mcp install` registers `aru mcp` as a stdio MCP server
   (Claude Code; it previews changes before writing config).

### Leave a device

Run `aru leave` on the target machine (or pass `--config <node.json>`). When the gateway is reachable, it atomically revokes the node token, removes every agent grant for the device, and disconnects the node. An active or pending-reclaim lease blocks leave without changing local files. On success, aru stops and removes its persistent service, `node.json`, and the node-token file; other data-directory files (such as `lcu.json`, cua, ego, and WebBridge configuration) are retained and listed in the output.

If the gateway connection fails, `aru leave` still removes the local node and exits nonzero with “本地已移除，控制端仍待吊销” and a compensation command. Once reachable, run `aru admin device remove --name <device>` from the control machine. A device can later rejoin with the same name, but old agent grants are not restored.

### Troubleshooting and audit

Run `aru doctor` on either control or target machine to check its configured role;
add `--json` for structured output. The node role locates the actual node.json:
explicit `--config <path>` first, then the installed node service definition
(the one `aru join --data-dir` writes), then the default data dir. For recent call audit records, run
`aru admin audit list` in the CLI with an administrator token (audit is not an MCP
operation). It returns call/lease/device/resource/tool identifiers, status, creation
time, holder user, and a parameter hash—not parameter values or result text.

Trust model: the local agent on the control machine is trusted by construction
(same user, tokens on the same disk); invitations are single-use; node tokens live
only in the target machine's node config, and the gateway stores hashes only.

## Third-party upstream components

Versions are the ones [docs/deploy.md](docs/deploy.md) currently pins or documents;
fixed versions keep checksum verification and rollbacks possible.

| Component | Purpose | Needed for | Pinned version | License |
|---|---|---|---|---|
| [agent-desktop](https://github.com/vercel-labs/agent-desktop) | `desktop:agent-desktop` resource | desktop control | 1.0.2 | see upstream |
| [cua-driver](https://github.com/trycua/cua) | optional second desktop backend | `desktop:cua` | `cua-driver-rs-v0.41.2` | MIT |
| [amontlabs/lcu](https://github.com/amontlabs/lcu) | optional visual desktop backend | `desktop:lcu` | `0.15.0` | MIT; requires the local official ChatGPT desktop app's Codex Computer Use runtime |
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
