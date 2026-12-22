# Threat model

`aru` connects clients to devices through a Go gateway and outbound-connected nodes. Adapters execute operations on node resources; packaging and container builds distribute the executable. The gateway must be restricted to a private network, with transport and deployment assumptions described in [SECURITY.md](SECURITY.md).

## Boundaries and assets

Clients, gateway, nodes, devices and adapter upstreams cross distinct trust boundaries. Credentials, pairing material, lease ownership, device data, audit records, build inputs and release artifacts are sensitive. Nodes initiate connections to the gateway; upstream listener isolation must be verified independently. A compromised node or device is not a sandboxed execution environment.

## Invariants

- Tokens are stored as hashes; plaintext tokens are disclosed once and protected by their owners. Do not log tool parameters except the explicitly documented audit fields.
- A holder must have an authorized, active lease for the requested resource; reclaim and quarantine protect resources whose state cannot safely be reused. Calls are at most once and errors propagate without automatic resend.
- Command execution requires both node opt-in and token capability; it is not a sandbox. Adapter declarations and node execution remain separated.
- Build contexts, dependencies and packaging inputs are supply-chain boundaries; keep credentials and local deployment data out of images and releases. The container runs as a non-root user.

Report vulnerabilities privately as described in SECURITY.md, not in public issues.
