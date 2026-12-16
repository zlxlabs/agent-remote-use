# Deploying aru from scratch

English · [简体中文](deploy.zh-CN.md)

> **Adding a new device? Use the five-step flow in the README first** (`aru up --install`
> → `aru pair` → version-pinned install + `aru join` → approve → verify and use): see
> [Real deployment](../README.md#real-deployment). This guide covers gateway deployment,
> optional upstream components, upgrades, uninstall, and troubleshooting. Device installation
> uses the `install.sh` / `install.ps1` scripts followed by `aru join`.
>
> **Migrate an existing manually deployed device:**
>
> 1. The administrator confirms the device has no active leases and no quarantined resources.
> 2. The administrator runs `aru pair --replace <device>`.
> 3. On the device, run `aru join --device-name <old-device-name> --data-dir <old-data-dir> [--allow-exec]`.
>    Reuse the old data directory: `%USERPROFILE%\aru\data` on Windows, or the value of
>    `ARU_DATA_DIR` from the old macOS script. If the old deployment used `--allow-exec`,
>    pass `--allow-exec` to `aru join` as well.
> 4. The administrator approves the replacement request. Approval in replacement mode
>    does not change the device's existing authorization.
>
> Adapter configuration files (for example, `ego-profiles.json` and `lcu.json`) remain in the data
> directory and take effect in place. The old node-token file is not deleted, but its
> token has been revoked by the gateway.

`aru` consists of a gateway, one node per device, and a client on the agent side: the
gateway handles authentication, leases, forwarding, files, and audit; nodes dial out
to the gateway from a logged-in desktop session and drive the desktop tool or
WebBridge on their machine. Typical path: Agent on a Mac, node on Windows or another
Mac. 24-hour always-on still uses Linux systemd.

## Prerequisites

- A network reachable by both nodes and agents. A private overlay (such as Tailscale)
  is recommended: configure the ACL first so only expected clients can reach the
  gateway port. `aru up --install` serves pinned HTTPS on private addresses. In the
  manually configured gateway setup below, `gateway run` without `--tls` is plain HTTP:
  keep it on a private overlay or put a TLS reverse proxy in front, and never bind it publicly.
  24-hour use: one always-on Linux host (see "Gateway"). Interactive use: the Mac
  that hosts the Agent can use `aru up --install` (see "Mac gateway").
- Devices to be used have the upstream `agent-desktop` installed (plus WebBridge when
  needed) and stay logged into a desktop session; a node cannot run as a system service
  or in a container. Windows, macOS, and Linux are all supported node platforms; the
  Linux node does not detect lock/non-interactive sessions, so keep Linux devices
  logged into the graphical session.
- Gateway, nodes, and clients use the same GitHub Release and upgrade as a group;
  version mismatch is unsupported. Grab the latest v0.1.x release from
  [Releases](https://github.com/zlxlabs/agent-remote-use/releases) and replace
  `<version>` below with that version number.
- Download the single-file binary and attachments from that Release. Asset names are
  `aru_<version>_<linux|darwin|windows>_<amd64|arm64>` (`.exe` on Windows), six in
  total, plus `SHA256SUMS`. `aru version` prints one line
  `aru <version> protocol <ProtocolVersion>`; when the version was not injected at
  build time it prints `aru dev protocol <ProtocolVersion>`.

The Release attachments below match `gh release create` in `.github/workflows/release.yml` verbatim:

```
dist/*
packaging/upstream.lock.json
packaging/macos/com.zlxlabs.aru-gateway.plist
packaging/macos/aru-signing.zsh
packaging/linux/aru-gateway.service
```

After downloading, work with the basenames of those paths in your download directory
(`dist/*` expands to `SHA256SUMS` plus six `aru_<version>_<os>_<arch>` single-file
binaries). All commands below use the download-directory filenames, never the
source-tree paths.

## Upstream components

| Component | Project | Verified version | How to obtain | License |
|---|---|---|---|---|
| agent-desktop | https://github.com/vercel-labs/agent-desktop | 1.0.2 | native binary for your platform from GitHub Releases | see upstream repo |
| cua-driver | https://github.com/trycua/cua | `cua-driver-rs-v0.41.2` | see the "cua-driver" section below (fixed GitHub Releases tag, check `checksums.txt`) | MIT |
| WebBridge | https://www.kimi.com/en/features/webbridge | daemon 2.0.32 + extension 2.0.22 | closed-source; get the daemon and the browser extension from the official page | closed-source |
| ego | https://github.com/citrolabs/ego-lite | 0.6.3 (builds 14 and 17 verified in production) | the binary is closed-source; obtain ego and `ego-browser` per the official instructions in that repo (the repo itself is skills and docs) | binary closed-source |

## Gateway: always-on Linux single binary with systemd

For a logged-in user, `aru up --install` installs a user service that restarts after failures every five seconds until the gateway can start; an explicit stop stays stopped.

The following is the recommended 24-hour gateway deployment. A Mac foreground short
path is documented in [Short path: Mac controlling Windows or another Mac](#short-path-mac-controlling-windows-or-another-mac).
Keep the data directory on local disk (SQLite WAL does not work on network file
systems). The systemd template is the Release attachment `aru-gateway.service`. Verify
the chosen single binary against `SHA256SUMS` before installing:

```bash
set -o pipefail
VERSION=<version>; ARCH=amd64; ASSET="aru_${VERSION}_linux_${ARCH}"
grep -F "  ${ASSET}" SHA256SUMS | sha256sum --check -
sudo useradd --system --home-dir /var/lib/aru --create-home --shell /usr/sbin/nologin aru
sudo install -o root -g root -m 0755 "$ASSET" /usr/local/bin/aru
sudo install -d -o aru -g aru -m 0700 /var/lib/aru
sudo install -d -o root -g root -m 0755 /etc/aru
sudoedit /etc/aru/gateway.env
```

`/etc/aru/gateway.env` contains only the values you actually use, no defaults:
`ARU_DATA_DIR=/var/lib/aru`; on an overlay set `ARU_LISTEN` to `<gateway-ip>:8080`, or
to `127.0.0.1:8080` behind a TLS reverse proxy. Never let the gateway bind a public
address directly. Optionally set `ARU_ALERT_WEBHOOK_URL` to the full HTTPS URL of an
Enterprise WeChat group bot in this file; treat it as a secret and do not commit it.
When configured, quarantine alerts start after 15 minutes and repeat hourly; check the
channel with `aru admin alert test`. Then install the template and initialize the
gateway; initialization writes `admin.token` (mode `0600`) into the data directory,
and the shown-once plaintext token must be stored safely:

```sh
sudo install -o root -g root -m 0644 aru-gateway.service /etc/systemd/system/aru-gateway.service
sudo -u aru /usr/local/bin/aru gateway init --data-dir /var/lib/aru > /dev/null
sudo systemd-analyze verify /etc/systemd/system/aru-gateway.service
sudo systemctl daemon-reload
sudo systemctl enable --now aru-gateway.service
sudo systemctl is-active aru-gateway.service
```

For liveness checks, the gateway serves an unauthenticated `GET /healthz` on the same
listener as `/v1/...`; it returns `200` with the fixed text `ok` without touching the
database or node state.

After initialization, `/var/lib/aru/admin.token` on the gateway host is owned by the
`aru` user with mode `0600`. From an admin terminal, transfer it over SSH into a file
readable only by the current user, without echoing the token; the remote admin account
must be able to run `sudo -u aru cat` non-interactively:

```bash
install -d -m 0700 "$HOME/.config/aru"
umask 077
ssh '<gateway-host>' 'sudo -n -u aru cat /var/lib/aru/admin.token' > "$HOME/.config/aru/admin.token"
export ARU_GATEWAY='http://<gateway-ip>:8080'
export ARU_TOKEN="$(< "$HOME/.config/aru/admin.token")"
```

In the same admin terminal, use the `ARU_TOKEN` environment variable rather than
command-line arguments; redirect registration responses into the same
permission-protected directory and hand over the node/agent tokens they contain
securely — never into logs or source code. The gateway supports native HTTPS when
started with `--tls` (and `aru up --install` uses it); this legacy manual example runs
plain HTTP. Keep that example inside a private overlay with restrictive ACLs, or put a
TLS reverse proxy in front and bind the gateway to loopback. The node WebSocket path is
`/v1/node/ws`; the reverse proxy must forward the Upgrade header. Minimal nginx
example (certificates are provisioned by your operations):

```nginx
server {
    listen 443 ssl;
    server_name aru.example.com;
    location / {
        proxy_pass http://127.0.0.1:8080;
        proxy_http_version 1.1;
        proxy_set_header Host $host;
        proxy_set_header Upgrade $http_upgrade;
        proxy_set_header Connection "upgrade";
    }
}
```

Caddy upgrades WebSockets by default; the equivalent config is
`aru.example.com { reverse_proxy 127.0.0.1:8080 }`.

Docker is supported on Linux hosts only and binds only overlay or loopback addresses;
see [`deploy/docker-compose.example.yml`](../deploy/docker-compose.example.yml) for an
example.

## Short path: Mac controlling Windows or another Mac

For a new Mac control machine, prefer `aru up --install`; use `aru up --run` only
for foreground debugging. The user-level service survives closing the terminal, but
requires automatic login after reboot. Closing the lid suspends the Mac and leases that
expire during sleep are lost. The following commands configure a manually run gateway;
its address must not be `127.0.0.1` for a remote node. Agent tokens stay on the Mac.
Borrowing this Mac's own desktop is allowed but not the recommended default: a reboot,
a closed lid, or an Agent action on that machine takes the gateway and node down together.

On the Mac, from the Release download directory:

```bash
VERSION=<version>; ARCH=arm64 # Intel: amd64
ASSET="aru_${VERSION}_darwin_${ARCH}"
grep -F "  ${ASSET}" SHA256SUMS | shasum -a 256 --check -
chmod +x "$ASSET"
DATA="$HOME/Library/Application Support/aru/gateway"
mkdir -p "$DATA"
./"$ASSET" gateway init --data-dir "$DATA"
# prints the admin token once and writes "$DATA/admin.token" (0600)
./"$ASSET" gateway run --listen '<mac-overlay-ip>:8080' --data-dir "$DATA"
```

For a new device, run `aru pair` on the gateway and follow the version-pinned install
command it prints on the target device; the installer runs `aru join` and the control
machine approves the request. 24-hour always-on still uses
[Linux systemd](#gateway-always-on-linux-single-binary-with-systemd).

## Mac gateway: user-level LaunchAgent

**Preferred: install and start the user service with `aru up --install`.** It creates
and loads the macOS user-level LaunchAgent, which keeps the gateway running after the
terminal closes. User-level services require automatic login after reboot; closing the
lid suspends the Mac and leases that expire during sleep are lost. 24-hour always-on
still uses [Linux systemd](#gateway-always-on-linux-single-binary-with-systemd).

```bash
aru up --install
```

**Manual plist fallback:** use this as a separate setup only when you need to manage
its service definition by hand; do not combine it with `aru up --install`. The Release
attachment `com.zlxlabs.aru-gateway.plist` starts
`aru gateway run --tls` directly (no zsh wrapper; the gateway has no TCC) and contains
no tokens. Put the binary and data directory under
`$HOME/Library/Application Support/aru/`, not Desktop or Documents.

On the Mac, from the Release download directory:

```bash
VERSION=<version>; ARCH=arm64 # Intel: amd64
ASSET="aru_${VERSION}_darwin_${ARCH}"
grep -F "  ${ASSET}" SHA256SUMS | shasum -a 256 --check -
DATA="$HOME/Library/Application Support/aru/gateway"
BIN="$HOME/Library/Application Support/aru/bin"
mkdir -p "$DATA/logs" "$BIN" "$HOME/Library/LaunchAgents"
install -m 0755 "$ASSET" "$BIN/aru"
"$BIN/aru" gateway init --data-dir "$DATA"
# prints the admin token once and writes "$DATA/admin.token" (0600)
install -m 0600 com.zlxlabs.aru-gateway.plist "$HOME/Library/LaunchAgents/com.zlxlabs.aru-gateway.plist"
```

In the plist, replace `__ARU_BIN__` with `$BIN/aru`, `__ARU_LISTEN__` with the
overlay listen address (`<mac-overlay-ip>:8080`, or `127.0.0.1:8080` behind a
TLS reverse proxy), and every `__ARU_DATA_DIR__` with the absolute path in `$DATA`.
The template includes `--tls` and sends both stdout and stderr to `$DATA/logs/gateway.log`.
Keep the plist readable by the current user only. Load it in the current user's logged-in
desktop session:

```sh
launchctl bootstrap "gui/$(id -u)" "$HOME/Library/LaunchAgents/com.zlxlabs.aru-gateway.plist"
```

To stop: `launchctl bootout "gui/$(id -u)" "$HOME/Library/LaunchAgents/com.zlxlabs.aru-gateway.plist"`.

## Devices and tokens

First set `ARU_GATEWAY` and `ARU_TOKEN` (the admin token from `admin.token`) in the
admin terminal, then follow the parameters listed by `aru admin device add --help` and
`aru admin token create --help`. Registering a device returns that device's unique node
token; store it safely and hand it to the corresponding node. Create separate tokens
for agents with tightly scoped resources, for example:

`umask 077 && aru admin device add --name mac1 --platform darwin > "$HOME/.config/aru/mac1-node.json" && aru admin token create --kind agent --user agent-a --resources mac1:desktop:agent-desktop,mac1:browser:webbridge:work > "$HOME/.config/aru/mac1-agent.json"`

Plaintext tokens returned by creation commands are shown once. `ui` is always enabled
and cannot be declared; the only declarable capabilities are `exec` and `raw`. `raw` is
authorized by the token capability alone (`--capabilities raw`); the node has no
matching switch. Only `exec` needs to be enabled on both the node and the token.
Use `aru node run --allow-exec` for a standalone node or `aru join --allow-exec` for a
managed node on any platform, including Windows (`--preset full` also enables filesystem
access). Create the agent token with `--capabilities exec`. Follow the parameter definitions in
`aru admin token create --help`; never hand the admin token to an agent.

## Node token rotation

Do not run `aru admin device add` again for an already-registered device name. When a
token leaks or a person hands over, run this in the admin terminal:

```sh
umask 077
aru admin device retoken --name mac1 > "$HOME/.config/aru/mac1-node.json"
```

The device name and the agent resource grants already on that device stay unchanged.
The old node token is invalidated immediately and the gateway closes its established
node WebSocket; the new token appears only in this command's output. Put the new token
into the node's `node.json` configuration and restart the node.
`aru admin token revoke --id <node-token-id>` also immediately disconnects live
connections for that token; after a revoke you must run `retoken` again before the node
can reconnect.

## Mac node

Download the matching `aru_<version>_darwin_<arch>` binary, `aru-signing.zsh`, and the upstream `agent-desktop`.

**Sign before you grant permission — this order is mandatory.** An existing ad-hoc signature makes the privacy toggles ineffective. Run setup first, then install both binaries; this creates `$HOME/.aru-signing/bin/aru-node` and its sibling `agent-desktop`:

```sh
VERSION=<version>; ARCH=arm64 # use amd64 on Intel Macs
zsh aru-signing.zsh setup
zsh aru-signing.zsh install "aru_${VERSION}_darwin_${ARCH}" /path/to/agent-desktop
```

On the gateway, run `aru pair` for a new device and copy its invitation. In a terminal in the Mac's **graphical desktop session**, run the signed binary and paste the invitation when prompted:

```sh
"$HOME/.aru-signing/bin/aru-node" join --allow-exec
```

Add `--data-dir <path>` and/or `--device-name <name>` when needed. `join` reads the invitation from stdin, finds `agent-desktop` beside this `aru-node`, writes `node.json` including `desktop_bin`, installs the `com.zlxlabs.aru-node` LaunchAgent, and starts `aru-node node run --config <data>/node.json` directly. The join output shows the permission-guide progress: after the node handshake it checks desktop permissions, requests each permission only once, records status in `permissions.json`, reports denials, and rechecks after permissions become ready. The agent token must also grant `exec` when using `--allow-exec`.

If a permission observation fails, the desktop is reported as not ready with an observation failure reason. The next scheduled observation can restore readiness without restarting the node. If `permissions.json` is corrupt, observation stops: delete that file from the node data directory and restart the node to rebuild it from the actual permissions. Already granted permissions do not prompt again; permissions not yet granted may prompt once again. After restart, the desktop remains not ready until the first observation completes.

Run `join` from the signed directory because the service runs this exact binary: its path and signing identity remain the TCC authorization target. Re-signing in the same path during upgrades does not require granting permission again.

### Migrate a manual Mac node to join

On the gateway, create a replacement invitation with `aru pair --replace <device>`.
The device must have no active lease, running call, or quarantined resource; its existing
authorization is unchanged. Leave `aru pair` available to approve the request. In a Mac
graphical-session terminal, use the signed binary and the original data directory so
`cua.json`, `ego`, `webbridge`, `agentdevice`, and other settings are preserved:

```sh
DATA="$HOME/Library/Application Support/aru/data" # use the node's existing data directory
"$HOME/.aru-signing/bin/aru-node" join --allow-exec --data-dir "$DATA" --device-name "<existing-device>"
```

Paste the invitation when prompted. Join replaces the same-name `com.zlxlabs.aru-node`
LaunchAgent; the authorization remains valid because the signed binary path is unchanged.

`join` records the current terminal's PATH in `node.json`, and `aru node run --config`
uses it for adapters and subprocesses. Before redeeming the invitation, join checks that
macOS service installation is running in the Aqua graphical session and, when
`agentdevice.json` exists, runs the configured agentdevice `<bin> --version` check using
the PATH that will be saved for the node. If either preflight fails, the old token remains
valid and the invitation is not consumed. Join from the graphical-session terminal so this
is the environment where you verified the tools work. **SSH-only operation:** do not run
`join` directly in the SSH shell; its graphical-session preflight will reject it before
redeem. Instead, create a 0600 invitation file and have a one-time LaunchAgent run `join`
inside the GUI domain. That launchd context starts with a minimal PATH, so pass an explicit
`--env-path` such as `/opt/homebrew/bin:/usr/bin:/bin:/usr/sbin:/sbin`. If a preflight
fails, correct the session or agentdevice PATH/version and reuse the same invitation.

```sh
umask 077
cat > "$HOME/.aru-join-invite" # paste the invitation, then press Ctrl-D
chmod 0600 "$HOME/.aru-join-invite"
```

Save this minimal plist as `$HOME/Library/LaunchAgents/com.zlxlabs.aru-join-once.plist`.
Replace `$HOME` with its absolute value in the `StandardOutPath` and `StandardErrorPath`
values (launchd does not expand it there); leave `$HOME` in the zsh command for runtime
expansion. Replace `<existing-device>` and the data-directory path with the originals.

```xml
<?xml version="1.0" encoding="UTF-8"?>
<plist version="1.0"><dict>
  <key>Label</key><string>com.zlxlabs.aru-join-once</string>
  <key>ProgramArguments</key><array>
    <string>/bin/zsh</string><string>-c</string>
    <string>exec "$HOME/.aru-signing/bin/aru-node" join --allow-exec --env-path "/opt/homebrew/bin:/usr/bin:/bin:/usr/sbin:/sbin" --data-dir "$HOME/Library/Application Support/aru/data" --device-name "&lt;existing-device&gt;" &lt; "$HOME/.aru-join-invite"</string>
  </array>
  <key>RunAtLoad</key><true/>
  <key>StandardOutPath</key><string>$HOME/.aru-join-once.out.log</string>
  <key>StandardErrorPath</key><string>$HOME/.aru-join-once.err.log</string>
</dict></plist>
```

Bootstrap it in the GUI domain, check the output log for join completion, then unload and
remove the one-time files:

```sh
launchctl bootstrap "gui/$(id -u)" "$HOME/Library/LaunchAgents/com.zlxlabs.aru-join-once.plist"
# After join completes:
launchctl bootout "gui/$(id -u)" "$HOME/Library/LaunchAgents/com.zlxlabs.aru-join-once.plist"
rm -f "$HOME/Library/LaunchAgents/com.zlxlabs.aru-join-once.plist" "$HOME/.aru-join-invite"
```

For a node previously repaired by manually adding `EnvironmentVariables: PATH` to its
plist, re-join with `--env-path` to record that value in `node.json`; the service template
itself does not need a PATH edit. For example, use
`--env-path "/opt/homebrew/bin:/usr/bin:/bin:/usr/sbin:/sbin"` when that is the verified
toolchain path. A later join without the flag keeps the PATH already recorded in the
existing `node.json`.

### Unattended elevation

For `.pkg` installs, use a dedicated node account in the macOS `admin` group and configure
passwordless sudo once. Keep the node running as that ordinary logged-in user, not root.
Edit the sudoers drop-in with `sudo visudo -f /etc/sudoers.d/aru` and add (narrow the list
when possible):

```text
<user> ALL=(ALL) NOPASSWD: ALL
```

An Agent can then run `sudo -n installer -pkg <pkg> -target /`. If `sudo -n` fails, stop;
never try to type a password. This trades security for convenience and is only for devices
you own.

## cua-driver desktop backend (optional)

A device's `desktop:agent-desktop` resource is provided by the upstream agent-desktop;
writing `cua.json` into the node data directory **additionally** attaches
`desktop:cua` (cua-driver). Both tool sets coexist and their leases are mutually
exclusive. There is no fallback path from cua to agent-desktop on failure: delete
`cua.json` to remove `desktop:cua`, and `desktop:agent-desktop` is unaffected. Before
enabling it, the gateway must first be upgraded to a version that contains the cua
declaration (otherwise node registration is rejected with
`VERSION_MISMATCH: unknown adapter "cua"`); the token needs
`<device>:desktop:cua` added. The upstream version is pinned to
`cua-driver-rs-v0.41.2` (GitHub tag); do not use the latest-install script from the
upstream README — a pinned version keeps checksum verification and rollback possible.
Verified platforms are macOS and Windows (on Mac the grants are held by
`CuaDriver.app`); the daemon listens on a local endpoint only, and the node runs a
short-lived `cua-driver call` process per action against the pre-started daemon, so no
device ports are opened.

### Mac

First install the aru node as described in "Mac node" above (the cua backend does not
change aru-node's permission requirements), then install the daemon. `CuaDriver.app`
holds the Accessibility and Screen Recording grants; the node does not need to request
them separately:

```sh
CUA_VERSION=0.41.2
cd "$(mktemp -d)"
gh release download "cua-driver-rs-v${CUA_VERSION}" --repo trycua/cua \
  --pattern "cua-driver-rs-${CUA_VERSION}-darwin-arm64.tar.gz" --pattern 'checksums.txt'
grep -F "cua-driver-rs-${CUA_VERSION}-darwin-arm64.tar.gz" checksums.txt | shasum -a 256 --check -
tar -tZf "cua-driver-rs-${CUA_VERSION}-darwin-arm64.tar.gz"   # inspect the archive layout first; confirm the paths of CuaDriver.app and the cua-driver executable inside it
tar -xzf "cua-driver-rs-${CUA_VERSION}-darwin-arm64.tar.gz"
ditto "CuaDriver.app" "/Applications/CuaDriver.app"
codesign --verify "/Applications/CuaDriver.app"
/System/Library/Frameworks/CoreServices.framework/Frameworks/LaunchServices.framework/Support/lsregister -f "/Applications/CuaDriver.app"
mkdir -p ~/.local/bin
ln -sf "/Applications/CuaDriver.app/Contents/MacOS/cua-driver" ~/.local/bin/cua-driver   # the symlink target must match the archive layout you saw in tar -tZf
~/.local/bin/cua-driver telemetry disable
~/.local/bin/cua-driver permissions grant   # then enable Accessibility and Screen Recording for CuaDriver in System Settings
~/.local/bin/cua-driver permissions status  # connect the node only after both show granted
```

When upgrading to a new patch version under the same tag, update the `version` in
`cua.json` accordingly; if `cua-driver --version` output disagrees with the `version`
in `cua.json`, only `desktop:cua` rejects calls with `tool_unavailable`, and
`desktop:agent-desktop` is unaffected.

### Windows

First use the README's five-step workflow to install and join the Windows node, then
install the daemon in the **same interactive desktop session** (not Session 0). In an elevated
PowerShell:

```powershell
$CUA_VERSION = "0.41.2"
cd "$env:TEMP"
gh release download "cua-driver-rs-v${CUA_VERSION}" --repo trycua/cua `
  --pattern "cua-driver-rs-${CUA_VERSION}-windows-x86_64.zip" --pattern 'checksums.txt'
# the zip's SHA-256 must match the corresponding line in checksums.txt; if it does not, stop and do not extract
(Get-FileHash "cua-driver-rs-${CUA_VERSION}-windows-x86_64.zip" -Algorithm SHA256).Hash
Select-String -Path checksums.txt -Pattern "windows-x86_64"
Expand-Archive "cua-driver-rs-${CUA_VERSION}-windows-x86_64.zip" -DestinationPath "$env:USERPROFILE\cua-driver"
# confirm where cua-driver.exe actually is (the archive layout is whatever you extracted)
Get-ChildItem -Recurse "$env:USERPROFILE\cua-driver"
$cua = "<absolute path to the extracted cua-driver.exe>"
& $cua telemetry disable
& $cua autostart enable   # registers the cua-driver-serve scheduled task ("run at user log on", RunLevel Highest); requires an administrator account
& $cua autostart kick     # start the daemon now instead of waiting for the next login
& $cua autostart status   # connect the node only after it shows running
```

The daemon is started by the scheduled task and lives in the same user-logged-in
interactive session as the aru node; when the node runs in Session 0 an empty window
list is a false success (see Troubleshooting).

### Node onboarding and fallback

Write `cua.json` into the node data directory (`bin` must be an absolute path;
`socket` is optional — a local Unix socket or named pipe path, defaulting to the
daemon's default endpoint; `version` is required and used for health checks). On
Windows, `bin` is the absolute path of the extracted `cua-driver.exe`:

```json
{"bin":"/absolute/path/to/cua-driver","version":"0.41.2"}
```

Windows example: `{"bin":"C:\\\\Users\\\\<you>\\\\cua-driver\\\\cua-driver.exe","version":"0.41.2"}`
(backslashes must be escaped in JSON).

Restart the node (re-run `launchctl bootstrap` on Mac, or re-run the install script's
task on Windows); `aru device tools --device <device> --resource desktop:cua` should
report `adapter` as `cua`, while `--resource desktop:agent-desktop` still reports
agent-desktop. To fall back: delete `cua.json` and restart the node; `desktop:cua`
disappears and `desktop:agent-desktop` still works (agent-desktop must be installed as
described in the matching platform section above).

## macOS `desktop:lcu` backend (optional)

`desktop:lcu` adds the amontlabs/lcu adapter alongside `desktop:agent-desktop` and
`desktop:cua`; their leases remain mutually exclusive. It is an optional visual backend
for cases such as custom-drawn interfaces, canvas, and complex dragging—not a fallback:
a failure in one backend never switches calls to another. This backend supports Apple
Silicon Macs only. Do not configure it on Intel Macs or other platforms; a non-macOS node
with `lcu.json` fails at startup.

Prerequisites are the official ChatGPT desktop app and amontlabs/lcu. Install the
upstream LCU version `0.15.0` in its `--runtime-only` mode using the
[upstream installation instructions](https://github.com/amontlabs/lcu); do not enable
its Chrome surface. The signed ChatGPT runtime supplies the native helper used by LCU.
In **System Settings → Privacy & Security**, grant Accessibility and Screen Recording
to the official ChatGPT app and its Codex Computer Use app when they appear. These TCC
grants belong to those signed apps, not to `aru-node`. Run the node as the logged-in user
in the GUI session (the `com.zlxlabs.aru-node` LaunchAgent); SSH-only and system-service
sessions do not establish the required permission context.

The official runtime hard-rejects Terminal, iTerm2, ChatGPT, and Notification Center,
regardless of `app_approval`. Do not use those apps for acceptance checks.

### Configure and enable

Use a stable absolute path to the installed `lcu` executable and write `lcu.json` into
the node data directory. This example uses the verified LCU version; replace the `bin`
value with the actual absolute path on this Mac:

```sh
DATA="$HOME/Library/Application Support/aru/data"
mkdir -p "$DATA"
cat > "$DATA/lcu.json" <<'EOF'
{
  "bin": "/absolute/path/to/lcu",
  "version": "0.15.0",
  "app_approval": "session"
}
EOF
chmod 0600 "$DATA/lcu.json"
```

`bin` must be absolute and `version` must match the installed LCU version. The required
`app_approval` values are `session`, `cancel`, or `always`: use `session` on a managed,
dedicated Mac; it accepts eligible native-app approvals only for an in-flight `js` call
in the current lease. `cancel` denies app approvals, while `always` can persist approval
outside a lease and should not be used on a shared Mac. Optional `deny_bundle_ids` lists
apps to decline; it is a guardrail, not a security boundary. Optional `max_timeout_ms`
defaults to 20000 and may be set from 1 through 30000. The JSON is strict; unknown
fields are rejected.

The native Sky socket path is limited to **103 bytes**. With the default `/Users/<user>`
home layout, keep the username to at most **13 ASCII characters**; a longer home path
prevents LCU from starting. The complete socket path, not just the username, must fit
within the 103-byte limit.

Before enabling the resource, upgrade the gateway to a release that declares `lcu` and
grant the agent token access from the admin terminal:

```sh
aru admin token grant --resources <device>:desktop:lcu
```

After `lcu.json` is in place, restart the node in its GUI session. For an already-loaded
LaunchAgent:

```sh
launchctl kickstart -k "gui/$(id -u)/com.zlxlabs.aru-node"
```

Check `aru device tools --device <device> --resource desktop:lcu` for the `instructions`,
`js`, and `js_reset` actions, then acquire a `desktop:lcu` lease and call `instructions`
before using `js`. `js_reset` clears the lease's JavaScript REPL; it does not undo changes
already made in an app. Verify the node is connected to the GUI session and both apps'
TCC grants remain enabled if startup or calls fail.

ChatGPT app updates can change the signed runtime underneath LCU. Disable automatic
updates, or defer them using device-management policy, until the updated app/runtime pair
has been verified. After a planned update, check the node and `desktop:lcu` before returning it to
service. If the pair fails, remove `lcu.json` and restart the node to restore the other
configured resources; restore a previously verified app/runtime pair before re-enabling
LCU. Do not expect an automatic switch to another desktop adapter.

### Fall back

With no active lease, remove `lcu.json` and restart the node. `desktop:lcu` disappears;
`desktop:agent-desktop`, `desktop:cua`, and other configured resources remain available.
The manual-to-join migration above preserves `lcu.json` when the existing node data
directory is reused.

## agentdevice (iOS simulator, iOS device, Android emulator, Android phone, optional)

A device's `ios-sim`, `ios-device`, `android-emu`, and `android-phone` resources are provided by
the agentdevice adapter wrapping upstream agent-device: the node drives dedicated
mobile devices on the Mac (one iOS simulator, one USB iPad/iPhone, one Android emulator, one USB Android
phone) and opens apps, reads the UI, taps, fills fields, and takes screenshots in
them, with lease-based mutual exclusion. The adapter name remains `agentdevice`;
resource names are colon-free (the old `agentdevice` resource name is removed, with
no alias). macOS nodes only. Prerequisites: Xcode with exactly one available iOS simulator runtime, and
Node.js ≥ 22.12 (the agent-device entry point is a `#!/usr/bin/env node` script). The
upstream version is pinned to `agent-device@0.21.37`; on startup the node runs
`--version` and requires the output to match it verbatim (the version gate) — a
mismatch takes the whole node down (see "Enable order and the version gate" below).
The node execs the CLI by absolute path per call; the daemon is local-only and no
device ports are opened.

### Install agent-device (pinned version, fixed path)

Install under a user-level prefix; do not use global `-g` or latest:

```sh
mkdir -p -m 0700 "$HOME/.aru-agentdevice"
npm --prefix "$HOME/.aru-agentdevice" install agent-device@0.21.37
"$HOME/.aru-agentdevice/node_modules/.bin/agent-device" --version   # must print exactly 0.21.37 in an interactive terminal
```

Join records the graphical terminal's PATH in `node.json`, and the node applies that same
PATH before adapter version probes and subprocesses. When using a one-time LaunchAgent from
SSH, launchd's minimal PATH does not include Homebrew Node by default; pass a verified value
with `join --env-path "/opt/homebrew/bin:/usr/bin:/bin:/usr/sbin:/sbin"`. Verify inside
the node process tree (when the node is online, run it via `aru exec` — the same process
environment as the node):

```sh
aru exec --lease <lease> -- "$HOME/.aru-agentdevice/node_modules/.bin/agent-device" --version
# must print exactly 0.21.37
```

The wrapper below remains an optional alternative for installations that intentionally
need a fixed interpreter path; it is not required when `node.json` records a working PATH.
To use it, write a fixed-path zsh wrapper script and set it as `bin` (absolute paths for
both node and the cli.js entry):

```sh
cat > "$HOME/.aru-agentdevice/agent-device" <<'EOF'
#!/bin/zsh
exec /absolute/path/to/node "$HOME/.aru-agentdevice/node_modules/agent-device/bin/agent-device.mjs" "$@"
EOF
chmod 0755 "$HOME/.aru-agentdevice/agent-device"   # point bin in agentdevice.json at this script
```

### Dedicated iOS simulator

Create a simulator dedicated to aru; do not share it with other uses:

```sh
xcrun simctl list runtimes   # exactly one available iOS runtime is expected (e.g. iOS 17.0)
UDID=$(xcrun simctl create aru-agentdevice "iPhone 15" "iOS17.0")   # device type and runtime identifier per the list output
xcrun simctl boot "$UDID"
xcrun simctl list devices | grep aru-agentdevice
```

Record the UDID (for the config below; never commit it to the repository or docs).
Keep the simulator Booted; after a host reboot run `xcrun simctl boot "$UDID"` again
(whether open auto-boots a shutdown simulator is unverified).

### USB iPad or iPhone (ios-device)

Attach exactly one USB iPad/iPhone with Developer Mode enabled on the device
(Settings → Privacy & Security → Developer Mode) and record its UDID (never commit
it). Unlike the simulator, the XCTest runner must be code-signed and installed on
the device, so three host/device prerequisites must hold before the first UI call
succeeds; the node does not retry or auto-repair any of them, it reports a
`PERMISSION_MISSING` error with the matching fix:

1. **Mac `DevToolsSecurity` enabled**: run `sudo DevToolsSecurity -enable` once.
   Without it every UI call fails with `details.reason`
   `devtools_security_developer_mode_disabled`.
2. **Device registered to the signing team**: under a Personal Team the device
   UDID must be in the provisioning profile. Register it from the Mac with Xcode
   (`xcodebuild build-for-testing -destination id=<UDID> -allowProvisioningUpdates
   -allowProvisioningDeviceRegistration DEVELOPMENT_TEAM=<TEAM-ID>`), or press
   Register Device in Xcode. Without registration (or with a wrong `ios_team_id`)
   UI calls fail with `signing_provisioning_profile_missing`.
3. **Developer certificate trusted on the device**: on the iPad/iPhone accept the
   developer certificate (Settings → General → VPN & Device Management → trust the
   Apple Development certificate). Without trust the first UI call fails while the
   runner cannot launch; the error text points at this step.

Free (Personal Team) profiles expire after **7 days**; after expiry every UI call
fails with `signing_provisioning_profile_missing` again until a human renews the
profile in Xcode (open the runner project and build for the device with
`-allowProvisioningUpdates`). Renewal is a deliberate manual step; the node never
renews or rebuilds profiles on its own.

`ios-device` behavior notes: text input is `fill` only (`type` is not exposed —
on real devices it always fails and restarts the runner); prefer ASCII text for
`fill` (Chinese input methods can fail read-back matching); use `id=` selectors
with `is`; on iPad split views the in-app `back` swipe is often a no-op, tap a
visible back/close control by ref instead. `open` is restricted to the target's
`allowed_apps` list; taps inside an allowed app (including destructive system
settings entries) are the caller's responsibility.

### Android emulator (resident LaunchAgent)

Create a dedicated AVD (suggested name `aru-android-emu`) and do not share it.
The emulator binary must be an absolute path: a user LaunchAgent PATH is minimal,
so `command -v emulator` will not find it.

User-level LaunchAgent example (label `com.zlxlabs.aru-android-emu`, plist in
`$HOME/Library/LaunchAgents/`, mode 0600). A plist is XML and **does not** expand
`$HOME`: replace `__EMULATOR_BIN__`, `__ANDROID_SDK__`, and `__HOME__` with
absolute paths before writing it.

```xml
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>Label</key>
  <string>com.zlxlabs.aru-android-emu</string>
  <key>ProgramArguments</key>
  <array>
    <string>__EMULATOR_BIN__</string>
    <string>-avd</string>
    <string>aru-android-emu</string>
    <string>-no-window</string>
    <string>-no-audio</string>
    <string>-no-boot-anim</string>
    <string>-no-snapshot-save</string>
  </array>
  <key>RunAtLoad</key>
  <true/>
  <key>KeepAlive</key>
  <true/>
  <key>StandardOutPath</key>
  <string>__HOME__/.aru-agentdevice/logs/aru-android-emu.stdout.log</string>
  <key>StandardErrorPath</key>
  <string>__HOME__/.aru-agentdevice/logs/aru-android-emu.stderr.log</string>
  <key>EnvironmentVariables</key>
  <dict>
    <key>ANDROID_SDK_ROOT</key>
    <string>__ANDROID_SDK__</string>
    <key>ANDROID_HOME</key>
    <string>__ANDROID_SDK__</string>
    <key>ANDROID_AVD_HOME</key>
    <string>__HOME__/.android/avd</string>
    <key>PATH</key>
    <string>__ANDROID_SDK__/emulator:__ANDROID_SDK__/platform-tools:/usr/bin:/bin</string>
  </dict>
</dict>
</plist>
```

Create the log directory first (`mkdir -p -m 0700 "$HOME/.aru-agentdevice/logs"`), then:

```sh
launchctl bootstrap "gui/$(id -u)" "$HOME/Library/LaunchAgents/com.zlxlabs.aru-android-emu.plist"
```

Wait until `adb shell getprop sys.boot_completed` is `1`, then record the
`emulator-*` serial from `adb devices` as `<EMU_SERIAL>` (for the config; do not
commit it). To restart an already loaded agent:
`launchctl kickstart -k "gui/$(id -u)/com.zlxlabs.aru-android-emu"`.

### Android phone

Attach exactly one USB phone and keep `adb devices` in `device` state (not
`unauthorized`). Required:

1. Developer options and USB debugging.
2. **MIUI "USB debugging (security settings)"**: `press` uses instrumentation
   injection; the switch maps to `persist.security.adbinput`. With root,
   `adb shell su -c "setprop persist.security.adbinput 1"` (persist, survives
   reboot). Without root, turn it on in Developer options or `press` is rejected.
   If it is already `1`, leave it.
3. **Helper install**: upstream detects an already-installed helper
   (`installedSha256` matches the packaged APK) and does not reinstall. APKs live
   in the `agent-device` package at
   `android/snapshot-helper/dist/agent-device-android-snapshot-helper-0.21.37.apk`
   and `android/ime-helper/dist/agent-device-android-ime-helper-0.21.37.apk`;
   `versionName` must be `0.21.37`. MIUI blocks USB installs by default: without
   root, `adb install` returns `INSTALL_FAILED_USER_RESTRICTED` and "USB install"
   must be enabled in Developer options; with root, `adb push` to `/data/local/tmp/`
   then `su -c "pm install -r -g <apk>"`. Do not change other system settings.
4. If the foreground app is not the launcher, someone may be using the phone:
   do not send key events and do not `open` an app over that session.

Record the serial as `<SERIAL>`. `android-phone` requires a non-empty
`allowed_apps` list.

### Write the config and enable

Write `agentdevice.json` into the node data directory (0600). `bin`/`state_dir`/
`claims_dir` are required absolute paths; `targets` must be non-empty; unknown
fields are rejected. Each target's `resource` must be a declared resource name
(`ios-sim`, `ios-device`, `android-emu`, `android-phone`). An `ios` target must
have `udid` and must not have `serial`. An `ios-sim` target must not have
`allowed_apps`, `ios_team_id`, or `ios_bundle_id`. An `ios-device` target must
also have a non-empty `allowed_apps` list (reverse-DNS bundle ids, or the single
entry `"*"`), a 10-character uppercase alphanumeric `ios_team_id`, and optional
`ios_bundle_id` (the runner bundle id the profile must allow; the node injects
both as `AGENT_DEVICE_IOS_TEAM_ID`/`AGENT_DEVICE_IOS_BUNDLE_ID` into the producer
environment). An `android` target must have `serial` and must not have `udid`/
`ios_team_id`/`ios_bundle_id`; `android-phone` must also have a non-empty
`allowed_apps` list (reverse-DNS package names). Invalid targets fail the node
startup (no compatible reader, no fallback). `state_dir` serves as both the upstream
`--state-dir` and `AGENT_DEVICE_HOME`; `claims_dir` holds the claim records (both
directories should be 0700). One daemon serves every target:

```sh
DATA="$HOME/Library/Application Support/aru/data"
cat > "$DATA/agentdevice.json" <<EOF
{"bin":"$HOME/.aru-agentdevice/node_modules/.bin/agent-device","state_dir":"$HOME/.aru-agentdevice/state","claims_dir":"$HOME/.aru-agentdevice/claims","targets":[{"resource":"ios-sim","platform":"ios","udid":"<UDID>"},{"resource":"ios-device","platform":"ios","udid":"<UDID>","allowed_apps":["com.apple.Preferences"],"ios_team_id":"<TEAM-ID>","ios_bundle_id":"<RUNNER-BUNDLE-ID>"},{"resource":"android-emu","platform":"android","serial":"<SERIAL>"},{"resource":"android-phone","platform":"android","serial":"<SERIAL>","allowed_apps":["com.android.settings"]}]}
EOF
chmod 0600 "$DATA/agentdevice.json"
```

Setting `android-phone` `allowed_apps` to `["*"]` lets the Agent open any app on
that phone, including apps with logged-in accounts. This must be an explicit
config choice; `"*"` must be the only list entry and cannot be mixed with
package names.

A node that only has an iOS simulator can omit the android targets.

**Gateway first, then node**: the gateway must already run a version that contains
the agentdevice declaration, otherwise node registration is rejected with
`VERSION_MISMATCH: unknown adapter "agentdevice"` (same as cua). Then restart the
node (re-run `launchctl bootstrap` on Mac, or use `launchctl kickstart -k
"gui/$(id -u)/com.zlxlabs.aru-node"` on an already loaded LaunchAgent); a node
restart takes every resource on the device briefly offline, so pick a window with no
leases. After enabling, `aru device tools --device <device> --resource ios-sim`
(and `ios-device` / `android-emu` / `android-phone` when those targets are configured) should
report `adapter` as `agentdevice`. The agent token must include each resource
(`<device>:ios-sim`; note these names carry no `desktop:`/`browser:` prefix).

**Config migration (rc.13 onward)**: the old single-device shape (top-level `udid`,
no `targets`) is rejected; the node fails to start and every resource on the device
goes offline. Rewrite to the `targets` structure **before** upgrading to rc.13;
there is no compatible reader. Replace `<device>:agentdevice` in token allowlists
with `<device>:ios-sim` (plus `ios-device` / `android-emu` / `android-phone` when those
targets are enabled).

Before the upgrade (rejected):

```json
{"bin":"$HOME/.aru-agentdevice/node_modules/.bin/agent-device","state_dir":"$HOME/.aru-agentdevice/state","claims_dir":"$HOME/.aru-agentdevice/claims","udid":"<UDID>"}
```

After:

```json
{"bin":"$HOME/.aru-agentdevice/node_modules/.bin/agent-device","state_dir":"$HOME/.aru-agentdevice/state","claims_dir":"$HOME/.aru-agentdevice/claims","targets":[{"resource":"ios-sim","platform":"ios","udid":"<UDID>"}]}
```

**Version gate and rollback**: on node startup the node runs `<bin> --version`; if
the output is not exactly `0.21.37` (including node not found, binary missing, or a
version mismatch) **the whole node fails to start and the device goes offline** —
every resource on the device, not just agentdevice. To roll back: delete or rename
`agentdevice.json` and restart the node; the device recovers (other resources are
unaffected). Fix the version problem before re-enabling. Upgrading the upstream
follows the pinned-version process: re-record `adapter/agentdevice/testdata` and
change the pin by hand — it is not a config field.

### Upstream fixed paths and disk usage

Even with `state_dir`/claims fully redirected, agent-device 0.21.37 still writes the
XCTest runner builds, logs, and the snapshot bridge to the fixed prefix
`~/.agent-device/{apple-runner,logs,snapshot-source}`. One full acceptance pass
measured about 8.7 MB total (apple-runner ≈8.5 MB, the runner build cache); day-to-day
growth concentrates there too. Delete the whole `~/.agent-device` directory while no
agentdevice lease is active (the runner is rebuilt on the next open, making the first
call slower); `state_dir`/`claims_dir` only hold session metadata and claim records,
so their size is negligible — clear them to reclaim space.

## WebBridge configuration

WebBridge is closed-source; project page
https://www.kimi.com/en/features/webbridge . **Verified version:** daemon 2.0.32 + extension 2.0.22. Verified on
2026-11-19 with aru 0.1.0-rc.27; evidence: [`docs/ref/upstream-evidence-261119/`](ref/upstream-evidence-261119/).

Get the daemon and the Chrome extension from the official page and install them per the
upstream instructions. This repository does not publish installers.

First connection: start the daemon locally (listening on `127.0.0.1` only), set the
extension's `local_url` to `ws://127.0.0.1:<port>/ws`, and open the matching Chrome
profile. If you set `http://127.0.0.1:<port>` instead, the handshake returns 404 and
the extension cannot connect. The health-check path is `/status`; once connected the
extension should show `extension_connected`. Chrome needs "Allow access to file URLs"
enabled for the extension. Each profile gets its own daemon and port; one daemon has
exactly one extension slot. Do not let the port collide with a WebBridge already
running on the device: after changing `local_url`, the daemon that was previously
connected loses its extension. Never reuse a browser profile another user is actively
using.

Create the configuration in the node's `<data-dir>/webbridge.json`; the format is
defined by the `adapter/webbridge` and `node/` code: a top-level `profiles` array,
where each entry has required `name` and `command`, and optional `port`, `args`,
`health_path`, and `slots`. Each profile uses its own port and the matching local
WebBridge/extension; `health_path` defaults to `/status`. `slots` defaults to 1 (the
resource name is `browser:webbridge:<profile>`); when greater than 1, the same daemon
is split into `browser:webbridge:<profile>#1` through
`browser:webbridge:<profile>#N` (N is at most 16; an invalid value fails startup) and
the slot-less `browser:webbridge:<profile>` is no longer registered. Profile names
must not contain `#`, `/`, `\`, or `:`. Tokens must authorize slot resources one by
one, for example
`mac1:browser:webbridge:work#1,mac1:browser:webbridge:work#2`; acquire with
`--browser webbridge:work#1`. Slots share one Chrome login state: if one agent logs out
or switches accounts, all slots are affected, and the risk is yours to take.
Borrowing a user's existing tab is not currently supported (see [#495](https://github.com/zlxlabs/agent-remote-use/issues/495)). Example:
`{"profiles":[{"name":"work","port":10086,"command":"/absolute/path/to/kimi-webbridge","args":["run","--addr","127.0.0.1:{port}"],"health_path":"/status","slots":4}]}`;
the `{port}` in `args` is replaced by the node with that entry's `port`.

Each profile's `args` must contain a loopback `--addr` (as in the example above): the
node refuses to start or health-check a WebBridge process whose arguments are missing
`--addr` or bind it to a non-loopback address (any loopback IP, including `::1`, is
accepted), so that profile's resource stays unavailable with
`TOOL_UNAVAILABLE`. If an older `webbridge.json` has no explicit loopback `--addr`, add
`--addr 127.0.0.1:{port}` to the profile's `args` and restart the node after upgrading;
until then the resource is unavailable.

`command` must be the absolute executable path of the local WebBridge daemon, and
`args` must follow that upstream version's documentation; do not copy the example
paths verbatim.

## ego browser configuration

The ego binary is closed-source. The official channel is
https://github.com/citrolabs/ego-lite (that repo is skills and docs; obtain ego and
`ego-browser` per its instructions).

**Verified version:** ego 0.6.3 (builds 14 and 17 both in production). Verified on
2026-11-19 with aru 0.1.0-rc.27; evidence: [`docs/ref/upstream-evidence-261119/`](ref/upstream-evidence-261119/).

Enable `exec` with `aru node run --allow-exec` for a standalone node or
`aru join --allow-exec` for a managed node, including on Windows. The agent token
must also declare the `exec` capability. Ego scripts run
with local execution privileges, so only open this to agents you trust.

Configure the profile array in the node's `<data-dir>/ego-profiles.json`. On macOS
and Linux, `app` and `cli` must both be absolute paths to local executables. On
Windows, set the absolute `app` path and omit `cli`; the node reads the app's file
version on each use and derives
`<app-directory>\<FileVersion>\ego-browser.exe` (for example, `0.6.3.14`). Resource
names carry the backend, so WebBridge and ego can define same-named profiles (both
called `work`, say), registered as `browser:webbridge:work` and `browser:ego:work`:

macOS or Linux:

```json
[
  {
    "name": "work",
    "app": "/absolute/path/to/ego",
    "cli": "/absolute/path/to/ego-browser",
    "slots": 2
  }
]
```

Windows:

```json
[
  {
    "name": "work",
    "app": "C:\\Program Files\\Citro Labs\\ego lite\\Application\\ego.exe"
  }
]
```

`slots` is an optional integer, default `1` (the resource is
`browser:ego:<profile>`, behaving like a single slot); allowed values are `1` to `16`,
anything else is rejected at startup. When `slots` is greater than `1`, the node
registers `browser:ego:<profile>#1` through `#N` — N single-holder resources sharing
one ego instance — and does not register the slot-less `browser:ego:<profile>`. Agent
tokens must authorize slot resources one by one (such as `mac1:browser:ego:work#1`,
`mac1:browser:ego:work#2`); the gateway never picks a slot for you. Profile names allow
only letters, digits, `-`, `_`, and `.`; they must not contain `#` or `:`.

Place a fully bootstrapped ego data directory in `<data-dir>/ego/template/`: complete
ego's bootstrap on one machine, quit ego, then copy the whole data directory as the
template. Do not substitute a tiny seed directory; a full template can be shared
between Mac and Windows, and symbolic links are not copied. The node builds a
per-profile data directory from the template on demand.

The isolation unit is the profile; one profile (or one slot) can only be used by one
agent at a time. When agents need parallel access to different accounts, configure
separate profiles — do not let multiple agents share one profile. When several trusted
agents need to share one ego instance, configure the profile with multiple `slots`:
each lease's scripts run in their own task space on `aru.space` (named
`aru-<lease-id>`), returning the lease only ends that lease's space, and the instance
shuts down after the last holder returns it. Space boundaries are by convention:
scripts can list and take over other agents' spaces, and a timeout kills only its own
client without touching other slots, so this is only suitable for mutually trusting
agents; a profile also shares one login state, and the risk is yours to take.

Installing ego on Windows requires administrator privileges. UAC prompts are invisible
in a disconnected session; you can start the installation from an SSH session holding
admin credentials. But the node and `ego-browser` must run as a non-administrator,
otherwise ego refuses to connect with exit code `9`.

When desktop liveness fails, `browser:*` still works, but `desktop:agent-desktop`,
`desktop:cua`, and `exec` do not; when the node's desktop session is unavailable, no
resource on that device works.

## Local agent onboarding

Local agents default to the CLI plus a skill, not MCP registration: MCP tool
definitions enter the context on every session and also nudge agents to prefer remote
calls; the CLI is used only when the skill triggers. MCP is left for clients that
cannot run a command line.

Create a dedicated token for the agent (see "Devices and tokens") and follow
[Independent client configuration](#independent-client-configuration-and-tls-pin):
write `config.json` and its separate `token_file` with mode `0600` in a directory
with mode `0700`. The CLI and MCP read the same configuration automatically.

When the administrator and agent need different identities, give the agent a separate
configuration directory: set `XDG_CONFIG_HOME` for its process and place its config at
`$XDG_CONFIG_HOME/aru/config.json`. Alternatively provide `ARU_GATEWAY` and
`ARU_TOKEN` (and `ARU_GATEWAY_PIN` when needed) in that process's environment;
these override the file. Keep each token private. `aru status` does not list profile
names, so keep a local inventory in `~/.config/aru/devices.md` outside any repository.

Skill installation: link or copy `skills/aru` from this repository into the agent's
skill directory, for example
`ln -s <aru-repo>/skills/aru <agent-skill-dir>/aru`; while the skill is not triggered,
aru takes no context.

### MCP stdio

Clients that cannot run a command line configure `aru mcp` as a stdio server. Pass
credentials via environment variables, never in args:

```json
{"command":"aru","args":["mcp"],"env":{"ARU_GATEWAY":"http://<gateway-ip>:8080","ARU_TOKEN":"<agent-token>"}}
```

Verification: write one JSON-RPC line each to stdin (`initialize`, then
`notifications/initialized`, then `tools/list`). The `initialize` `protocolVersion` is
`2024-11-05`; `tools/list` should list agent tools such as `lease_acquire` and must not
contain admin tools.

```sh
printf '%s\n' \
  '{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05","capabilities":{},"clientInfo":{"name":"check","version":"0"}}}' \
  '{"jsonrpc":"2.0","method":"notifications/initialized"}' \
  '{"jsonrpc":"2.0","id":2,"method":"tools/list"}' \
| ARU_GATEWAY='http://<gateway-ip>:8080' ARU_TOKEN='<agent-token>' aru mcp
```

## Verify: first acquire, call, and release

Once the node is running and connected to the gateway, set `ARU_GATEWAY` and a
dedicated `ARU_TOKEN` in the agent's terminal, then run
`aru lease acquire --device mac1 --desktop` to acquire the desktop lease.

Take `lease_id` from the JSON response, then call the window list and release:
`aru call --lease <lease-id> --resource desktop:agent-desktop --tool list-windows --params '{}'`;
`aru lease release --lease <lease-id>`.

`aru status` shows device status. A lease can cover multiple resources; for
multi-resource leases, `aru file put <path> --lease <id>` must pass
`--resource desktop:agent-desktop` or
`--resource browser:webbridge:<profile>` / `--resource browser:ego:<profile>`
explicitly. When you need the file loop, run `aru file put --help` first, use the file
per the call result after uploading, and finish the download before releasing; never
substitute WebBridge's `fileCount` for a byte or SHA-256 check.

## fs companion resource

When fs is enabled, restrict it by creating `<data-dir>/fs.json` by hand, for
example `{"roots":["/absolute/path"]}`. Roots must be a nonempty list of
absolute paths. The node rejects invalid files and conflicting values from
`fs.json`, legacy `node.json` `fs_roots`, and `--fs-root`. Without any roots,
all accessible paths except the data directory remain available. The program
never writes or deletes `fs.json`, including during join and leave.

On upgrade, existing `node.json` `fs_roots` continues to work with a migration
notice. Before pairing again, copy the roots into `fs.json`,
then remove the `fs_roots` key from `node.json` yourself. Join refuses to
consume an invitation while the old key remains or the policy is unreadable. If
`node.json` is damaged, first put any required restrictions in `fs.json`, move
the damaged file away, and rerun the same join command.

`fs` (`stat`, `list`, `pull`, `push`, `wait`) reads and writes absolute paths on the
node. Every path must resolve inside the node's configured fs roots and outside the
node's DataDir (`$DATA`); only the current lease's own output directory is exempt.

`fs list` returns directory entry metadata without content versions or reading file
contents. Before replacing a file with `fs push`, obtain its `version` using `fs stat`
and pass it as `expected_version`. List also includes push staging names.
`fs wait` uses `after_cursor` as a high-water mark ordered by modification time and
filename. A file moved in with a preserved modification time whose time/name pair
is at or below that high-water mark will not be a new candidate; use `fs list` to find it.
Wait ignores push staging names.

`fs push` publishes atomically: it writes a hidden staging file
`.aru-fs-push-<32 hex>` next to the target, syncs it, re-reads it for a SHA-256 check,
then claims the target name with `link` (default, `if_exists=fail`, never replaces) or
`rename` (`if_exists=replace`, after re-checking `expected_version`). If a symbolic link
is detected as the final target component during the initial check, the request is rejected with `BAD_REQUEST` and
`push-target-symlink`; use the link's real target path instead. Parent directory
links are resolved subject to the configured roots, and the returned path uses the
resolved parent. A link detected during version verification causes `CONFLICT`.
Concurrent modifications during a push are outside this guarantee.
On Unix, replacing an existing regular file preserves its ordinary permission bits
as observed at the last check; the staging file stays `0600` until publication.
The replacement is briefly `0600` before permissions are restored, and a crash in
that interval leaves it `0600`. A concurrent `chmod` after the last check is not
covered. If restoration fails, `push-mode-preserve-failed` reports that content
was already replaced; use stat to check the current mode. Linux preserves POSIX
access ACLs along with ordinary permission bits. Ownership, other extended attributes,
and special permission bits are not preserved; macOS and Windows ACLs are not
preserved. `push-close-failed` reports a published file whose close failed: check it
with stat. This permission behavior does not apply on Windows; newly created files retain their existing policy.

The target directory must support hard links on the same volume: NTFS, APFS, ext4, XFS
and btrfs do; FAT32/exFAT do not, and a default push into such a volume fails with
`INTERNAL` plus the filesystem reason instead of falling back to a non-atomic copy.
Once the target name is published, a failure to remove the staging name is logged as a
diagnostic only and does not turn the call into `FAILED`, because the bytes are already
in place.

`fs wait` ignores leftover `.aru-fs-push-*` staging names, so a push killed by SIGKILL
cannot be reported as a newly arrived file; do not use that prefix for user files.
`fs list` reports a symlink entry that dangles or points outside the roots as the link
itself (`type=symlink`) instead of failing the whole listing, and never dereferences
it; `stat`, `pull` and `wait` still reject such paths.

## Independent client configuration and TLS pin

For a standalone Agent/client machine, create `~/.config/aru/config.json` with mode `0600`
and keep the token in a separate mode-`0600` file. Pin is the gateway SPKI SHA-256:

```json
{
  "gateway": "https://<gateway-address>:8080",
  "gateway_pin": "sha256:<64-hex-SPKI-sha256>",
  "token_file": "agent.token"
}
```

The path is `$XDG_CONFIG_HOME/aru/config.json` when `XDG_CONFIG_HOME` is set;
on Windows, otherwise it is `%APPDATA%\aru\config.json` when `APPDATA` is set.
The remaining default is `~/.config/aru/config.json`. Place the token bytes in
the config directory as `agent.token`; relative `token_file` paths resolve
from the config directory. `client/config.go` skips disk config (including `gateway_pin`)
when both gateway address and token are supplied explicitly (flags or environment), so use
config-only connection settings when relying on this pin.

## Upgrades

Gateway, nodes, and clients use the same Release and upgrade as a group; version
mismatch is unsupported. A protocol version mismatch puts the device into
`version_mismatch`. Protocol changes require a coordinated gateway/node/client upgrade;
back up the complete data directory before changing protocol versions and use the rollback
steps below if verification fails. From protocol 4 on, reclaim receipts carry an operation identity;
the `lease_ended` marker on reclaim clear frames also belongs to protocol 4 and does
not bump the version on its own. Seeing `version_mismatch` on devices during the
upgrade window is expected. Never automatically re-send a call that may already have
executed.

Order:

1. **Stop the services first.** Gateway installed with `aru up --install`: stop its
   user service (`systemctl --user stop aru-gateway.service` on Linux); manually managed
   gateway: `sudo systemctl stop aru-gateway.service`. Managed Linux nodes: stop the
   `aru-node` user service (check with `systemctl --user list-units 'aru-node*'`). Mac node:
   `launchctl bootout "gui/$(id -u)" "$HOME/Library/LaunchAgents/com.zlxlabs.aru-node.plist"`.
   Windows node: stop its path-derived task, `aru-node-<16-hex>` (find the exact name with
   `Get-ScheduledTask | Where-Object TaskName -like 'aru-node-*'`), then kill leftover processes
   by path (do not kill by process name across the board — you would take out
   agent-side CLIs): `Get-Process aru -ErrorAction SilentlyContinue | Where-Object { $_.Path -eq (Join-Path $env:USERPROFILE 'aru\aru.exe') } | Stop-Process -Force`.
2. **Back up the data directory completely.** SQLite runs in WAL mode and cannot be
   copied while running. Gateway: back up `/var/lib/aru`; Mac:
   `$HOME/Library/Application Support/aru/data`; Windows: `%USERPROFILE%\aru\data`.
   Make sure the file store has enough space.
3. **Replace the binaries.** Download the new Release, verify the SHA-256 of every
   asset you use, and replace the single-file binaries in place. On Mac run
   `zsh aru-signing.zsh install <new-aru> <new-agent-desktop>` again — it re-signs
   `$HOME/.aru-signing/bin/` with the same local certificate, no re-granting needed.
4. **Explicitly restart what should keep running.** Gateway installed with `aru up --install`:
   `systemctl --user start aru-gateway.service`; manually managed gateway:
   `sudo systemctl start aru-gateway.service`. Linux nodes: start their `aru-node` user service.
   Mac: bootstrap the same plist with
   `launchctl bootstrap "gui/$(id -u)" "$HOME/Library/LaunchAgents/com.zlxlabs.aru-node.plist"`;
   after re-signing, force a restart with
   `launchctl kickstart -k "gui/$(id -u)/com.zlxlabs.aru-node"`. Windows:
   `Start-ScheduledTask -TaskName aru-node-<16-hex>` using the exact derived name found above.
5. **Verify.** `aru version` confirms all three ends run the same version; `aru status`
   confirms devices are online. Run top-level `aru doctor` on the Mac under its LaunchAgent
   session; `aru node doctor` remains available for a direct node check. On Windows, watch
   for SmartScreen prompts and node status.

### Rollback

Stop the services (as above), restore the backed-up data directory to its original
path, restore the old binaries to their original path (on Mac, overwrite the signing
directory with the binaries from the `aru-signing.zsh install` run of that time), then
restart per step 4 above and verify with `aru version` and `aru status`. A WAL backup
must come from a full directory copy taken after the services stopped; a copy missing
`-wal`/`-shm` is not a backup.

## Uninstall

For nodes joined with `aru join`, run `aru leave` on the target machine. It first asks the gateway to atomically revoke the node token and remove every agent grant for that device; an active or pending-reclaim lease blocks the operation without changing local files. On success, it stops and removes the LaunchAgent, scheduled task, or systemd user unit and deletes `node.json` and the node-token file, while retaining other data-directory files. If the gateway connection fails, local uninstall still completes and prints “本地已移除，控制端仍待吊销” plus `aru admin device remove --name <device>` for the administrator to run after the gateway is reachable.

For a legacy node that has not yet been migrated, first migrate it using the steps at
the top of this guide; then remove it with `aru leave`. For gateway removal, stop and
disable the gateway service (`sudo systemctl disable --now aru-gateway.service`), then
delete `/etc/systemd/system/aru-gateway.service`, `/etc/aru/gateway.env`, and
`/usr/local/bin/aru`; only after confirming the database, audit records, and files are
no longer needed, back them up separately and delete `/var/lib/aru`. Uninstalling does
not revoke issued
tokens; the admin should revoke the relevant tokens per
`aru admin token revoke --help`.

## Troubleshooting

Run `aru doctor` on either control or target machine; add `--json` for structured output.
The node role locates the actual node.json: explicit `--config <path>` first, then the
installed node service definition (the one `aru join --data-dir` writes), then the default
data dir.
For call history, use the CLI command `aru admin audit list` with an administrator token
(audit is not an MCP operation). It returns call/lease/device/resource/tool identifiers,
status, creation time, holder user, and parameter hash, not parameter values or result text.

- Device shows `offline`: confirm the user's desktop is logged in, the node process is
  still running, and the gateway address is reachable; do not put the node in
  Session 0. On macOS, permission checks must go through the LaunchAgent path.
- `version_mismatch`: gateway, nodes, and clients must all be on the same Release;
  never replace just one end.
- `permission_missing` (Mac): grant to the current `aru-node` (agent-desktop as
  its subprocess inherits the grant).
  A toggle that shows enabled may still be ineffective — grants are bound to the
  signing identity, and an ad-hoc re-sign invalidates them. `ax_error=-25211` means the
  grant does not match the current program: sign first, then grant, or delete the old
  entry from the privacy lists and grant again. Symlinks are fine (TCC looks at the
  real path); checks run over SSH cannot prove the LaunchAgent has the permission. On
  Windows, unsigned programs may be blocked by SmartScreen.
- If Mac `exec` appears stuck or times out, suspect a macOS privacy authorization dialog.
  Use `desktop:cua` (not `desktop:agent-desktop`) to get the `UserNotificationCenter`
  PID, call `list_windows` with that `pid`, then `get_window_state` with
  `tree_format: "elements"`. Click the `AXButton` labeled `Allow` with `click` only when
  this task caused the prompt; the click result may be `effect: unverifiable`. Read the
  window again to confirm it disappeared and verify the original command returned.
  `desktop:agent-desktop` `list-windows` does not show these dialogs.
- If a Windows device suddenly reports `locked` while its desktop session is still
  active, a UAC prompt may be suspended on the secure desktop. The Agent cannot see or
  click it (and screen capture may fail); a person must answer it. Configure unattended
  elevation as described above to avoid future prompts.
- Device resources quarantined: read `aru admin device clear --help`, then run
  `aru admin device clear --name <device>`; quarantine recovery requires this command.
  A `pending` result means asynchronous cleanup has not finished; check `aru status`
  again afterwards. When a browser resource is quarantined the desktop may also be
  temporarily unacquirable (counter-example 26); that alone does not mean the desktop
  itself is broken.
- When a desktop input call times out into a quarantine, the upstream daemon may still
  be typing: first confirm on the device that input has stopped, then run
  `aru admin device clear` (issue [#70](https://github.com/zlxlabs/agent-remote-use/issues/70)).
- Device unavailable or `TOOL_UNAVAILABLE`: check whether the local upstream service is
  running and listening only on loopback, and whether the profile port and health-check
  path are correct. Keep the error code and relevant status; do not dump whole logs or
  response bodies.
- `exec` refused: it is off by default. Check that the node was started with
  `aru node run --allow-exec` or configured with `aru join --allow-exec` (also on
  Windows), and that the agent token declares `exec`.
