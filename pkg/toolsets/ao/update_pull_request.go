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

package ao

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/gke-labs/auto-optimizer/pkg/llm"
	"github.com/gke-labs/auto-optimizer/pkg/tools"
)

var _ tools.Tool = &UpdatePullRequestTool{}

// UpdatePullRequestRequest holds the parameters for an update_pull_request call.
type UpdatePullRequestRequest struct {
	Number int
	Title  *string
	Body   *string
}

// UpdatePullRequestResult holds the updated pull request metadata returned by the control plane.
type UpdatePullRequestResult struct {
	Number  int
	URL     string
	Branch  string
	HeadSHA string
}

// UpdatePullRequestFunc pushes commits from sandbox onto an existing pull request
// branch and optionally updates its title or body.
type UpdatePullRequestFunc func(ctx context.Context, sandbox tools.Sandbox, req UpdatePullRequestRequest) (*UpdatePullRequestResult, error)

// UpdatePullRequestTool pushes follow-up or rebased commits onto an existing
// open auto-optimizer pull request branch while keeping the session alive.
type UpdatePullRequestTool struct {
	update UpdatePullRequestFunc

	Number int     `json:"number"`
	Title  *string `json:"title,omitempty"`
	Body   *string `json:"body,omitempty"`
}

// NewUpdatePullRequestTool returns a new UpdatePullRequestTool instance.
func NewUpdatePullRequestTool(update UpdatePullRequestFunc) *UpdatePullRequestTool {
	return &UpdatePullRequestTool{update: update}
}

// UnmarshalJSON decodes tool arguments into a zero-initialized struct so
// omitted optional fields from prior calls are cleared while preserving fields
// across dead-sandbox retries of Run.
func (t *UpdatePullRequestTool) UnmarshalJSON(data []byte) error {
	type args struct {
		Number int     `json:"number"`
		Title  *string `json:"title,omitempty"`
		Body   *string `json:"body,omitempty"`
	}
	var a args
	if err := json.Unmarshal(data, &a); err != nil {
		return err
	}
	t.Number = a.Number
	t.Title = a.Title
	t.Body = a.Body
	return nil
}

// Schema implements tools.Tool.
func (t *UpdatePullRequestTool) Schema() llm.Tool {
	return llm.Tool{
		Type: "function",
		Function: llm.ToolFunction{
			Name: "update_pull_request",
			Description: "Push follow-up or rebased commits from /workspace/repo onto an existing open " +
				"auto-optimizer/ pull request branch and optionally update its title or body, while keeping " +
				"the session alive. Commit all changes with git before calling update_pull_request; only " +
				"committed changes are pushed, nothing uncommitted is included.",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"number": map[string]any{
						"type":        "integer",
						"description": "Pull request number in the session's repository.",
					},
					"title": map[string]any{
						"type":        "string",
						"description": "Optional new pull request title.",
					},
					"body": map[string]any{
						"type":        "string",
						"description": "Optional new pull request body.",
					},
				},
				"required": []string{"number"},
			},
		},
	}
}

// Run implements tools.Tool.
func (t *UpdatePullRequestTool) Run(ctx context.Context, sandbox tools.Sandbox) (llm.Message, error) {
	req := UpdatePullRequestRequest{
		Number: t.Number,
		Title:  t.Title,
		Body:   t.Body,
	}

	if t.update == nil {
		return llm.Message{}, errors.New("cannot call update_pull_request: session belongs to no run")
	}
	if req.Number <= 0 {
		return llm.Message{}, fmt.Errorf("invalid pull request number %d: must be positive", req.Number)
	}
	if req.Title != nil && strings.TrimSpace(*req.Title) == "" {
		return llm.Message{}, errors.New("title must not be empty")
	}
	if err := checkCleanWorkingTree(ctx, sandbox, "update_pull_request"); err != nil {
		return llm.Message{}, err
	}

	res, err := t.update(ctx, sandbox, req)
	if err != nil {
		return llm.Message{}, err
	}
	if res == nil {
		return llm.Message{}, fmt.Errorf("pull request #%d update returned no result", req.Number)
	}

	num := res.Number
	if num <= 0 {
		num = req.Number
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Updated pull request #%d", num)
	if res.URL != "" {
		fmt.Fprintf(&b, " (%s)", res.URL)
	}
	if res.Branch != "" {
		fmt.Fprintf(&b, " on branch %s", res.Branch)
	}
	if res.HeadSHA != "" {
		fmt.Fprintf(&b, " to %s", res.HeadSHA)
	}
	fmt.Fprintf(&b, ". Call wait with pull_requests: [%d] to wait for further review feedback.", num)
	content := b.String()
	return llm.Message{Role: "tool", Content: &content}, nil
}
