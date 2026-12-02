// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package run

import (
	"context"
	"errors"
	"fmt"
	"path"
	"strings"

	"github.com/gke-labs/auto-optimizer/pkg/tools"
)

const workspaceDir = "/workspace"

type workspaceSeedFile struct {
	name    string
	content string
}

var workspaceSeedFiles = []workspaceSeedFile{
	{name: "AGENTS.md", content: workspaceAgentsMD},
	{name: "SOUL.md", content: workspaceSoulMD},
	{name: "MEMORY.md", content: workspaceMemoryMD},
	{name: "PLAN.md", content: workspacePlanMD},
}

const workspaceAgentsMD = `# Workspace Instructions

Read these files at the start of every session before taking action:

1. /workspace/SOUL.md for the operating rhythm and conventions.
2. /workspace/MEMORY.md for durable lessons, maintainer preferences, and past attempts.
3. /workspace/PLAN.md for active work, open pull requests, and next steps.

These files live in /workspace/ outside /workspace/repo, so edits never dirty git or appear in pull requests.
`

const workspaceSoulMD = `# Operating Rhythm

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
`

const workspaceMemoryMD = `# Memory

## Lessons Learned

## Maintainer Preferences

## Already Tried
`

const workspacePlanMD = `# Plan

## Active Work

## Open Pull Requests

## Next Steps
`

const seedWorkspaceScript = `set -eu
mkdir -p -- "$1"
shift
while [ "$#" -ge 2 ]; do
	if [ ! -e "$1" ]; then
		printf '%s' "$2" > "$1"
	fi
	shift 2
done`

// seedWorkspace writes default instruction and memory files into /workspace
// when they do not already exist, leaving existing files untouched.
func seedWorkspace(ctx context.Context, sb tools.Sandbox) error {
	return seedWorkspaceDir(ctx, sb, workspaceDir)
}

func seedWorkspaceDir(ctx context.Context, sb tools.Sandbox, dir string) error {
	if sb == nil {
		return errors.New("sandbox is nil")
	}

	cmd := make([]string, 0, 5+2*len(workspaceSeedFiles))
	cmd = append(cmd, "sh", "-c", seedWorkspaceScript, "--", dir)
	for _, f := range workspaceSeedFiles {
		cmd = append(cmd, path.Join(dir, f.name), f.content)
	}

	res, err := sb.ExecCommand(ctx, tools.ExecCommandOptions{Command: cmd})
	if err != nil {
		return fmt.Errorf("seeding workspace files: %w", err)
	}
	if res == nil {
		return errors.New("seeding workspace files: command returned nil result")
	}
	if res.ExitCode != 0 {
		if stderr := strings.TrimSpace(res.Stderr); stderr != "" {
			return fmt.Errorf("seeding workspace files failed with exit code %d: %s", res.ExitCode, stderr)
		}
		return fmt.Errorf("seeding workspace files failed with exit code %d", res.ExitCode)
	}
	return nil
}
