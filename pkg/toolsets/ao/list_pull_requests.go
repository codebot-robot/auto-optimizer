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
	"time"

	"github.com/gke-labs/auto-optimizer/pkg/forge"
	"github.com/gke-labs/auto-optimizer/pkg/llm"
	"github.com/gke-labs/auto-optimizer/pkg/tools"
)

const (
	defaultListPullRequestsLimit = 20
	maxListPullRequestsLimit     = 100
)

var _ tools.Tool = &ListPullRequestsTool{}

// PullRequestSummary describes a pull request without its body.
type PullRequestSummary struct {
	Number    int       `json:"number"`
	Title     string    `json:"title"`
	State     string    `json:"state"`
	Merged    bool      `json:"merged"`
	Head      string    `json:"head"`
	URL       string    `json:"url"`
	UpdatedAt time.Time `json:"updatedAt,omitempty"`
}

// ListPullRequestsFunc lists pull requests in the session's repository,
// optionally filtered by head branch prefix.
type ListPullRequestsFunc func(ctx context.Context, headPrefix string) ([]forge.PullRequest, error)

// ListPullRequestsTool lists recent pull requests in the session's repository through the control plane.
type ListPullRequestsTool struct {
	lister ListPullRequestsFunc

	State      string `json:"state"`
	HeadPrefix string `json:"head_prefix"`
	Limit      *int   `json:"limit,omitempty"`
}

// NewListPullRequestsTool returns a new ListPullRequestsTool instance.
func NewListPullRequestsTool(lister ListPullRequestsFunc) *ListPullRequestsTool {
	return &ListPullRequestsTool{lister: lister}
}

// Schema implements tools.Tool.
func (t *ListPullRequestsTool) Schema() llm.Tool {
	return llm.Tool{
		Type: "function",
		Function: llm.ToolFunction{
			Name: "list_pull_requests",
			Description: "List recent pull requests in the session's repository. " +
				"Returns compact summaries without bodies so you can follow up with get_pull_request.",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"state": map[string]any{
						"type":        "string",
						"enum":        []string{"open", "closed", "all"},
						"description": `Filter pull requests by state. Defaults to "all".`,
					},
					"head_prefix": map[string]any{
						"type":        "string",
						"description": "Filter pull requests to those whose head branch starts with this prefix.",
					},
					"limit": map[string]any{
						"type":        "integer",
						"description": "Maximum number of pull requests to return. Defaults to 20 and caps at 100.",
					},
				},
			},
		},
	}
}

// Run implements tools.Tool.
func (t *ListPullRequestsTool) Run(ctx context.Context, _ tools.Sandbox) (llm.Message, error) {
	stateFilter, headPrefix, limitPtr := strings.ToLower(strings.TrimSpace(t.State)), t.HeadPrefix, t.Limit
	t.State, t.HeadPrefix, t.Limit = "", "", nil

	if t.lister == nil {
		return llm.Message{}, errors.New("cannot call list_pull_requests: session belongs to no run")
	}
	if stateFilter == "" {
		stateFilter = "all"
	}
	if stateFilter != "open" && stateFilter != "closed" && stateFilter != "all" {
		return llm.Message{}, fmt.Errorf("invalid state %q: must be open, closed, or all", stateFilter)
	}
	limit := defaultListPullRequestsLimit
	if limitPtr != nil {
		if *limitPtr <= 0 {
			return llm.Message{}, fmt.Errorf("invalid limit %d: must be positive", *limitPtr)
		}
		limit = min(*limitPtr, maxListPullRequestsLimit)
	}

	prs, err := t.lister(ctx, headPrefix)
	if err != nil {
		return llm.Message{}, err
	}
	summaries := make([]PullRequestSummary, 0, min(len(prs), limit))
	for _, pr := range prs {
		if headPrefix != "" && !strings.HasPrefix(pr.Head, headPrefix) {
			continue
		}
		if !matchesPullRequestState(pr, stateFilter) {
			continue
		}
		summaries = append(summaries, PullRequestSummary{
			Number:    pr.Number,
			Title:     pr.Title,
			State:     pr.State,
			Merged:    pr.Merged,
			Head:      pr.Head,
			URL:       pr.URL,
			UpdatedAt: pr.UpdatedAt,
		})
		if len(summaries) >= limit {
			break
		}
	}
	data, err := json.MarshalIndent(summaries, "", "  ")
	if err != nil {
		return llm.Message{}, fmt.Errorf("marshalling pull requests: %w", err)
	}
	content := string(data)
	return llm.Message{Role: "tool", Content: &content}, nil
}

func matchesPullRequestState(pr forge.PullRequest, stateFilter string) bool {
	if stateFilter == "all" {
		return true
	}
	prState := strings.ToLower(strings.TrimSpace(pr.State))
	if stateFilter == "open" {
		return prState == "open" && !pr.Merged
	}
	return prState == "closed" || prState == "merged" || pr.Merged
}
