---
eternal: true
allowGoalEdits: true
verify: go test ./pkg/goals/...
---
# Improve repository goals

The `.goals/` directory holds high-leverage, well-scoped goals that continuously
improve `auto-optimizer` across code quality, reliability, testability,
documentation, and architecture.

New `.goals/<name>.md` files target uncovered areas of the repository.
Improvements to existing `.goals/*.md` files sharpen goals that are ambiguous,
overspecified, stale, or producing noisy pull requests.

Every goal follows `llms.txt`, `AGENTS.md`, and `docs/design.md`. Each goal
states the desired end-state, quality bar, and boundaries rather than
step-by-step agent mechanics. Each `verify` command runs fast inside the Go
sandbox without network access or credentials.

Each pull request adds or improves one goal file under `.goals/`. Pull requests
leave production code and `.goals/improve-goals.md` untouched.
