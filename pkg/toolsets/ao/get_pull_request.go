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

	"github.com/gke-labs/auto-optimizer/pkg/forge"
	"github.com/gke-labs/auto-optimizer/pkg/llm"
	"github.com/gke-labs/auto-optimizer/pkg/tools"
)

var _ tools.Tool = &GetPullRequestTool{}

// GetPullRequestFunc fetches pull request details for a number in the session's repository.
type GetPullRequestFunc func(ctx context.Context, number int) (*forge.PullRequestDetails, error)

// GetPullRequestTool reads pull request metadata, comments, reviews, and check runs in the control plane.
type GetPullRequestTool struct {
	getter GetPullRequestFunc

	Number int `json:"number"`
}

// NewGetPullRequestTool returns a new GetPullRequestTool instance.
func NewGetPullRequestTool(getter GetPullRequestFunc) *GetPullRequestTool {
	return &GetPullRequestTool{getter: getter}
}

// Schema implements tools.Tool.
func (t *GetPullRequestTool) Schema() llm.Tool {
	return llm.Tool{
		Type: "function",
		Function: llm.ToolFunction{
			Name: "get_pull_request",
			Description: "Inspect a pull request in the session's repository, including metadata, " +
				"top-level comments, inline review comments with comment IDs, reviews, and CI check runs.",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"number": map[string]any{
						"type":        "integer",
						"description": "Pull request number in the session's repository.",
					},
				},
				"required": []string{"number"},
			},
		},
	}
}

// Run implements tools.Tool.
func (t *GetPullRequestTool) Run(ctx context.Context, _ tools.Sandbox) (llm.Message, error) {
	number := t.Number
	t.Number = 0

	if t.getter == nil {
		return llm.Message{}, errors.New("cannot call get_pull_request: session belongs to no run")
	}
	if number <= 0 {
		return llm.Message{}, fmt.Errorf("invalid pull request number %d: must be positive", number)
	}
	details, err := t.getter(ctx, number)
	if err != nil {
		return llm.Message{}, err
	}
	if details == nil {
		return llm.Message{}, fmt.Errorf("pull request %d returned no details", number)
	}
	data, err := json.MarshalIndent(details, "", "  ")
	if err != nil {
		return llm.Message{}, fmt.Errorf("marshalling pull request %d: %w", number, err)
	}
	content := string(data)
	return llm.Message{Role: "tool", Content: &content}, nil
}
