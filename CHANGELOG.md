# Changelog

All notable changes to this project are documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

The project is in `0.x` early development; APIs and protocol versions may evolve between minor releases.

## [Unreleased]

## [0.3.2] - 2026-12-24

### Upgrade notes

- Upgrade gateways, nodes, and clients together. The protocol version is still 5 and there are no database migrations or adapter declaration changes.

### Fixed

- WebBridge: remove the permanent `startedOnce` startup-failure cache and unify initial startup with runtime crash recovery in a single per-profile non-blocking supervisor loop with capped exponential backoff and bounded, sanitized stderr/exit diagnostics, so slow cold boots recover automatically in the same node process without restarting `aru-node` ([#623](https://github.com/zlxlabs/agent-remote-use/issues/623), [#626](https://github.com/zlxlabs/agent-remote-use/pull/626)).
- Node: remove the permanent `adapterFailures` blacklist and unify adapter admission, readiness frames, and reclaim health checks onto live `Health()` probes; add 30s-cooldown `Health()` recovery to `agentdevice` and `lcu` so repaired dependencies recover in-process ([#623](https://github.com/zlxlabs/agent-remote-use/issues/623), [#625](https://github.com/zlxlabs/agent-remote-use/pull/625)).

## [0.3.1] - 2026-12-20

### Upgrade notes

- Upgrade gateways, nodes, and clients together. The protocol version is still 5, but the `browser:webbridge:*` adapter declaration added `activate_tab`; a node on an older release stays online while its WebBridge resources are rejected until it is upgraded.

### Added

- WebBridge declares the upstream `activate_tab` action so leases can bring their own tabs to the foreground (`document.visibilityState === "visible"`) without taking over other sessions' or users' tabs ([#488](https://github.com/zlxlabs/agent-remote-use/issues/488), [#616](https://github.com/zlxlabs/agent-remote-use/pull/616)).

### Fixed

- WebBridge: verify upstream session continuity via `list_tabs` (`workId`) before `close_session` so manually closed lease tabs no longer cause false `upstream_session_reset` quarantines while still catching silent extension reloads and missing reconciliation fields ([#540](https://github.com/zlxlabs/agent-remote-use/issues/540), [#616](https://github.com/zlxlabs/agent-remote-use/pull/616)).
- Packaging: pass `[System.Management.Automation.Language.NullString]::Value` instead of `$null` to `[System.IO.File]::Replace` in `packaging/install.ps1` so reinstalling or upgrading on Windows PowerShell 5.1 succeeds ([#611](https://github.com/zlxlabs/agent-remote-use/issues/611), [#617](https://github.com/zlxlabs/agent-remote-use/pull/617)).
- Gateway: pump waiting lease queues when a resource recovers from `tool_unavailable` to `available` while preserving sequence advancement on unchanged readiness frames ([#602](https://github.com/zlxlabs/agent-remote-use/issues/602), [#618](https://github.com/zlxlabs/agent-remote-use/pull/618)).

## [0.3.0] - 2026-12-17

### Upgrade notes

- Upgrade gateways, nodes, and clients together. The protocol version is still 5, but the declarations of several adapters changed; a node on an older release stays online while its resources with a changed declaration are rejected until it is upgraded.
- Stop the gateway and back up its data directory first: the database is migrated to `0411`, and rolling back to an older release means restoring that backup. Records and files created after the upgrade are not in it, so stop the gateway and keep a separate copy of the upgraded data directory before restoring.
- Filesystem roots now live in `<data-dir>/fs.json`. An existing `fs_roots` in `node.json` still takes effect, but `aru join` refuses to re-pair until it has been moved ([#501](https://github.com/zlxlabs/agent-remote-use/issues/501), [#597](https://github.com/zlxlabs/agent-remote-use/pull/597)).

### Breaking

- The `list` action of the `fs` resource returns entry metadata only and no longer includes `version`; call its `stat` action (`aru call --resource fs --tool stat`) to obtain the `expected_version` needed to replace a file with `aru fs push` ([#518](https://github.com/zlxlabs/agent-remote-use/issues/518), [#606](https://github.com/zlxlabs/agent-remote-use/pull/606)).
- `aru fs push` rejects a target whose last path component is a symbolic link ([#509](https://github.com/zlxlabs/agent-remote-use/issues/509), [#590](https://github.com/zlxlabs/agent-remote-use/pull/590)).
- New caller-chosen call IDs must match `^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$` ([#524](https://github.com/zlxlabs/agent-remote-use/issues/524), [#552](https://github.com/zlxlabs/agent-remote-use/pull/552)).
- `exec` with a caller-supplied `PATH` resolves bare commands in that `PATH` only, and returns `BAD_REQUEST` when nothing matches ([#511](https://github.com/zlxlabs/agent-remote-use/issues/511), [#577](https://github.com/zlxlabs/agent-remote-use/pull/577)).
- Removed the obsolete `request` command from `aru-signing.zsh` ([#578](https://github.com/zlxlabs/agent-remote-use/pull/578)), and the legacy `bin` directory guesses for `agent-desktop` in manual `aru node run` setups ([#580](https://github.com/zlxlabs/agent-remote-use/pull/580)).

### Added

- Holders can cancel calls in `RESULT_UNKNOWN`; the response field `cancel_sent` tells whether a cancellation frame was written ([#514](https://github.com/zlxlabs/agent-remote-use/issues/514), [#552](https://github.com/zlxlabs/agent-remote-use/pull/552)).
- Evidence keeps the name, size, and hash of expired uploads, and history stays exportable after a device is removed ([#505](https://github.com/zlxlabs/agent-remote-use/issues/505), [#523](https://github.com/zlxlabs/agent-remote-use/issues/523), [#609](https://github.com/zlxlabs/agent-remote-use/pull/609)).
- WebBridge profiles report browser extension readiness, so disconnected profiles cannot be leased ([#541](https://github.com/zlxlabs/agent-remote-use/issues/541), [#603](https://github.com/zlxlabs/agent-remote-use/pull/603)).
- Ego `run_script` returns complete output bytes as files when inline text cannot represent them ([#531](https://github.com/zlxlabs/agent-remote-use/issues/531), [#561](https://github.com/zlxlabs/agent-remote-use/pull/561)).

### Security

- File references in `exec` arguments go through the same ownership, resource, and expiry checks as other inputs ([#533](https://github.com/zlxlabs/agent-remote-use/issues/533), [#544](https://github.com/zlxlabs/agent-remote-use/pull/544)).
- Navigation to unspecified IP addresses and out-of-range `exec` timeouts are rejected ([#598](https://github.com/zlxlabs/agent-remote-use/pull/598)).

### Fixed

- Leases: implicit renewal no longer shortens an explicitly extended expiry ([#500](https://github.com/zlxlabs/agent-remote-use/issues/500)); lease updates are serialized so a released lease cannot be restored on the node ([#525](https://github.com/zlxlabs/agent-remote-use/issues/525)); queued requests are re-evaluated when a device is disabled ([#556](https://github.com/zlxlabs/agent-remote-use/issues/556)); lease reads query only the selected leases ([#522](https://github.com/zlxlabs/agent-remote-use/issues/522)).
- Reclaim: the original reason decides the desktop's disposition on every recovery path ([#502](https://github.com/zlxlabs/agent-remote-use/issues/502), [#504](https://github.com/zlxlabs/agent-remote-use/issues/504), [#532](https://github.com/zlxlabs/agent-remote-use/issues/532)) and is kept as the end reason ([#568](https://github.com/zlxlabs/agent-remote-use/issues/568)); LCU reclaim is time-bounded ([#520](https://github.com/zlxlabs/agent-remote-use/issues/520), [#530](https://github.com/zlxlabs/agent-remote-use/issues/530)); WebBridge leases that never sent a command can be reclaimed while the extension is offline ([#542](https://github.com/zlxlabs/agent-remote-use/issues/542)).
- Pairing: an interrupted `aru join` resumes with the same command ([#513](https://github.com/zlxlabs/agent-remote-use/issues/513)); replacement pairing waits for the new credential to take over ([#503](https://github.com/zlxlabs/agent-remote-use/issues/503)); connected devices are reported even when the desktop is not ready ([#581](https://github.com/zlxlabs/agent-remote-use/pull/581)); re-pairing ignores permission snapshots from the previous node ([#613](https://github.com/zlxlabs/agent-remote-use/pull/613)).
- Gateway: a failed start no longer changes stored state, and the user service installed by `aru up --install` restarts after failures ([#526](https://github.com/zlxlabs/agent-remote-use/issues/526)); device states are reset on restart ([#587](https://github.com/zlxlabs/agent-remote-use/pull/587)); removing a half-disconnected device no longer blocks others ([#521](https://github.com/zlxlabs/agent-remote-use/issues/521)); the container image includes CA roots for HTTPS alerts ([#508](https://github.com/zlxlabs/agent-remote-use/issues/508)).
- Node: reconnects back off up to five seconds with summarized logs ([#515](https://github.com/zlxlabs/agent-remote-use/issues/515)); `aru node doctor` checks the installed desktop binary ([#516](https://github.com/zlxlabs/agent-remote-use/issues/516)); failed permission observations mark the desktop not ready instead of trusting earlier grants ([#507](https://github.com/zlxlabs/agent-remote-use/issues/507)); transient probe errors no longer hide an existing desktop failure ([#579](https://github.com/zlxlabs/agent-remote-use/pull/579)).
- Files: replacing a file with `aru fs push` keeps its permission bits and Linux access ACL ([#510](https://github.com/zlxlabs/agent-remote-use/issues/510)); re-referenced inputs are restored to their original bytes and empty artifacts upload correctly ([#506](https://github.com/zlxlabs/agent-remote-use/issues/506), [#534](https://github.com/zlxlabs/agent-remote-use/issues/534)); `aru fs push` works on multi-resource leases, and uncertain `fs` calls keep their call ID ([#535](https://github.com/zlxlabs/agent-remote-use/issues/535), [#536](https://github.com/zlxlabs/agent-remote-use/issues/536)).
- Clients: CLI, `aru doctor`, and MCP share one configuration path on every platform ([#517](https://github.com/zlxlabs/agent-remote-use/issues/517), [#539](https://github.com/zlxlabs/agent-remote-use/issues/539)); MCP reuses pinned connections ([#527](https://github.com/zlxlabs/agent-remote-use/issues/527)) and counts queueing time toward the 45-second budget ([#519](https://github.com/zlxlabs/agent-remote-use/issues/519)).
- Phones: Android package names follow Android rules, and expired pinned refs are rejected ([#529](https://github.com/zlxlabs/agent-remote-use/issues/529), [#537](https://github.com/zlxlabs/agent-remote-use/issues/537)).

## [0.2.0] - 2026-12-06

### Breaking

- Client-side pre-generated lease handles ([#494](https://github.com/zlxlabs/agent-remote-use/issues/494), [#498](https://github.com/zlxlabs/agent-remote-use/pull/498)): callers now generate `<lease_id>.<secret>` locally before calling `POST /v1/leases` and send `lease_id` (`l_` + 32 lowercase hex) and `holder_key_hash` (SHA-256 hex of `secret`) in the request body. The gateway no longer generates secrets or returns `lease` in the acquire response; missing or invalid credentials fail with `BAD_REQUEST`, and duplicate `lease_id` values return `CONFLICT`. Upgrade clients and gateways together; `aru lease acquire` adds `--handle-file` (`0600` atomic write before sending the request) and prints a recovery hint to `stderr` if a failure occurs after the request was sent.

### Added

- `ios-device` agentdevice resource for USB iPad/iPhone: target requires `udid`, non-empty `allowed_apps`, and a 10-character `ios_team_id` (optional `ios_bundle_id`), injected as `AGENT_DEVICE_IOS_TEAM_ID`/`AGENT_DEVICE_IOS_BUNDLE_ID` into the producer environment; action table excludes `type` (fails and restarts the runner on real devices) and adds `home`; untrusted-certificate, missing-provisioning-profile, and disabled-DevToolsSecurity failures map to `PERMISSION_MISSING` with the fix in the message. Contract recordings in `adapter/agentdevice/testdata/0.21.37-ios-device/` (Refs [#218](https://github.com/zlxlabs/agent-remote-use/issues/218), [#493](https://github.com/zlxlabs/agent-remote-use/pull/493)).

### Fixed

- Queue disconnect orphan handling and same-token BUSY self-lock hint ([#494](https://github.com/zlxlabs/agent-remote-use/issues/494), [#498](https://github.com/zlxlabs/agent-remote-use/pull/498)): `waitForQueue` drains and logs leases granted right as the client disconnects, and BUSY self-lock hints match by `HolderTokenID` instead of display holder label.
- macOS (`darwin`) `exec` lease process reclaim ([#491](https://github.com/zlxlabs/agent-remote-use/issues/491), [#497](https://github.com/zlxlabs/agent-remote-use/pull/497)): `publishLeaseProc` atomically records `{"mode":"observe_only","pgid":N}` instead of skipping on macOS; node reclaim checks whether the process group is empty without killing across restarts, quarantining if live members remain, observation fails, or the record is empty or corrupt.
- Pairing consumption handshake boundary coverage and WebBridge active-tab documentation ([#490](https://github.com/zlxlabs/agent-remote-use/issues/490), [#496](https://github.com/zlxlabs/agent-remote-use/pull/496)): added handshake boundary tests in `gateway/ws_hello_test.go` and updated `docs/deploy.md` and `docs/deploy.zh-CN.md` to clarify that borrowing a user's existing tab is not currently supported.
- Eliminated the background reclaim sweep race in `gateway/quarantine_clear_test.go` by placing quarantined test leases into ended post-reclaim state instead of pending-reclaim state.

## [0.1.1] - 2026-12-03

### Added

- Public `ubuntu-latest` CI workflow (`gate.yml`) and upstream-gated `main-verify.yml` ([#480](https://github.com/zlxlabs/agent-remote-use/pull/480)).
- Agent-assisted onboarding and usage guides (`docs/usage.md`, `docs/usage.zh-CN.md`, `skills/aru/SKILL.md`, `skills/aru/SKILL.zh-CN.md`), copyable agent setup prompts in `README.md` / `README.zh-CN.md`, and unified public contribution guidance ([#478](https://github.com/zlxlabs/agent-remote-use/pull/478), [#479](https://github.com/zlxlabs/agent-remote-use/pull/479), [#482](https://github.com/zlxlabs/agent-remote-use/pull/482), [#484](https://github.com/zlxlabs/agent-remote-use/pull/484), [#485](https://github.com/zlxlabs/agent-remote-use/pull/485)).

### Fixed

- Node self-heal forces cleanup proof and gates clear on inflight calls ([#489](https://github.com/zlxlabs/agent-remote-use/pull/489)).
- WebBridge reclaim proves session cleanup via `close_session` with a positive success gate ([#481](https://github.com/zlxlabs/agent-remote-use/issues/481), [#486](https://github.com/zlxlabs/agent-remote-use/pull/486)).
- Node installers (`packaging/install.sh`, `packaging/install.ps1`) add the `client` role and refresh onboarding docs ([#483](https://github.com/zlxlabs/agent-remote-use/pull/483)).

## [0.1.0] - 2026-12-03

### Added

- End-to-end onboarding across macOS, Windows, and Linux: `aru up` initializes a TLS gateway with SPKI pinning, `aru pair` issues one-time invite strings with local confirmation, `aru join` installs a persistent user service (`LaunchAgent`, Windows Task Scheduler, or `systemd --user`) and guides macOS permissions, `aru doctor` runs read-only diagnostics plus `--test` closed-loop probes (`desktop:agent-desktop`, or `echo` on headless nodes), and `aru leave` cleanly revokes and uninstalls the node.
- Companion filesystem resource `fs` (`aru fs pull` / `push` / `list` / `wait` and MCP tools) with lease-scoped isolation, atomic publish, and per-lease reclaim.

- Single `aru` binary with three run modes: gateway, node, and client
  (CLI plus MCP). The gateway covers authentication, leases,
  forwarding, file transfer, and audit.
- Leases with read-write-lock mutual exclusion: a desktop lease is
  exclusive per device session, browser profiles can run in parallel,
  multi-resource requests are atomic, TTL renewal counts every call,
  and a hard lifetime cap survives gateway downtime.
- Lease waiting queues: `aru lease acquire --wait` keeps one queue
  entry across all candidate devices with strict arrival-order
  fairness within candidates ([#45](https://github.com/zlxlabs/agent-remote-use/issues/45)).
- File channel: SHA-256-verified uploads, `aru-file:<id>` placeholders
  so literal paths never reach upstream tools, result-file retrieval,
  and per-lease evidence export.
- Desktop adapter for `agent-desktop`, plus an optional `cua-driver`
  backend exposed as a separate `desktop:cua` resource that coexists
  with, and is mutually exclusive against, `desktop:agent-desktop`.
- Browser profile adapters for WebBridge and ego, each able to split
  one profile into N single-holder slot resources sharing one
  instance.
- `exec` adapter for running processes on a device, disabled by
  default: it requires both the node's `--allow-exec` flag and the
  agent token's `exec` capability.
- Per-resource reclaim with draining and quarantined states, health
  checks, admin recovery via `aru admin device clear`, and optional
  Enterprise WeChat alerts for sustained quarantines with `aru admin alert test`.
- Deployment assets: Linux systemd gateway unit, Docker compose
  example, release binaries for six OS/arch platforms with
  `SHA256SUMS`, Windows and macOS node install scripts, and an agent
  skill for CLI usage.
- CLI `--help` for gateway, node, and client commands.
- Evidence export fails when a referenced artifact is missing; MCP
  `file_get` checks SHA-256 before returning bytes.
- Retention: uploaded temp files 24 hours, lease artifacts and call
  results 7 days, audit rows 90 days.
- English deployment guide: `docs/deploy.md` is the English version of
  the deployment guide; the original Chinese guide moved to
  `docs/deploy.zh-CN.md`.

### Changed

- Removed the legacy manual node-install attachments; use `install.sh` / `install.ps1`
  and `aru join` instead.
- Protocol version 5: hello handshake carries adapter declaration digests and per-resource rejection, reclaim and clear receipts carry an operation identity, and active session loss is generalized to `resource_lost`. The gateway and node must be upgraded as a pair; a node on a mismatched protocol version is rejected and its device shows `version_mismatch` instead of serving calls.
- Adapter declarations are resolved per device, so different devices
  can serve different resources for the same adapter ([#49](https://github.com/zlxlabs/agent-remote-use/pull/49)).
- Audit records an HMAC of tool parameters by default; adapters
  declare the few fields that may be stored in plaintext.
- External deploy docs and Release attachments are self-contained:
  `aru-signing.zsh` and `aru-gateway.service` ship on the GitHub
  Release; install commands use download-directory filenames.

### Breaking

- Resource names now include the backend ([#96](https://github.com/zlxlabs/agent-remote-use/issues/96)). `desktop` is
  `desktop:agent-desktop`; WebBridge resources are
  `browser:webbridge:<profile>` (and `#N` slots); ego resources are
  `browser:ego:<profile>`. `desktop:cua` is unchanged. Old names are
  not aliased: tokens issued with old grants, and acquire requests
  that use old names, fail fast as undeclared or not-whitelisted.
  Re-issue tokens with the new names and upgrade nodes to the same
  Release as the gateway. Config file formats (`webbridge.json`,
  `ego-profiles.json`, `cua.json`) are unchanged. CLI `--desktop`
  means `desktop:agent-desktop`; `--browser` requires a backend, for
  example `--browser webbridge:work` or `--browser ego:work#2`.
- Windows node installer requires `-AruExe <downloaded-binary>` and
  copies it to the install directory as `aru.exe`. It no longer reads
  `aru.exe` from the script directory.

### Fixed

- Node token revoke closes the live WebSocket; `aru admin device retoken` rotates an existing device's node token without changing its name or agent grants; duplicate device add no longer leaves an orphan token.
- The gateway resumes pending reclaims when a device returns online,
  instead of only when the node reconnects ([#80](https://github.com/zlxlabs/agent-remote-use/issues/80)).
- The Windows node is supervised by a restart loop in `run-node.ps1`
  with a fixed 5-second restart delay ([#81](https://github.com/zlxlabs/agent-remote-use/issues/81)).
- `aru admin device clear` finishes the original reclaim of leases
  the gateway already marked as ended ([#35](https://github.com/zlxlabs/agent-remote-use/issues/35)).
- Call identity for deduplication is a keyed HMAC of the raw
  parameters and no longer depends on audit masking ([#50](https://github.com/zlxlabs/agent-remote-use/issues/50)).
- `result_file` references are bound to their call, and all call
  response paths (first response, duplicate submission, `aru call
  result`) are projected from a single place ([#15](https://github.com/zlxlabs/agent-remote-use/issues/15)).
- `exec` reports `stdio_truncated` when output pipes are force-closed,
  and process cleanup is owned by a single lease lifecycle ([#15](https://github.com/zlxlabs/agent-remote-use/issues/15), [#39](https://github.com/zlxlabs/agent-remote-use/issues/39)).
- Tokens grant only resources the node actually declared ([#17](https://github.com/zlxlabs/agent-remote-use/issues/17)).
- A desktop liveness failure no longer blocks browser resources on
  the same device.
- Windows node lifetime hardening: path-derived Task Scheduler names, single-layer `conhost --headless` launch chain, `node.lock` mutual exclusion, and Windows `fs` parent-directory resolution via `GetFinalPathNameByHandle`.
- Gateway, node, and adapter reliability hardening: file quota and stream cap enforcement, cross-token `call_id` disambiguation, per-resource partial reclaim gates, sweep-driven reclaim reconciliation, `fs` companion reclaim-failure terminal state with `aru admin device clear` recovery, and bounded adapter teardown for WebBridge, desktop, exec, and LCU.
