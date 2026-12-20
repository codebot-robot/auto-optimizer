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

package github

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/gke-labs/auto-optimizer/pkg/forge"
	"github.com/gke-labs/auto-optimizer/pkg/httpclient"
	"github.com/gke-labs/auto-optimizer/pkg/scoped"
)

var _ forge.PullRequestCommenter = (*Forge)(nil)

// CreatePullRequestComment posts body on pull request number in repoURL. It
// posts a top-level comment when replyTo is 0 and replies to the inline review
// comment with ID replyTo when replyTo is positive. CreatePullRequestComment
// returns an error when number is non-positive, body is blank, or replyTo is
// negative.
func (f *Forge) CreatePullRequestComment(ctx context.Context, repoURL string, number int, body string, replyTo int64) (*forge.PullRequestComment, error) {
	if number <= 0 {
		return nil, fmt.Errorf("invalid pull request number %d", number)
	}
	if strings.TrimSpace(body) == "" {
		return nil, errors.New("comment body must not be empty")
	}
	if replyTo < 0 {
		return nil, fmt.Errorf("invalid reply-to comment ID %d", replyTo)
	}

	owner, name, err := parseRepo(repoURL)
	if err != nil {
		return nil, err
	}

	base := f.baseURL + repoPath(owner, name)
	endpoint := fmt.Sprintf("%s/issues/%d/comments", base, number)
	if replyTo > 0 {
		endpoint = fmt.Sprintf("%s/pulls/%d/comments/%d/replies", base, number, replyTo)
	}

	reqData, err := json.Marshal(struct {
		Body string `json:"body"`
	}{Body: body})
	if err != nil {
		return nil, fmt.Errorf("marshaling pull request comment payload: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(reqData))
	if err != nil {
		return nil, fmt.Errorf("creating pull request comment request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if err := f.setAPIHeaders(ctx, req, repoURL); err != nil {
		return nil, err
	}

	resp, err := f.apiClient().Do(req)
	if err != nil {
		return nil, fmt.Errorf("creating pull request comment on github: %w", err)
	}
	defer func() {
		if closeErr := resp.Body.Close(); closeErr != nil {
			scoped.Log(ctx).V(2).Info("failed to close response body", "error", closeErr)
		}
	}()

	f.updateRateLimit(ctx, resp)

	respBody, err := httpclient.ReadBody(resp.Body, 0)
	if err != nil {
		return nil, fmt.Errorf("reading response body: %w", err)
	}

	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
		return nil, &httpStatusError{
			method:     http.MethodPost,
			path:       req.URL.Path,
			statusCode: resp.StatusCode,
			body:       string(respBody),
		}
	}

	var ghComment githubIssueComment
	if err := json.Unmarshal(respBody, &ghComment); err != nil {
		return nil, fmt.Errorf("parsing pull request comment response JSON: %w", err)
	}

	return &forge.PullRequestComment{
		ID:        ghComment.ID,
		Author:    ghComment.User.Login,
		Body:      ghComment.Body,
		CreatedAt: ghComment.CreatedAt,
		UpdatedAt: ghComment.UpdatedAt,
	}, nil
}
