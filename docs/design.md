# auto-optimizer design

This document is the source of truth for the auto-optimizer architecture, the
boundaries between its components, and the reasons behind its design decisions.
Keep this document current when architectural boundaries change, and record
changes of direction in the Decisions table with a date.

## What it is

You put goals in a `.goals/` directory in your repository and push to GitHub.
auto-optimizer detects the changes, runs coding agents in Kubernetes sandboxes
against a clone of your repository, and opens pull requests that make progress
on those goals. Maintainers review the pull requests, give feedback, and merge.

The canonical goal is a performance benchmark. It specifies a command that
prints a number, a direction, and an improvement threshold. Goals can also cover
broader objectives such as code quality bars, feature lists, or migrations. For
a benchmark goal, the harness re-measures the candidate and decides whether to
open a pull request. For a softer goal, the agent submits the pull request as a
proposal and the maintainer judges the result.

## Terms

- A **goal** is a Markdown file under `.goals/` that describes work for an agent
  and carries optional machine-readable settings.
- A **run** is one attempt to make progress on one goal from a single base
  commit. A run ends in a pull request or a recorded reason why none opened.
- A **sandbox** is a `Sandbox` resource from `kubernetes-sigs/agent-sandbox`
  that isolates command and filesystem execution for a run.
- The **workspace** is the sandbox's `/workspace` volume. It holds the
  repository clone and the agent's working files.
- A **session** is one LLM conversation with tools. A run starts a top-level
  session and can spawn child sessions that share its sandbox and workspace.
- The **control plane** is the `ao serve` Deployment. It watches repositories,
  reconciles runs, drives sessions, and serves the web UI and session API.
- A **forge** abstracts repository and pull request operations across backends
  such as GitHub or a plain git remote.
- The **portal** is `gke-labs/service-portals` running in per-node NRI mode. It
  intercepts sandbox network traffic so sandboxes reach external services
  without holding credentials.
- A **workflow** is a resumable multi-step process that persists its state
  between steps so it survives crashes. See
  [Workflows architecture](architecture/workflows.md).

## Decisions

| Date | Topic | Decision |
|---|---|---|
| 2026-12-21 | gRPC session API authentication | The gRPC session API requires TLS 1.3 mutual TLS with SPIFFE X.509-SVIDs. A separate least-privilege `ao-spiffe-credentials` Job provisions the trust authority and server SVID so the `ao` control plane holds no Secret RBAC. The server reloads credentials from disk on each handshake and fails closed without SPIFFE credentials unless an operator passes `--insecure-no-auth` for local development. |
| 2026-11-22 | HeroRun as workflow state | `HeroRun` in `kube-apiserver` is the authoritative source of truth for a run's workflow state. The web UI and CLI read `HeroRun` through the Kubernetes client. Transcripts, tool outputs, and event logs stay on the state volume to respect etcd size limits and avoid write churn. Disk exports exist only for human inspection. An aggregated API server can replace etcd storage later if scale requires it. See [Workflows architecture](architecture/workflows.md). |
| 2026-11-17 | Web UI authentication | Users sign in with GitHub through the OAuth authorization-code flow. The server keeps a signed `Secure` session cookie and stores no GitHub token. An allowlist of GitHub logins controls access. The gRPC session API has no authentication and must stay on a trusted network. |
| 2026-11-09 | Sandbox lifetime | Each run sandbox receives one expiration time at creation equal to the run deadline plus a grace period. Nothing extends that expiration afterwards, and the orchestrator deletes the sandbox when the run ends. |
| 2026-10-23 | Sandbox transport | The control plane drives sandboxes through agent-sandbox's `sandboxd` over gRPC and HTTP. We write no custom in-sandbox server and do not use `pods/exec`. Because we also maintain agent-sandbox, we fix gaps upstream instead of working around them. |
| 2026-10-23 | Agent loop | The LLM loop runs in the control plane, and every tool call executes in the sandbox. Keeping the loop in the control plane keeps model credentials out of the sandbox and avoids an in-sandbox worker entrypoint. A top-level session can spawn child sessions, and future inner sessions will support multiple agent personalities. |
| 2026-10-23 | Goal format | Each goal lives in `.goals/<name>.md`. The agent reads the Markdown body verbatim, while optional YAML front matter holds machine-readable settings for metrics, verification, budgets, and schedules. |
| 2026-10-23 | GitHub integration | Production uses a GitHub App, while local development must not require one. A forge abstraction supports a pure-git remote poller, a GitHub REST client backed by a personal access token or an App, and an in-memory fake for tests. |
| 2026-10-23 | Credentials and egress | Sandbox pods use `gke-labs/service-portals` in per-node NRI mode instead of a sidecar. The orchestrator binds an egress policy through the Service Portal Controller before commands run. The node agent enforces allowlists transparently, terminates TLS, injects per-host credentials, and logs usage so sandboxes hold no real tokens. |
| 2026-10-23 | Filesystem storage | ObjectFS from `gke-labs/in-cluster-storage` backs workspace volumes so a workspace survives sandbox recreation and a session can resume. Control-plane bulk state lives as files under one state directory, backed by an ObjectFS volume in production. |
| 2026-10-23 | Control plane | The single `ao` Go binary provides both the CLI and the `ao serve` Deployment. The web UI uses server-rendered HTML templates with no JavaScript framework. |
| 2026-10-23 | Metric trust | The agent proposes changes, and the harness decides whether to open a pull request. For metric goals, the orchestrator re-measures the candidate in a clean sandbox before opening a pull request. |
| 2026-10-15 | Billing and budgets | The platform holds LLM keys and injects them from the control plane or portal so they never enter a sandbox. The platform meters usage per run and per repository with hard budget caps. |
| 2026-10-15 | Deployment | Developers run on kind locally, and production runs on GKE with agent-sandbox installed. Sandboxes start on `runc` and can adopt gVisor through a `RuntimeClass`. |

## Architecture

```
            GitHub (github.com or any git remote)
              ^  webhooks or ref polling
              |  branch pushes and pull requests
              v
 +------------------------------------------------------------------+
 |  ao serve  (control plane Deployment, namespace ao-system)       |
 |                                                                  |
 |   syncer -> goal discovery -> scheduler -> HeroRun controller    |
 |   state volume (bulk data)                 Session controller    |
 |   web UI & gRPC session API                (LLM loop, tools)     |
 +-----------------|------------------------------------|-----------+
                   | HeroRun, Session,                  | sandboxd gRPC/HTTP
                   | SessionMessage & Sandbox CRs       | (ed25519 signed tokens)
                   v                                    |
          kube-apiserver                                v
 +------------------------------------------------------------------+
 |  Sandbox (namespace ao-sandboxes)                                |
 |  per-node NRI egress interception via Service Portal Controller  |
 |                                                                  |
 |   init container injects sandboxd                                |
 |   worker container runs sandboxd over /workspace (ObjectFS PVC)  |
 +------------------------------------------------------------------+
```

### Component responsibilities

| Component | Responsibility |
|---|---|
| `cmd/ao` | Provides the single binary for the `ao serve` control plane, `ao spiffe-credentials` provisioning, and CLI commands for sessions, repositories, goals, and runs. |
| `api/herorun`, `api/session` | Define the `HeroRun`, `Session`, and `SessionMessage` Kubernetes custom resource APIs and the gRPC session service contract. |
| `pkg/forge` | Abstracts repository refs, shallow tree fetches, branch pushes, and pull requests across GitHub, plain git remotes, and an in-memory fake. |
| `pkg/syncer` | Polls registered repositories, discovers goals under `.goals/`, and writes repository and goal metadata. |
| `pkg/goals` | Parses and validates `.goals/*.md` files and hashes their content to detect changes. |
| `pkg/run` | Schedules runs, reconciles `HeroRun` custom resources, drives workflow phases, and enforces budgets and candidate verification. |
| `pkg/sessioncontroller` | Reconciles `Session` custom resources, drives agent turns and child sessions, delivers `SessionMessage` resources, and watches pull request updates. |
| `pkg/session` | Executes the control-plane agentic loop, dispatches tool calls to `sandboxd`, provisions sandboxes on demand, and persists transcripts. |
| `pkg/sessionapi` | Serves the gRPC session API, serializes active turns per session, and streams turn events to clients. |
| `pkg/llm` | Wraps OpenAI-compatible chat endpoints with tool calling and provides a scripted fake for tests. |
| `pkg/tools`, `pkg/toolsets` | Define the tool boundary, output-size limits, sandbox filesystem and command tools, and control-plane run coordination tools. |
| `pkg/portal` | Binds per-pod egress policies through the Service Portal Controller before commands run in a sandbox. |
| `pkg/service` | Coordinates the lifecycle of long-lived background loops and servers through the `Service` interface and `Manager`. |
| `pkg/state` | Manages the state directory layout, atomic JSON persistence, and append-only event logs. |
| `pkg/web` | Renders the HTML web UI and enforces GitHub OAuth sign-in. |
| `spiffe` | Provisions Secret-backed SPIFFE trust authorities and X.509-SVIDs and builds file-backed TLS 1.3 mutual-TLS configurations with SPIFFE ID verification. |

Inside `ao serve`, every long-lived background loop and server implements
`pkg/service.Service` with a `Run(ctx context.Context) error` method instead
of spawning raw goroutines or adding ad-hoc `Shutdown` or `Stop` methods. A
`pkg/service.Manager` starts all registered services together, cancels sibling
services if one fails, and waits for every service to drain on shutdown.

## Goals

Repositories declare work as Markdown files under `.goals/` on the default
branch. The filename determines the goal name, which appears in branch names,
pull request titles, and the web UI. Keeping goals in the repository versions
them alongside the code they govern.

Front matter distinguishes two kinds of goals:

- **Metric goals** define a benchmark command, direction, and improvement
  threshold. The harness measures the baseline and the candidate in clean
  sandboxes and opens a pull request only when verification succeeds and the
  candidate beats the threshold. The harness writes the before and after
  measurements into the pull request body.
- **Judged goals** omit the metric section. The agent works until it finishes
  or requests a pull request. The harness runs any configured verification
  command, confirms the diff is non-empty, and opens the pull request as a
  proposal for maintainers to evaluate.

The metric protocol avoids a plugin API so any repository can adopt it with a
shell script. The harness runs the metric command from the repository root and
parses the last non-empty stdout line as a bare number, a number with a unit,
or JSON. Any non-zero exit fails measurement. The run retains full command
output in logs so scripts can print diagnostic details freely.

The orchestrator freezes the goal definition at the base commit before a session
starts. By default, if a candidate edits `.goals/` or the metric script, the
harness rejects the candidate so an agent cannot weaken its own target. A
meta-goal can opt in with `allowGoalEdits: true` in its base-commit front matter
to create or improve other `.goals/*.md` files, while edits to its own
`.goals/<name>.md` file remain forbidden.

## Forge and repository watching

The forge layer isolates GitHub-specific behavior behind a narrow boundary so
local development and tests run without a GitHub App. Three backends implement
this boundary:

- **Plain git remote** lists refs and fetches shallow trees over HTTPS without
  API quotas or credentials. It does not open pull requests.
- **GitHub REST** reuses git remote operations for ref discovery and adds pull
  request and push support using a personal access token or a GitHub App
  installation token. It uses conditional requests and respects rate limits.
- **Fake** runs in memory for hermetic unit tests.

Repository watching relies on cheap ref polling with jitter to detect moved
branches without exhausting API quota, paired with periodic full reconciliation.
GitHub App webhooks feed the same consumer as an accelerator rather than
creating a second code path. When the default branch advances, the control plane
re-reads `.goals/` and schedules eligible runs. When an auto-optimizer pull
request closes or merges, the control plane records the outcome and releases
associated resources.

## Sessions and tools

A session runs its LLM conversation loop in the control plane and executes every
tool call inside the run's sandbox over `sandboxd`. Separating reasoning from
execution keeps model credentials out of the sandbox. It also lets the control
plane bound tool output returned to the model while saving full outputs on the
state volume.

The session manager provisions sandboxes on demand and attaches them to a
persistent workspace volume. If a sandbox disappears or fails while a session
works, the run does not fail. The next tool call creates a replacement sandbox
attached to the same workspace, binds its egress policy, and retries cleanly.

Tools split across the sandbox boundary:

- **Sandbox tools** inspect files, edit code, and run shell commands inside the
  worker container.
- **Control-plane tools** coordinate run-level actions such as managing pull
  requests, inspecting context size with `get_context_size`, pausing a session
  with `wait`, ending a session with `finish`, and managing child sessions.

Run-scoped sessions manage pull requests through five control-plane tools:

- **`open_pull_request`** runs inline in the control plane. It verifies the
  candidate, exports committed changes from the sandbox while rejecting
  disallowed edits under `.goals/`, pushes the run branch, opens or reuses the
  pull request, and returns the pull request number and URL without ending the
  session.
- **`list_pull_requests`** lists recent pull requests in the repository as
  compact summaries with state and merged status, optionally filtered by state,
  head branch prefix, and limit.
- **`get_pull_request`** reads pull request metadata, top-level comments,
  inline review comments, reviews, and CI check runs with their line-level
  annotations.
- **`update_pull_request`** verifies follow-up commits, exports them from the
  sandbox, pushes them with a lease onto an open `auto-optimizer/` pull request
  branch, and optionally updates the pull request title or body.
- **`create_pull_request_comment`** posts a top-level comment or replies to an
  inline review thread via `reply_to` on an `auto-optimizer/` pull request.

All GitHub API calls and git pushes for these tools stay in the control plane
through the forge, so sandboxes hold no GitHub credentials.

A top-level session can delegate work to child sessions up to a bounded tree
depth. Child sessions share the parent's sandbox, workspace, deadline, and turn
budget. They coordinate through workspace files and control-plane messages. They
can pause without spending model turns while waiting for messages, child
completion, pull request or CI check-run updates, or scheduled wakeups. On a
control-plane restart, the `Session` controller reconciles every non-terminal
root and child `Session` resource from its durable transcript unless its parent
session is already terminal.

The `Session` controller records each session's latest prompt token count and
cumulative prompt and completion tokens on `Session` status. Sessions can check
their own context usage with `get_context_size` and inspect each session's
latest prompt token count and rotation ceiling with `list_sessions`. For eternal
goals, the orchestrator sends context-size notifications to the root session at
50% and 75% of the configured prompt-token rotation ceiling. When a root session
reaches either the wall-clock rotation interval or the prompt-token ceiling, the
orchestrator requests rotation and cancels the session after a grace period.

The control plane also exposes a gRPC session API for CLI and programmatic
clients. It runs one active turn per session at a time and creates sandboxes
lazily on the first tool call. The server requires TLS 1.3 mutual TLS with
SPIFFE X.509-SVIDs and verifies peer SPIFFE IDs against the configured trust
domain or allowlist. Without SPIFFE credentials, `ao serve` fails closed unless
an operator passes `--insecure-no-auth` for local development.

In the future, inner sessions will support pluggable agent personalities. Native
personalities will reuse the control-plane loop with different models, prompts,
and toolsets. CLI personalities will run external agent CLIs inside the sandbox
behind the portal so auto-optimizer can compare agents under the same goal and
budget.

## Sandboxes

Sandboxes isolate untrusted repository code and agent commands in unprivileged
Kubernetes pods. Each pod runs as a non-root user with dropped Linux
capabilities, no mounted service account token, and optional gVisor isolation.

An init container injects `sandboxd` into a tool-rich worker container so
commands execute directly inside the worker's root filesystem without a custom
in-sandbox server or `pods/exec`. The control plane connects directly to
`sandboxd` in-cluster because `sandbox-router` does not proxy gRPC. Each
sandbox receives a fixed expiration time at creation and deletes itself on
expiry as a safety net if the control plane dies. Finite runs set that
expiration to the run deadline plus a grace period, while eternal runs use a
bounded sandbox lifetime plus the same grace period.

When an operator configures persistent workspaces, the orchestrator provisions
a per-goal `ReadWriteOncePod` volume backed by the configured storage class,
using ObjectFS in production. The volume intentionally carries no `HeroRun`
owner reference. Workspace state outside `/workspace/repo` therefore survives
both sandbox recreation and subsequent runs of the same goal.

Sandbox pods opt into `service-portals` per-node NRI interception rather than
running a sidecar. The node agent denies all egress by default until the
orchestrator binds an allowlist policy through the Service Portal Controller
after the sandbox becomes ready. The portal injects scoped credentials for git
pushes and external API calls outside the pod, so agent processes never see
tokens or need custom base URLs.

## Runs and workflows

A `controller-runtime` reconciler executes each run as a resumable workflow. We
chose `controller-runtime` for its workqueue de-duplication, backoff, typed
watches, and bounded worker concurrency.

A run progresses through `Pending`, `Preparing`, `Working`, `Selecting`, and
`OpeningPR` before reaching a terminal outcome of `Succeeded`, `NoImprovement`,
`VerifyFailed`, or `Failed`. During `Working`, a session calls
`open_pull_request` inline to verify the candidate, reject empty diffs or
disallowed edits under `.goals/`, export commits from the sandbox, push the
deterministic branch `auto-optimizer/<goal>/<run-id>` with a lease, and open or
reuse the pull request while keeping the session alive. Because this branch name
is deterministic, retrying pull request creation reuses any existing open pull
request instead of creating duplicates.

After opening a pull request, the session can call `wait` on that pull request,
read review feedback and check runs with `get_pull_request`, commit fixes in the
sandbox, push updates with `update_pull_request`, and reply with
`create_pull_request_comment`. The control plane executes all GitHub API calls
and git pushes through the forge, keeping credentials out of sandboxes. Once the
pull request merges or closes or the session finishes, the reconciler records
`Succeeded` when the run published a pull request and deletes the sandbox.
`Selecting` and `OpeningPR` handle runs whose sessions exit before inline pull
request publication completes.

`HeroRun`, `Session`, and `SessionMessage` custom resources in `kube-apiserver`
hold the authoritative workflow and session state for every run. Representing
runs and sessions as Kubernetes resources gives auto-optimizer standard owner
references for cascading cleanup of session trees, messages, and sandboxes,
native cluster inspection through `kubectl`, and optimistic concurrency.

See [Workflows architecture](architecture/workflows.md) for the paired `HeroRun`
and `Session` controller model, crash-recovery idempotency, retention rules,
and storage scaling options.

## State and storage boundaries

auto-optimizer splits state across two stores based on access pattern and size:

- **`kube-apiserver`** stores `HeroRun`, `Session`, and `SessionMessage` custom
  resources as the single source of truth for workflow and session state. The
  controllers, CLI, and web UI read and watch these resources directly through
  the Kubernetes client.
- **The state volume** uses ObjectFS in production and a local directory in
  development. It stores bulk data and history, including repository and goal
  metadata, session transcripts, unabridged tool outputs, append-only event
  logs, optional human-readable run exports, and rebuildable caches.

Keeping transcripts, tool outputs, and streaming event logs on the state volume
prevents runs from hitting etcd's 1.5 MB object limit and avoids etcd write
churn during active turns.

Every file on the state volume follows a single-writer rule so concurrent
components do not race on partial updates. JSON records use atomic writes, and
logs append one JSON object per line. The control plane can rebuild caches from
scratch if an operator deletes them.

## Security model

- **No credentials in sandboxes.** Sandboxes hold no GitHub tokens, model keys,
  or cluster credentials. Outbound requests pass through the portal, which
  enforces per-pod host allowlists and injects credentials scoped to one
  repository and the platform's LLM projects.
- **Network isolation.** Sandboxes cannot reach the control plane, other
  sandboxes, cluster metadata servers, or unlisted external hosts. Per-node NRI
  interception enforces deny-by-default egress. We omit per-sandbox ingress
  `NetworkPolicy` resources because they do not scale with sandbox churn.
- **Asymmetric sandbox authentication.** The control plane signs a short-lived
  per-call token for every `sandboxd` request using an ed25519 private key kept
  only in control-plane memory and on its persistent state volume. Each sandbox
  receives only the public key and an audience naming that specific sandbox, so
  the control plane creates no Kubernetes Secrets and holds no Secret RBAC. A
  captured token works only for that single sandbox during its short validity
  window. It cannot reach other sandboxes, mint new tokens, or access the
  Kubernetes API. We plan to add TLS encryption between the control plane and
  `sandboxd`.
- **Prompt injection containment.** Malicious repository code can waste a run's
  budget or propose a bad pull request, but it cannot exfiltrate tokens, alter
  `.goals/` to cheat verification, or touch other repositories. The
  orchestrator enforces budgets and verification gates outside the model prompt.
- **Control-plane surfaces.** The web UI authenticates users through GitHub
  OAuth with signed `Secure` cookies and a login allowlist, storing no GitHub
  tokens. The gRPC session API enforces TLS 1.3 mutual TLS with SPIFFE
  X.509-SVIDs and verifies peer SPIFFE IDs against the configured trust domain
  or allowlist. A separate least-privilege `ao-spiffe-credentials` Job
  provisions the trust authority and server SVID so the `ao` control plane holds
  no Secret RBAC. Both surfaces fail closed unless an operator passes
  `--insecure-no-auth` for local development. Webhook handlers hold no
  credentials and only enqueue events.

## Metering and budgets

The control plane records token usage from model API responses for native
sessions. For inner CLI agents inside sandboxes, the portal parses model traffic
and logs usage by pod identity so the control plane can attribute cost to the
run. Each run tracks its own cost, and repositories roll costs up monthly. The
scheduler and session manager enforce hard caps rather than trusting prompts.

## Web UI

The web UI uses server-rendered HTML templates with no JavaScript framework.
Server rendering keeps the binary self-contained and avoids a frontend build
pipeline. Live run and session pages refresh in place by polling the current
page URL with lightweight vanilla JavaScript and patching the `<main>` element
without reloading the document. The UI reads run and session state from
`HeroRun` and `Session` resources through the Kubernetes client and reads
transcripts and event logs from the state volume.

## Upstream dependencies

auto-optimizer builds on three sibling projects and fixes gaps upstream instead
of carrying local workarounds:

- **`kubernetes-sigs/agent-sandbox`** supplies the `Sandbox` CRD, controller,
  and `sandboxd` runtime daemon.
- **`gke-labs/service-portals`** provides per-node NRI egress enforcement,
  credential injection, and usage logging.
- **`gke-labs/in-cluster-storage`** provides ObjectFS volumes for persistent
  workspaces and control-plane bulk state.

## Further reading

- [Workflows architecture](architecture/workflows.md) for the paired `HeroRun`
  and `Session` controller model, crash recovery, and retention.
- [Running a first goal](running.md) for deploying and operating auto-optimizer
  against a real repository.
- [Development guide](development.md) for local kind setup, upstream version
  pins, and end-to-end tests.
- [Agent sessions](sessions.md) for running and inspecting sessions locally.
