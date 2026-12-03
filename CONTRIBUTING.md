# Contributing to agent-remote-use

Thanks for your interest in contributing! This document describes the
project, tooling, process, and conventions for human contributors and
coding agents. Follow the guidance below when opening an issue or pull request.

## Project overview

`aru` is a thin gateway that lets multiple agents safely share real
Windows, macOS, and Linux devices over a private network. One Go binary
(`cmd/aru`) provides three run modes: `gateway`, `node`, and `client`
commands. It handles authentication, leases, forwarding, file
transfer, and audit only; desktop and browser actions are performed by
upstream open-source tools that are integrated through adapters.

The authoritative design document is
`docs/designs/agent-remote-use.md`; the deployment guide is
`docs/deploy.md`.

## Toolchain

There is no `go` binary expected on your `PATH`; the toolchain runs
inside the Docker image `golang:1.25` (see the `Makefile`):

- `make lint` — `gofmt` with no diffs, `go vet ./...`, cross-compiles
  `windows/amd64`, `darwin/arm64`, and `linux/amd64` with
  `CGO_ENABLED=0`, and checks that `gateway` does not import adapter
  execution packages (only their `/decl` declaration packages).
- `make test` — `go test -race ./...` (CGO is enabled for tests only;
  shipped builds are always `CGO_ENABLED=0`).
- `make dist VERSION=x.y.z` — cross-builds six platform binaries and
  a `SHA256SUMS` file. `VERSION` must be a valid semantic version.

Both `make lint` and `make test` must pass before every commit that
you intend to be reviewed.

## Issues

Use the public Bug Report form for reproducible bugs. Include the output of
`aru version` and a **redacted** `aru doctor --json` report, along with your
role (`gateway`, `node`, or `client`), operating system and architecture, and
reproduction steps. Remove tokens, real private-network IP addresses, and logs
containing plaintext parameters before posting. Report security vulnerabilities
privately as described in [SECURITY.md](SECURITY.md); do not post them as public
issues.

## Pull requests

- One increment per pull request; keep `main` usable after each merge.
- Branch names follow `feat/*`, `fix/*`, `docs/*`, `chore/*`.
- Commit messages use Conventional Commits prefixes
  (`feat:`, `fix:`, `docs:`, `chore:`, `test:`, ...).
- Before opening a pull request, run `make lint test` locally; both
  must pass, and this only needs Docker (no credentials).
- CI on pull requests from forks runs only after a maintainer
  approves it; the full automated review is then run by maintainers
  on an in-repo branch, with the results posted back to your pull
  request.
- Merging still requires all checks green plus maintainer review.
- Do not commit `.env*` files, addresses, tokens, or real host and
  device names; documentation examples use placeholders such as
  `mac1`, `win1`, and `<gateway-host>`.

## Code conventions

- Go standard formatting; `CGO_ENABLED=0` must keep single-command
  cross-compilation possible.
- Dependencies are kept minimal (SQLite via `modernc.org/sqlite`,
  WebSockets via `github.com/coder/websocket`); any new dependency
  needs a stated reason.
- No fallbacks, automatic retries, or defensive try/catch: errors
  fail fast and propagate. The call semantics are **at most once** —
  a call is never automatically re-sent.
- Error codes are defined only in the `proto` package, as
  upper-case literals (for example `LEASE_EXPIRED`).
- Use the domain vocabulary: `lease`, `holder`, `device`,
  `resource`, `reclaim`, `quarantined`.
- No bare role file names (`utils`, `helpers`, `types`, `common`).
- Log lines carry `call_id`, `lease_id`, and `device`; tool
  parameters are never logged.
- Tests live next to the code they test, named
  `<sourcefile>_test.go`, table-driven where possible, using an
  injectable clock and controllable pause points instead of sleeps.

## Testing guidelines

- Tests cross real entry points: the first end-to-end test walks
  acquire → call → release through the echo adapter.
- Every test must have an answer to "which bug does this catch?" —
  say what breaks when the code under test regresses.
- Tests that cross a process boundary assert the actual `argv` or
  HTTP request body the node sends to the upstream tool, not just
  internal structs.
- Fake upstreams must use request and response shapes recorded from
  the real upstream or derived from its `--help`; an undeclared
  option or shape must fail the test. When adding a tool or upgrading
  an upstream version, verify the real shapes first.
- Ports in tests are assigned randomly (port `0`), data directories
  use temporary directories.

## Gate quality shortcut

The CI quality step (`scripts/gate-quality`) runs `make lint` and `make test`
for every pull request, except when all changed paths are Markdown documents
that no test reads: they must end in `.md`, lie outside any `testdata/` or
`skills/` directory (at any depth), and have a basename absent from the
blacklist in `internal/gatequality/quality.go`. A pull request touching only
such documents skips the build; anything else — including images under
`docs/` — runs the full suite.

The blacklist holds `.md` basenames that tests reference as string literals
or that `go:embed` directives pull in (`README.md`, `README.zh-CN.md`,
`deploy.md`, `deploy.zh-CN.md`). When a new test starts reading a document,
add its basename to the blacklist;
`TestBlacklistCoversReferencedDocuments` fails and names the missing entry.
Comment mentions do not count — only string literals and embed directives
are scanned.

## Adding an adapter

Adapters are compiled into the binary; they are not plugins. Adding or
changing one requires rebuilding both the gateway and the node, then
shipping them as one Release. Version skew is unsupported.

Layout under `adapter/<name>/`:

- `adapter/<name>/decl` holds the pure declaration data (tools,
  capabilities, file fields, audit rules) used by both gateway and
  node; the execution code is used by the node only.
- `gateway/decl_<name>.go` registers the declaration with the
  gateway.
- `node/adapter_<name>.go` registers the execution side via `init`.
  Call `registerAdapterAttacher` so `New` mounts the adapter
  (Start/Close, lease observers). Session-like resources also call
  `registerSessionBinder` in `node/session_binder.go` to bind a lease
  session (for example WebBridge `session`).

You do not need to edit central adapter lists in `gateway.go` /
`node.go`. See `adapter/echo/` for the smallest example and
`adapter/webbridge/` plus `node/session_binder.go` for the session
pattern.

Tests must record request and response shapes from the real upstream
(or its `--help`); an undeclared option or shape fails. Walk a real
entry point the way echo does: acquire → call → release through the
actual gateway/node/client, not only internal structs.

### Test matrix for new adapters

Adding `adapter/<name>/` (including its `decl` package),
`gateway/decl_<name>.go`, and `node/adapter_<name>.go` requires tests
in the five areas below. Each item names existing tests that
demonstrate the pattern; follow the pattern, not just the file name.
All paths are relative to the repository root.

1. **Declaration (`decl`) consistency.** Lock the declared shape —
   action set, abortability, file fields, and the audit plain-field
   whitelist — so that a schema edit is a deliberate, reviewed change:
   - `adapter/agentdevice/decl/decl_test.go` — exact action set and
     audit whitelist (`text`/`selector`/`bundle_id` must stay HMAC).
   - `adapter/ego/decl/decl_test.go` — closed input schema and
     node-allocated output field.
   - `gateway/decl_agentdevice_test.go` — gateway-side validation of
     resource-to-adapter mapping, including one adapter serving
     several resources.

2. **Node mounting** (`registerAdapterAttacher` /
   `registerSessionBinder`). Prove that `node.New` mounts the adapter
   when configured, leaves it unmounted when absent, fails fast on bad
   config, and binds lease sessions where the adapter has session-like
   resources:
   - `node/adapter_registry_test.go` — resources resolve to adapter
     declaration names; an undeclared invoker is dropped.
   - `node/adapter_start_test.go` — a Start failure is scoped to the
     failed adapter's lifecycle resources.
   - `node/adapter_cua_test.go`, `node/adapter_agentdevice_test.go` —
     attach when configured / stay unmounted when absent / fail fast
     on bad config, plus session-binder injection of the lease
     session.
   - `node/adapter_ego_test.go` — the session binder follows the
     actual adapter declaration, and conditional mounting (only when
     its prerequisites hold).

3. **Cross-boundary payloads.** Assert the actual `argv` or HTTP
   request body sent to the upstream tool, with fake-upstream shapes
   recorded from the real upstream or derived from its `--help`;
   undeclared options must fail:
   - `adapter/desktop/desktop_test.go` — argv matches the upstream
     `--help` spec; the fake rejects undeclared options.
   - `adapter/cua/cua_recordings_test.go` and
     `adapter/cua/cua_recordings_win_test.go` — replay recorded
     upstream exchanges for both platforms.
   - `adapter/agentdevice/agentdevice_replay_test.go` — replay
     recorded upstream exchanges.
   - `adapter/webbridge/webbridge_test.go` — the adapter POSTs the
     actual command payload to the profile daemon; the fake daemon
     rejects a legacy request shape.

4. **Reclaim post-verification and quarantine.** Exercise cleanup
   after reclaim, the verdict the node reports, and the quarantine
   path when cleanup cannot be proven:
   - `node/reclaim_verdict_test.go` — reclaim verdicts (proven clean,
     unknown, failed) and recovery through status frames.
   - `gateway/reclaim_quarantine_test.go` — quarantined resources
     stay out of revalidation until an admin clears them.
   - `adapter/agentdevice/cleanup_takeover_test.go` and
     `adapter/agentdevice/agentdevice_cleanup_test.go` — cleanup and
     cleanup-takeover behavior on the adapter side.
   - `node/adapter_ego_test.go` — a cleanup failure quarantines the
     browser resource.
   - `node/adapter_webbridge_test.go` — a partial reclaim keeps
     sibling profile leases alive.

5. **Real-device manual checklist.** Automated tests cannot prove
   desktop behavior on real machines; the manual checklists in
   `docs/deploy.md` remain mandatory (macOS permissions under a
   LaunchAgent in a logged-in session — SSH results do not count;
   Windows in the interactive session — Session 0 lists are a false
   success; see "Real-device verification" below). Automated tests pin
   the failure modes the checklist guards against:
   - `adapter/desktop/desktop_test.go` — an empty window list means
     a non-interactive session, and a missing-permission health
     classification.
   - `node/permission_guide_test.go` and
     `node/permission_guide_lifecycle_test.go` — the macOS
     permission-guide sequence and revocation tracking.
   - `node/service_install_test.go` — service (LaunchAgent/systemd)
     installation wiring.

## Real-device verification

Automated tests cannot prove desktop behavior on real machines.
Verification that involves a real desktop follows the manual
checklists in `docs/deploy.md`:

- On macOS, permissions must be verified with the node running as a
  LaunchAgent in a logged-in desktop session; results obtained over
  SSH do not count.
- On Windows, the node must run in the interactive desktop session
  of a logged-in user; running it in Session 0 (for example as a
  system service) yields empty window lists, which is a false
  success.
