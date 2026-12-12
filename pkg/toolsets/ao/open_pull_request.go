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

// Package ao provides control-plane tools for auto-optimizer sessions.
package ao

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/gke-labs/auto-optimizer/pkg/llm"
	"github.com/gke-labs/auto-optimizer/pkg/session"
	"github.com/gke-labs/auto-optimizer/pkg/tools"
)

var _ tools.Tool = &OpenPullRequestTool{}

// OpenPullRequestExpectation holds the expected repository URL and branch for a run.
type OpenPullRequestExpectation struct {
	Repository string
	Branch     string
}

// OpenPullRequestTool is a run-scoped tool that records the model's request
// to open a pull request and ends the session so the control plane can take over.
type OpenPullRequestTool struct {
	expected OpenPullRequestExpectation

	Repository string `json:"repository,omitempty"`
	Branch     string `json:"branch,omitempty"`
	Title      string `json:"title"`
	Body       string `json:"body"`
}

// NewOpenPullRequestTool returns a new OpenPullRequestTool instance.
func NewOpenPullRequestTool(expected OpenPullRequestExpectation) *OpenPullRequestTool {
	return &OpenPullRequestTool{
		expected: expected,
	}
}

// Schema implements tools.Tool.
func (t *OpenPullRequestTool) Schema() llm.Tool {
	return llm.Tool{
		Type: "function",
		Function: llm.ToolFunction{
			Name: "open_pull_request",
			Description: "Call this tool to request opening a pull request. " +
				"You must commit your changes with git before calling this tool: " +
				"the control plane pushes the commits that exist on the branch and " +
				"opens the pull request from them; nothing uncommitted is included. " +
				"The session ends after this call.",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"repository": map[string]any{
						"type":        "string",
						"description": "Repository URL for this run as given in the repository facts. Optional; defaults to the expected repository, but a wrong value is refused.",
					},
					"branch": map[string]any{
						"type":        "string",
						"description": "Branch name for this run as given in the repository facts. Optional; defaults to the expected branch, but a wrong value is refused.",
					},
					"title": map[string]any{
						"type":        "string",
						"description": "Title of the pull request.",
					},
					"body": map[string]any{
						"type":        "string",
						"description": "Description of the pull request.",
					},
				},
				"required": []string{"title", "body"},
			},
		},
	}
}

// Run implements tools.Tool. It defaults omitted repository and branch values
// to the expected values, verifies any provided values match the expected values,
// rejects an empty title with a tool error, verifies the working tree is clean via
// git status in the sandbox, and returns session.ErrPullRequestRequested to signal
// the control plane to take over.
func (t *OpenPullRequestTool) Run(ctx context.Context, sandbox tools.Sandbox) (llm.Message, error) {
	if t.Repository == "" {
		t.Repository = t.expected.Repository
	} else if !repoMatches(t.Repository, t.expected.Repository) {
		return llm.Message{}, fmt.Errorf("unexpected repository %q, expected %q", t.Repository, t.expected.Repository)
	}
	if t.Branch == "" {
		t.Branch = t.expected.Branch
	} else if t.Branch != t.expected.Branch {
		return llm.Message{}, fmt.Errorf("unexpected branch %q, expected %q", t.Branch, t.expected.Branch)
	}
	if strings.TrimSpace(t.Title) == "" {
		return llm.Message{}, errors.New("title is required")
	}

	if err := checkCleanWorkingTree(ctx, sandbox, "open_pull_request"); err != nil {
		return llm.Message{}, err
	}

	content := "Pull request recorded. The control plane will review and push your changes."
	return llm.Message{
		Role:    "tool",
		Content: &content,
	}, session.ErrPullRequestRequested
}

func checkCleanWorkingTree(ctx context.Context, sandbox tools.Sandbox, toolName string) error {
	if sandbox == nil {
		return errors.New("sandbox is required")
	}

	git := session.NewGit(sandbox, "/workspace/repo")
	entries, err := git.Status(ctx)
	if err != nil {
		return fmt.Errorf("git status: %w", err)
	}

	if len(entries) > 0 {
		var paths []string
		for _, e := range entries {
			paths = append(paths, e.Path)
			if len(paths) == 5 {
				break
			}
		}
		msg := fmt.Sprintf("the working tree has uncommitted changes; commit them with git, then call %s again", toolName)
		if len(paths) > 0 {
			msg += ": " + strings.Join(paths, ", ")
		}
		return errors.New(msg)
	}
	return nil
}

func repoMatches(got, expected string) bool {
	return normalizeRepo(got) == normalizeRepo(expected)
}

func normalizeRepo(repo string) string {
	repo = strings.TrimSpace(repo)
	for {
		trimmed := strings.TrimSuffix(repo, "/")
		trimmed = strings.TrimSuffix(trimmed, ".git")
		if trimmed == repo {
			break
		}
		repo = trimmed
	}
	return repo
}
