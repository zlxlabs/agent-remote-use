# Daily use

This is the post-pairing operator reference. For installation, trust prompts, and platform-specific upstream setup, see [deployment](deploy.md).

## Give an Agent least privilege

Create a token only for the named device and resources it needs. Add `exec` only when the task requires remote processes; it must also be enabled on the node. Do not grant `raw` by default. Run administration on the control machine with an admin token, then deliver the resulting agent token through a secret manager or a mode-`0600` token file—not chat, source control, or logs.

```sh
export ARU_GATEWAY="https://<gateway-host>:<port>"
export ARU_TOKEN=<admin-token>
aru admin token create --kind agent --user <agent-name> \
  --resources <device-name>:desktop:agent-desktop,<device-name>:browser:webbridge:<profile>
```

On the client, pin the gateway Subject Public Key Info (SPKI) SHA-256 and keep the token separately. Set `~/.config/aru/config.json` and token file permissions to `0600`; a relative `token_file` is resolved from the config directory:

```json
{
  "gateway": "https://<gateway-host>:<port>",
  "gateway_pin": "sha256:<64-hex-SPKI-sha256>",
  "token_file": "agent.token"
}
```

Alternatively, inject `ARU_GATEWAY` and `ARU_TOKEN` through the client's secret mechanism. If both connection values are explicitly supplied via flags or environment, disk config (including its pin) is skipped; do not rely on `config.json` pinning in that case. Never disable or accept a changed pin without verifying the gateway identity out of band.

## Use resources

Check `aru status` and acquire only the resource needed. Use a unique session/dispatch ID as holder; release when done. See [Agent guide](../skills/aru/SKILL.md) for CLI and MCP workflows.

- **Desktop:** `desktop:agent-desktop` needs the node running in an unlocked, logged-in desktop session and the required OS permissions. `desktop:cua` is an optional alternative; it is mutually exclusive with other desktop backends.
- **Mobile devices:** `ios-sim`, `ios-device` (USB iPad/iPhone), `android-emu`, and `android-phone` drive dedicated devices on a macOS node; the tool set differs per resource (`ios-device` has no `type` — use `fill`), and signing failures on `ios-device` return the fix in the error text. Setup and prerequisites: [deployment](deploy.md).
- **Files (`fs`):** use only the filesystem roots configured for that node, with an authorized resource and lease. Check the node's `fs` configuration and declared tools; do not assume arbitrary paths are exposed.
- **Browser:** WebBridge needs its configured Chrome/profile and extension; its profile arguments must bind `--addr` to loopback. Ego requires node `--allow-exec` and an agent token with `exec` capability. Select the exact backend/profile shown by `aru status`.
- **`exec`:** opt-in on both node (`aru join --allow-exec` or equivalent node configuration) and agent token (`--capabilities exec`). It runs remote processes; grant only to trusted agents and only where needed.

```sh
aru lease acquire --device <device-name> --resource desktop:agent-desktop --holder <session-id>
aru call --lease <lease-handle> --resource desktop:agent-desktop --tool list-windows --params '{}'
aru lease release --lease <lease-handle>
```

## On-call and recovery

```sh
aru status
aru doctor
```

For `quarantined`, inspect the reason and `caused by` holder/lease. A historical holder is not proof of current occupancy. An in-flight call may self-recover; do not repeatedly acquire or resend it. For restart/expiry quarantine, first verify the device is clean, then have an administrator clear the device quarantine:

```sh
aru admin device clear --name <device-name>
```

Use this administrative recovery only after checking the device and active work; it is not a substitute for investigating a revoked or unknown lease. If the node or gateway restarted, verify service state with `aru doctor` and connectivity with `aru status`. User services return after login; macOS sleep suspends the machine. Restore the service/session first, then check resource state again. Never automatically resend an uncertain call: inspect its result and device state before deciding whether a new call is safe.
