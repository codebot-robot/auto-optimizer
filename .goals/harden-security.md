---
eternal: true
verify: 'test -z "$(gofmt -l .)" && go vet ./... && go test ./...'
---
# Harden security boundaries

Code under `pkg/`, `cmd/`, and hand-maintained manifests under `k8s/` enforces
the security model in `docs/design.md`. The control plane isolates untrusted
repository code, protects credentials, and validates all untrusted inputs.

Sandboxes hold no GitHub tokens, model keys, or cluster credentials. The
control plane keeps secrets out of sandbox pod specs, environment variables,
HTTP responses, error strings, and log fields. State files, private keys, and
temporary files use restrictive permissions.

File stores, web handlers, git helpers, and sandbox tools validate untrusted
identifiers, file paths, redirects, and command arguments to block path
traversal and flag injection. The web UI enforces authentication, allowlist
checks, anti-forgery tokens, hardened cookie attributes, and HTTP security
headers. HTTP handlers return safe error messages without leaking internal
paths or system details. Handlers log full diagnostics through
`scoped.Log(ctx)`.

Candidate export and verification enforce the `.goals/` and metric-script edit
restrictions reliably. Sandbox pods and control-plane workloads run
unprivileged with dropped Linux capabilities, no unnecessary service account
token mounts, and least-privilege Kubernetes RBAC.

Each change fixes a concrete security defect or missing defense-in-depth
safeguard confirmed in the codebase. Every Go fix verifies the rejected input
or hardened boundary with deterministic tests that run without network access.
Tests follow `AGENTS.md` and avoid thin wrapper checks, static copy assertions,
or test-only constructor seams. Changes respect deliberate architectural
choices in `docs/design.md`, such as keeping the gRPC session API
unauthenticated on a trusted network and omitting per-sandbox `NetworkPolicy`
resources. Changes avoid speculative abstractions and local workarounds for
upstream projects such as `agent-sandbox`, `service-portals`, and
`in-cluster-storage`.

Each pull request addresses one security issue in a single package or component
and changes at most about 200 lines including tests. Pull requests leave
`.goals/`, unrelated packages, and generated files such as `zz_generated.*.go`,
`*.pb.go`, and `k8s/crds/` untouched.
