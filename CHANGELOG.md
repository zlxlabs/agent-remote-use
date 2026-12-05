# Changelog

All notable changes to this project are documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

The project is in `0.x` early development; APIs and protocol versions may evolve between minor releases.

## [Unreleased]

### Added

- `ios-device` agentdevice resource for USB iPad/iPhone: target requires `udid`, non-empty `allowed_apps`, and a 10-character `ios_team_id` (optional `ios_bundle_id`), injected as `AGENT_DEVICE_IOS_TEAM_ID`/`AGENT_DEVICE_IOS_BUNDLE_ID` into the producer environment; action table excludes `type` (fails and restarts the runner on real devices) and adds `home`; untrusted-certificate, missing-provisioning-profile, and disabled-DevToolsSecurity failures map to `PERMISSION_MISSING` with the fix in the message. Contract recordings in `adapter/agentdevice/testdata/0.21.37-ios-device/` (Refs #218).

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
