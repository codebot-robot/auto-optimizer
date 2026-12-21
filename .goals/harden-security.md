---
eternal: true
verify: 'test -z "$(gofmt -l .)" && go vet ./... && go test ./...'
---
# Harden security boundaries

Code under `pkg/`, `cmd/`, `spiffe/`, and hand-maintained manifests under `k8s/`
enforces the security model in `docs/design.md`. The control plane isolates
untrusted repository code, protects credentials, and validates untrusted inputs
across real trust boundaries.

Sandboxes hold no GitHub tokens, model keys, or cluster credentials. The
control plane rejects embedded credentials at input boundaries. It isolates
secrets structurally in types with unexported fields and safe `String`,
`GoString`, `MarshalText`, and `MarshalLog` formatting instead of scattering
ad-hoc string redactors across call sites. Secrets stay out of sandbox pod
specs, environment variables, HTTP responses, error strings, and log fields.
State files, private keys, and temporary files use restrictive permissions.

File stores, web handlers, git helpers, and sandbox tools validate untrusted
HTTP requests, sandbox inputs, external responses, identifiers, file paths,
redirects, and command arguments to block path traversal and flag injection.
Outbound HTTP clients reuse the shared `pkg/httpclient` helpers for timeouts,
bounded response reads, and strip-auth redirect handling instead of adding
one-off per-package redirect blockers. Credential isolation prefers
non-breaking safeguards over hard-blocking behavior that trusted APIs
legitimately use. Input validation removes loose string-parsing fallbacks and
reuses standard-library parsers or shared helpers such as `url.Parse` and
`state.ParseRepoURL` instead of writing parallel custom parsers. Hardening
leaves trusted operator CLI flags, environment variables, and cluster
ConfigMaps flexible for local and in-cluster endpoints.

The web UI enforces authentication, allowlist checks,
`net/http.CrossOriginProtection` on mutating routes, hardened cookie
attributes, and HTTP security headers. Mutating routes rely on
standard-library cross-origin protection rather than custom CSRF tokens. HTTP
handlers return safe error messages without leaking internal paths or system
details. Handlers log full diagnostics through `scoped.Log(ctx)`.

The gRPC session server enforces fail-closed TLS 1.3 mutual TLS using `spiffe/`
whenever `--listen` is enabled without `--insecure-no-auth`. When SPIFFE mutual
TLS is configured, servers and clients verify trust bundles, peer certificates,
and authorized SPIFFE IDs strictly without falling back to plaintext. CLI
clients default to plaintext when no SPIFFE flags or `AO_SPIFFE_*` environment
variables are set.

Candidate export and verification enforce the `.goals/` and metric-script edit
restrictions reliably. Sandbox pods and control-plane workloads run
unprivileged with dropped Linux capabilities, no unnecessary service account
token mounts, and least-privilege Kubernetes RBAC.

Each change fixes a concrete security defect or missing defense-in-depth
safeguard confirmed in the codebase. Every Go fix verifies the rejected input
or hardened boundary with deterministic tests that run without network access.
Tests follow `AGENTS.md` and avoid thin wrapper checks, static copy assertions,
or test-only constructor seams. Changes respect deliberate architectural
choices in `docs/design.md`, such as omitting per-sandbox `NetworkPolicy`
resources. Changes preserve `--insecure-no-auth` for local `kind` development.
Changes avoid speculative abstractions and local workarounds for upstream
projects such as `agent-sandbox`, `service-portals`, and `in-cluster-storage`.

Each pull request addresses one security issue in a single package or component
and changes at most about 200 lines including tests. Pull requests leave
`.goals/`, unrelated packages, and generated files such as `zz_generated.*.go`,
`*.pb.go`, and `k8s/crds/` untouched.
