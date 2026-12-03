# Repository Guidelines

<!-- Machine-readable repository declarations; keep these keys and values stable. -->
risk-tier: internal
observability: ci
verify-remote: gate.yml
verify-remote-main: main-verify.yml
verify-remote-evidence: main-verify.yml / verify :: MAIN-VERIFY-TESTED-EVIDENCE-V1 sha=(?P<sha>[0-9a-f]{40}) suite=make-test

See [CONTRIBUTING.md](CONTRIBUTING.md) for the complete contribution guide, including development, testing, and pull request conventions.

## Repository invariants

- Use the `golang:1.25` Docker toolchain. `CGO_ENABLED=0` builds must remain supported; run `make lint` and `make test` before submitting changes.
- Calls are at-most-once: never retry or automatically resend. Errors fail fast and propagate.
- Use the domain terms `lease`, `holder`, `device`, `resource`, `reclaim`, and `quarantined` consistently.
- Never commit tokens, private network addresses, or real host and device names. Never log tool parameters; tokens are stored only as hashes.
- Keep adapter declarations in `adapter/<name>/decl`, register declarations in `gateway/decl_<name>.go`, and register node execution in `node/adapter_<name>.go` via `registerAdapterAttacher`. Session-backed adapters also use `registerSessionBinder`. Do not add central adapter lists.
