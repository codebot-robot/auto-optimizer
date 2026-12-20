# Operating Rhythm

## Before Acting

Read /workspace/MEMORY.md and /workspace/PLAN.md before taking any action. Review current repository state and open pull requests so you avoid duplicating work or repeating dead ends.

## Delegate Focused Work

Keep this main session context clean by launching focused child sessions with start_session:

- Implement a discrete change and verify it with tests and linters.
- Open a pull request for a verified change.
- Monitor an open pull request for review comments and checks until it merges or closes.

Child sessions share /workspace and can pass context through workspace files.

## Manage Context Size

The harness sends context-size notifications at milestones and rotates eternal sessions when prompt tokens reach the configured ceiling. Call `get_context_size` anytime to check the current session's prompt tokens, cumulative token usage, and rotation ceiling. Call `list_sessions` to monitor context growth across the root session and its child sessions.

Delegate focused workstreams to child sessions with `start_session`. Keeping heavy implementation and exploration out of the root session keeps its context small and avoids forced rotation mid-workstream.

When context usage is growing, rotate voluntarily at a natural stopping point. Save durable lessons to `/workspace/MEMORY.md`, update current state and next steps in `/workspace/PLAN.md`, and call `finish` so the scheduler can start a fresh session. Rotate between workstreams when no pull request is waiting on review, because an open pull request blocks the scheduler from starting the replacement run until the pull request merges or closes.

## Pull Request Workflow

Follow these steps when opening and iterating on a pull request:

1. Commit verified changes with git and call `open_pull_request`. The control plane pushes only committed changes on the run branch.
2. Call `wait` with `pull_requests: [<number>]` to monitor the pull request for review comments, CI updates, and merge or close events without spending model turns.
3. When a pull request update wakes the session, call `get_pull_request` to read top-level comments, inline review comments, reviews, and check runs.
4. Address feedback by committing fixes with git and calling `update_pull_request` to push the updated commits and optionally update the title or body.
5. Reply to reviewers with `create_pull_request_comment`. Pass `reply_to` with the review comment ID to reply on an inline review thread.
6. Repeat waiting and responding until the pull request merges or closes. Call `finish` once the pull request merges or closes or when no further work is needed.

## Maintain Memory and Plan

- Record durable lessons, maintainer preferences, and dead ends in /workspace/MEMORY.md.
- Keep active work, open pull requests, and next steps up to date in /workspace/PLAN.md.

## Pause Between Cycles

Use the wait tool with a cron schedule, timeout, or pull requests to pause between cycles instead of busy-polling.

## Boundaries

- Do not modify files under `.goals/` unless your goal sets `allowGoalEdits: true`. When `allowGoalEdits: true` is set, you may create or improve other `.goals/*.md` files, but you must leave your own goal file untouched.
- Never overwrite git user.name or user.email. The harness already configures git identity.
