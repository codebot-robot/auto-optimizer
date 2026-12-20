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

	"github.com/gke-labs/auto-optimizer/pkg/forge"
	"github.com/gke-labs/auto-optimizer/pkg/httpclient"
	"github.com/gke-labs/auto-optimizer/pkg/scoped"
)

var _ forge.PullRequestUpdater = (*Forge)(nil)

// UpdatePullRequest updates the title and body of pull request number in
// repoURL. It omits nil fields from the PATCH request so those fields remain
// unchanged on GitHub. UpdatePullRequest returns an error when number is
// non-positive or when both title and body are nil.
func (f *Forge) UpdatePullRequest(ctx context.Context, repoURL string, number int, title, body *string) (*forge.PullRequest, error) {
	if number <= 0 {
		return nil, fmt.Errorf("invalid pull request number %d", number)
	}
	if title == nil && body == nil {
		return nil, errors.New("at least one of title or body must be set")
	}

	owner, name, err := parseRepo(repoURL)
	if err != nil {
		return nil, err
	}

	reqData, err := json.Marshal(struct {
		Title *string `json:"title,omitempty"`
		Body  *string `json:"body,omitempty"`
	}{
		Title: title,
		Body:  body,
	})
	if err != nil {
		return nil, fmt.Errorf("marshaling pull request update payload: %w", err)
	}

	endpoint := fmt.Sprintf("%s%s/pulls/%d", f.baseURL, repoPath(owner, name), number)
	req, err := http.NewRequestWithContext(ctx, http.MethodPatch, endpoint, bytes.NewReader(reqData))
	if err != nil {
		return nil, fmt.Errorf("creating pull request update request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if err := f.setAPIHeaders(ctx, req, repoURL); err != nil {
		return nil, err
	}

	resp, err := f.apiClient().Do(req)
	if err != nil {
		return nil, fmt.Errorf("updating pull request on github: %w", err)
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

	if resp.StatusCode != http.StatusOK {
		return nil, &httpStatusError{
			method:     http.MethodPatch,
			path:       req.URL.Path,
			statusCode: resp.StatusCode,
			body:       string(respBody),
		}
	}

	var ghPR githubPullRequest
	if err := json.Unmarshal(respBody, &ghPR); err != nil {
		return nil, fmt.Errorf("parsing pull request response JSON: %w", err)
	}

	pr := &forge.PullRequest{
		Number:    ghPR.Number,
		Title:     ghPR.Title,
		Body:      ghPR.Body,
		Head:      ghPR.Head.Ref,
		HeadSHA:   ghPR.Head.SHA,
		Base:      ghPR.Base.Ref,
		URL:       ghPR.HTMLURL,
		State:     ghPR.State,
		UpdatedAt: ghPR.UpdatedAt,
	}
	if pr.URL == "" {
		pr.URL = ghPR.URL
	}
	return pr, nil
}
