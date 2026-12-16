---
name: aru
description: Use aru CLI or MCP only when a task requires a real device—for example, a desktop app, a mobile app or emulator, device-only login state or files, or installing and validating software on a real Windows/Mac/Linux device. Prefer an official CLI, API, curl, or local tools when they suffice.
---

[中文版](SKILL.zh-CN.md)

# aru Agent Guide

## Bootstrap & Operator Handoff

When asked to set up a control machine, the Agent may inspect the host and repository, install aru with `ARU_ROLE=control`, run `aru up --install`, install MCP with `aru mcp install`, run `aru doctor --test`, and create a least-privilege agent token with `aru admin token create`. Never expose tokens in chat, logs, or committed files.

The Agent must not invoke `aru pair`: it waits for stdin approval and represents a human trust decision. Do not run `aru join` on the user's behalf or click through OS trust prompts. Stop and give the user explicit steps to approve the pairing request, run `aru join` with the invitation, trust macOS signing and grant Accessibility/Screen Recording (TCC), or handle Windows SmartScreen/UAC and interactive-desktop prompts. Do not bypass or automate those trust-root actions.

After the user confirms completion, resume with `aru doctor --test` and `aru status`; report any missing permission or offline device without claiming success. For the complete handoff and post-pairing usage reference, see [daily use](../../docs/usage.md) and [deployment](../../docs/deploy.md).


aru uses real devices and leases. Prefer the lightest viable option, in order, and stop when one works:

1. Official CLI or API (for example, `lark-cli` or `gh`).
2. `curl` or ordinary HTTP for public pages and unauthenticated endpoints.
3. A local headless browser when rendering is needed but real login state is not.
4. `aru browser:webbridge:<profile>` or `aru browser:ego:<profile>` only when device login state or an extension is required. Specify the backend when acquiring: `--browser webbridge:work` or `--browser ego:work#2`; never guess it.
5. `aru desktop:agent-desktop` for desktop apps, its action set, or work with no suitable web/API alternative. If the device also has `desktop:cua` (cua-driver), these desktop resources are mutually exclusive. CUA is suitable for background interaction without taking the foreground. `--desktop` leases `desktop:agent-desktop`; use `--resource desktop:cua` for CUA.
6. Phone/emulator resources only for app interaction on iOS/Android simulators or USB devices. Use resource names from `aru status`, such as `ios-sim`, `android-emu`, or `android-phone`.

Do not lease a device just to inspect a public page or an API-accessible document. Before acquiring a lease, establish why the earlier options cannot work (for example, “the API lacks this field” or “device login state is required”). If `~/.config/aru/devices.md` exists, read it to identify authorized devices and resources. Use `device_tools` (CLI: `aru device tools --device <device> --resource <resource>`) for supported actions and parameters; undeclared actions/parameters are rejected.

## Connect and inspect devices

Provide connection settings with `--gateway` and `--token`, or `ARU_GATEWAY` and `ARU_TOKEN` environment variables. Explicit flags take precedence. A standalone `config.json` can keep `token_file` separate from non-secret settings; environment variables are also supported. Never print or commit tokens.

```sh
export ARU_GATEWAY="<gateway address>"
export ARU_TOKEN="<assigned token>"
aru status
```

`aru status` shows devices, resources, and state. For `quarantined`, inspect `reason` and `caused by` (the triggering historical lease and holder, not proof of current occupancy):

- A stuck in-flight call may self-recover when it finishes; do not repeatedly acquire.
- `restart` or a legacy `expired` quarantine does not self-clear. If the triggering lease is yours, confirm the desktop is clean and run `aru lease clear-quarantine --lease "$ARU_LEASE"`; the response should show the resource moving from `pending` to available.
- For `revoked` or a lease that is not yours, report device, resource, and reason.

Desktop quarantine prevents new leases for the device. Use another authorized device or wait for resolution. `aru version` prints `aru <version> protocol <ProtocolVersion>`; the version is `dev` if not injected.

## Acquire, renew, and release leases

```sh
aru lease acquire --device <device> --holder <session-id> --desktop --ttl 15m
aru lease acquire --device <device> --holder <session-id> --browser webbridge:<profile> --ttl 15m
aru lease acquire --device <device> --holder <session-id> --browser ego:<profile> --ttl 15m
```

`--holder` is required; use the session or dispatch ID so occupancy and quarantine can be attributed. `--platform` or `--tag` can also select a device. One lease may include multiple resources. `--browser` must include a backend, not a bare profile. The `exec` resource can be leased by itself (`--resource exec`) or together with a desktop resource (`--desktop --resource exec`).

The acquire response's `lease` is the lease handle (`<lease-number>.<random>`). Use this handle—not the bare lease number shown by `aru status`—for every `--lease` argument. Save it as `ARU_LEASE` if useful. Commands supporting `--lease` read that environment variable.

The CLI does not renew in the background; tool calls renew the lease. During long periods without calls, renew explicitly:

```sh
aru lease renew --lease "$ARU_LEASE"
```

Default TTL is 15 minutes and maximum lease lifetime is 4 hours. Release all resources when finished; `--resource` can release part of a multi-resource lease.

```sh
aru lease release --lease "$ARU_LEASE"
```

## Files and process execution

Uploads return a file ID. Tool inputs must use `aru-file:<id>`, never a device path. Specify `--resource` when a lease has multiple resources:

```sh
aru file put <local-file> --lease "$ARU_LEASE" --resource desktop:agent-desktop
aru file get <file-id> --out <local-output-file>
```

Use `file put --executable` to grant execute permission. `exec` passes command and arguments as argv; it does not invoke a shell. Put connection and lease flags before `--`; the device command follows it. The token needs `exec` capability and the node must allow `exec`.

```sh
aru exec --gateway "$ARU_GATEWAY" --token "$ARU_TOKEN" --lease "$ARU_LEASE" -- <program> <arguments>
```

On Windows, `cmd /c start "" <program>` can launch a GUI process that continues after `exec` returns. Lease reclamation terminates processes still belonging to the lease's process group/Job; software installation is not rolled back.

## Important behavior

New caller-chosen call IDs must match `^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$`. A holder can cancel a `RUNNING` or `RESULT_UNKNOWN` call with its lease handle. On a successful cancellation, `cancel_sent` says whether the gateway wrote a cancellation frame; even `true` does not prove the device stopped.

After cancelling a `RESULT_UNKNOWN` call, continue querying the original call ID for its final result. Calls are at-most-once; aru never automatically retries. On a disconnect or `RESULT_UNKNOWN`, do not resend. Query the original call, inspect device state/evidence, and decide whether a new call is safe; a redo must use a new call ID.

- CUA `effect: unverifiable` means the upstream tool could not verify whether the action took effect. Read back the window or field before continuing.
- Windows CUA background `type_text` may return `effect: unverifiable`; read back the field before proceeding.
- WebBridge schemas may have empty `properties`; this does not mean the action has no parameters. Follow the action's real inputs: `evaluate` uses `code`; `click` uses `selector` (including `@eN` refs).
- WebBridge `evaluate` has a per-call time limit. Start long work in the page and poll with short evaluations. After timeout, later calls may return `TOOL_UNAVAILABLE`; wait and inspect page state rather than resending the long script.
- In ego scripts, wait with `page.waitForTimeout(n)`, not `await new Promise(r => setTimeout(r, n))` (the latter may not return on Windows).
- Phone refs can silently point to a different element after a UI change. Take a fresh snapshot after every change; use refs only from the latest snapshot. `type` appends; use `fill` to replace. Phone `open` may emit normal success text on stderr.

## Desktop interaction

List windows, then use returned window IDs and refs; do not guess app names:

```sh
aru call --lease "$ARU_LEASE" --resource desktop:agent-desktop --tool list-windows --params '{}'
aru call --lease "$ARU_LEASE" --resource desktop:agent-desktop --tool snapshot --params '{"window-id":"<window-id>"}'
aru call --lease "$ARU_LEASE" --resource desktop:agent-desktop --tool click --params '{"ref":"<snapshot-ref>"}'
```

For elevation, use `sudo -n installer -pkg <pkg> -target /` on Mac; if it fails, stop and report that passwordless sudo is unavailable. On Windows, use `Start-Process -Verb RunAs -Wait` for MSI; if it hangs or the device becomes `locked`, stop and report that silent UAC is unavailable. Handle only privacy prompts caused by this task. On Mac, use `desktop:cua` with `UserNotificationCenter`, inspect element tokens (`tree_format: "elements"`), and click the `Allow` button. If the click is unverifiable, read back to confirm the prompt disappeared and the original command returned. Do not interact with unrelated prompts. `desktop:agent-desktop` cannot see these prompts.

## Browser interaction

Browser resources include the backend: `browser:webbridge:<profile>` or `browser:ego:<profile>`. If a profile has numbered slots (`#1`, etc.), use one available slot, not multiple slots for one task. Calls must use a resource actually held by the lease. Releasing the lease closes tabs opened by it and ends its session.

### ego scripts

`browser:ego:<profile>` supports `run_script`. Use the injected space name to create a task-specific space:

```sh
aru call --lease "$ARU_LEASE" --resource "browser:ego:<profile>" --tool run_script --params '{"script":"const space = await taskSpace(aru.space); console.log(\"ready\");"}'
```

Always use `taskSpace(aru.space)`. A fixed space name can make agents share the same space. Scripts execute on the device with `exec`-level privilege. With a single-slot profile, timeout/cancellation can terminate the whole ego instance, lose space/page state, and lose roughly the last 30 seconds of cookie writes. With multiple slots only the current call process is terminated; normal lease release preserves cookies.

## Phone and emulator interaction

Phone resource names have no colon (for example `ios-sim`, `android-emu`, `android-phone`); trust `aru status`. Acquire with `--resource`:

```sh
aru lease acquire --device <device> --resource ios-sim --ttl 15m
```

Actions include `open` (bundle ID), `snapshot`, `get`, `is` (selector expressions such as `label="Add"`, not bare refs), `press`, `fill` (replace), `type` (append), `scroll` (down only; amount 0–1), `back`, `wait` (up to 30000 ms), and `screenshot`. The node injects session and device from the lease; passing them is rejected. Follow `device_tools` for exact inputs. Typical flow:

```sh
aru call --lease "$ARU_LEASE" --resource ios-sim --tool open --params '{"bundle_id":"com.apple.MobileAddressBook"}'
aru call --lease "$ARU_LEASE" --resource ios-sim --tool snapshot --params '{}'
aru call --lease "$ARU_LEASE" --resource ios-sim --tool press --params '{"ref":"<snapshot-ref>"}'
```

Refs are valid only in the latest snapshot for this lease. After a UI change, snapshot again. Do not use generation-qualified upstream refs such as `@e12~s4`; use the returned `@e<N>`. A `screenshot` path is an ARU file ID; retrieve it with `aru file get <file-id> --out <local-file>`.

## Evidence and completion

The tested build must have a unique, visible identifier (such as a build number). After operating it, verify that identifier in a screenshot or snapshot; upload records or hashes alone do not prove which build is running.

```sh
aru evidence "$ARU_LEASE" --out <evidence-directory>
```

The evidence bundle includes system records and artifacts; optionally supply `--commit` and `--notes` for agent-reported information. Release all lease resources after collecting evidence.

## Error handling

Use a new call ID for every new invocation; never reuse an ID with different parameters.

| aru error | Response |
|---|---|
| `BUSY` | Resource is occupied; wait or select another authorized device. Do not poll aggressively. |
| `DEVICE_UNAVAILABLE` | Check `aru status`. For quarantine, distinguish a stuck in-flight call from `restart` or legacy `expired`; clear only your own restart or legacy expired quarantine after confirming the device is clean. Otherwise report device, resource, and reason. |
| `LEASE_EXPIRED` | The lease cannot be reused. Acquire a new lease, then decide whether repeating the action is safe. |
| `CAPABILITY_DENIED` | Stop and request a token with the required capability. |
| `UNAUTHORIZED` | Check authorization without printing the token. |
| `INVALID_FILE_REF` / `INVALID_FILE_NAME` | Upload again and use `aru-file:<id>`; filenames must not contain path separators. |
| `INVALID_URL` | Use a safe `http` or `https` URL; do not try loopback or link-local addresses. |
| `CALL_ID_CONFLICT` | The ID is bound to different parameters; generate a new ID. |
| `RESULT_UNKNOWN` | Do not resend. Query `aru call result --id <call-id>` and inspect device state. For UI actions such as press/fill, snapshot the current UI before deciding. |
| `STALE` | The action did not execute; take a fresh snapshot and use a current ref. |
| `TOOL_UNAVAILABLE` / `PERMISSION_MISSING` | Stop blind retries; repair the upstream tool or device permissions. |
| `PARTIAL` | Inspect returned data, file IDs, and evidence before deciding whether/how to retrieve missing artifacts. |

Windows screenshots may approach the upstream 5-second limit. Query call results and device state first; if another attempt is justified, use a new call ID. Other calls must not be automatically retried. `POLICY_DENIED` and `STALE_REF` are upstream tool codes, not aru-defined errors.

## MCP

Configure aru as an MCP stdio child process: `command` points to the aru binary and arguments include `mcp`. Supply `ARU_GATEWAY` and `ARU_TOKEN` in the host process environment, or pass `--gateway` and `--token` to `aru mcp`. Host config formats vary; inject secrets through the host's secret mechanism and never commit plaintext tokens.

After `lease_acquire` succeeds, later calls may omit the lease: the MCP process remembers its latest lease; explicit values take precedence, and releasing all resources clears it. Use `device_tools` to discover supported actions and each action's `input_schema`. `file_get` returns images up to 5 MB inline; other files are written to a temporary file on the MCP client and returned as a path.

Each MCP tool call blocks for at most 45 seconds. `lease_acquire` wait is capped at 45 seconds and returns `BUSY` if not acquired. `device_call` is submitted once; if it remains incomplete after 45 seconds, it returns `{"call_id","status":"RUNNING"}`. Poll with `call_result` using that call ID; do not submit the action again.
