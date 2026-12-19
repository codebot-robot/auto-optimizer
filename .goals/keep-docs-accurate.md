---
eternal: true
---
# Keep repository documentation accurate

Documentation files across the repository, including `README.md`, `AGENTS.md`,
`llms.txt`, and Markdown files under `docs/`, match the current codebase,
scripts, Kubernetes manifests, CI workflows, and `docs/design.md`.

Factual details such as CLI flags, environment variables, default values, file
paths, component tables, pinned upstream versions, and operational behavior
reflect the real implementation. Prose follows the writing rules in `AGENTS.md`
with active voice, full sentences, one idea per sentence, and established
project terminology.

Each update fixes a concrete inaccuracy, contradiction, or stale statement
verified against repository files. Updates preserve `docs/design.md` as the
architectural source of truth and keep intentional roadmap descriptions intact.
Changes never fabricate features or rewrite accurate prose for style churn
alone. Relative links and `#anchor` fragments stay valid without external
network requests.

Each pull request stays small and focused, such as one documentation file or one
related discrepancy at a time, and changes at most about 150 lines. Pull
requests leave `.goals/`, test fixtures under `testdata/`, generated files, and
non-documentation source files untouched.
