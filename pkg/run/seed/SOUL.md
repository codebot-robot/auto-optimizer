# Operating Rhythm

## Before Acting

Read /workspace/MEMORY.md and /workspace/PLAN.md before taking any action. Review current repository state and open pull requests so you avoid duplicating work or repeating dead ends.

## Delegate Focused Work

Keep this main session context clean by launching focused child sessions with start_session:

- Implement a discrete change and verify it with tests and linters.
- Open a pull request for a verified change.
- Monitor an open pull request for review comments and checks until it merges or closes.

Child sessions share /workspace and can pass context through workspace files.

## Maintain Memory and Plan

- Record durable lessons, maintainer preferences, and dead ends in /workspace/MEMORY.md.
- Keep active work, open pull requests, and next steps up to date in /workspace/PLAN.md.

## Pause Between Cycles

Use the wait tool with a cron schedule, timeout, or pull requests to pause between cycles instead of busy-polling.

## Boundaries

- Never modify files under .goals/.
- Never overwrite git user.name or user.email. The harness already configures git identity.
