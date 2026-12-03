# Security Policy

## Supported versions

This project is in the v0.1.x series. Only the latest
release (or the latest commit on the default branch) is supported.
Older builds do not receive security fixes; please upgrade to the
latest version before reporting an issue.

## Reporting a vulnerability

Please do **not** open a public issue for security problems.

Report vulnerabilities privately through GitHub's
[Private vulnerability reporting](https://docs.github.com/en/code-security/security-advisories/guidance-for-reporting-security-vulnerabilities/privately-reporting-a-security-vulnerability):
open the repository's **Security** tab and choose **Report a
vulnerability**. Include a description, reproduction steps, and the
version or commit you tested against.

We will acknowledge reports, work on a fix, and credit reporters who
wish to be credited once a fix is released.

## Deployment boundaries

`aru` is a thin gateway that lets multiple agents share real devices.
It assumes the following boundaries. Violating them is out of threat
model:

- **Private network only.** Keep the gateway reachable only over a private overlay
  (for example a tailnet), with ACLs restricting which clients can reach it.
  `aru up` enables self-signed TLS by default and pins the gateway SPKI in clients and nodes.
  listen address and data directory must be configured explicitly;
  the gateway refuses to start with defaults instead of binding to
  all interfaces (`cmd/aru/main.go`, `gateway.Run`; deployment guide:
  `docs/deploy.md`).

- **Devices make outbound connections only.** A node dials the
  gateway over a WebSocket connection it initiates
  (`node/node.go`, `websocket.Dial`); no inbound ports are opened on
  devices.

- **Upstream listener binding checks are contract-based, not socket scans.** For
  WebBridge, the node requires an explicit `--addr` in the node's profile arguments
  and fails closed unless its host is a loopback IP; an absent or unparseable address
  makes that resource unavailable. The node does not enumerate operating-system
  sockets, and this check does not establish the binding of ego, agent-device,
  cua-driver, or agent-desktop. Verify those upstreams' own binding behavior during
  deployment; configure listeners to use loopback only.

- **Tokens are stored hashed.** The gateway stores only the SHA-256
  hash of every token (`gateway/gateway.go`, `hashToken`); plaintext
  tokens are shown once at creation and must be stored by the owner.

- **`exec` is disabled by default.** Executing commands on a device
  requires both the node to run with `--allow-exec`
  (`cmd/aru/main.go`, `node/adapter_exec.go`) and the agent token to
  declare the `exec` capability (`node/stage_authorize.go`). It is an
  interface constraint, not a sandbox.

- **Audit records do not store raw tool parameters.** Every top-level
  call parameter is stored as a keyed HMAC (`gateway/capability.go`
  `auditParams`) unless the adapter action lists it in
  `AuditPlainFields` or `FileFields`. Nested values follow that
  top-level field; there is no recursive whitelist. `exec` keeps
  `argv` in plaintext and HMAC-masks each `secrets` value.
