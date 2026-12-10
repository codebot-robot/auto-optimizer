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
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"time"

	"github.com/gke-labs/auto-optimizer/pkg/forge"
	"github.com/gke-labs/auto-optimizer/pkg/scoped"
)

var _ forge.PullRequestReader = (*Forge)(nil)
var _ forge.CheckRunLister = (*Forge)(nil)

func (f *Forge) getJSON(ctx context.Context, repoURL, endpoint string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return fmt.Errorf("creating GET request for %s: %w", endpoint, err)
	}
	if err := f.setAPIHeaders(ctx, req, repoURL); err != nil {
		return err
	}
	body, err := f.doRead(ctx, req)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(body, out); err != nil {
		return fmt.Errorf("decoding response from %s: %w", req.URL.Path, err)
	}
	return nil
}

// GetPullRequest fetches metadata, top-level comments, inline review comments,
// reviews, CI check runs, and check-run annotations for pull request number in
// repoURL. It caches each read response by ETag and returns a
// [forge.RateLimitFloorError] when the remaining rate limit drops below the
// configured floor. If GitHub returns HTTP 403 or 404 for check runs or
// check-run annotations, GetPullRequest omits them instead of failing.
func (f *Forge) GetPullRequest(ctx context.Context, repoURL string, number int) (*forge.PullRequestDetails, error) {
	if number <= 0 {
		return nil, fmt.Errorf("invalid pull request number %d", number)
	}
	owner, name, err := parseRepo(repoURL)
	if err != nil {
		return nil, err
	}
	base := f.baseURL + repoPath(owner, name)

	var ghPR githubPullRequestDetail
	if err := f.getJSON(ctx, repoURL, fmt.Sprintf("%s/pulls/%d", base, number), &ghPR); err != nil {
		return nil, err
	}

	var ghComments []githubIssueComment
	if err := f.getJSON(ctx, repoURL, fmt.Sprintf("%s/issues/%d/comments?per_page=100", base, number), &ghComments); err != nil {
		return nil, err
	}

	var ghReviewComments []githubReviewComment
	if err := f.getJSON(ctx, repoURL, fmt.Sprintf("%s/pulls/%d/comments?per_page=100", base, number), &ghReviewComments); err != nil {
		return nil, err
	}

	var ghReviews []githubReview
	if err := f.getJSON(ctx, repoURL, fmt.Sprintf("%s/pulls/%d/reviews?per_page=100", base, number), &ghReviews); err != nil {
		return nil, err
	}

	prURL := ghPR.HTMLURL
	if prURL == "" {
		prURL = ghPR.URL
	}
	details := &forge.PullRequestDetails{
		PullRequest: forge.PullRequest{
			Number:    ghPR.Number,
			Title:     ghPR.Title,
			Body:      ghPR.Body,
			Head:      ghPR.Head.Ref,
			HeadSHA:   ghPR.Head.SHA,
			Base:      ghPR.Base.Ref,
			URL:       prURL,
			State:     ghPR.State,
			Merged:    ghPR.MergedAt != nil && !ghPR.MergedAt.IsZero(),
			UpdatedAt: ghPR.UpdatedAt,
		},
		Mergeable:      ghPR.Mergeable,
		MergeableState: ghPR.MergeableState,
	}

	for _, c := range ghComments {
		details.Comments = append(details.Comments, forge.PullRequestComment{
			ID:        c.ID,
			Author:    c.User.Login,
			Body:      c.Body,
			CreatedAt: c.CreatedAt,
			UpdatedAt: c.UpdatedAt,
		})
	}
	for _, c := range ghReviewComments {
		line := c.Line
		if line == 0 {
			line = c.OriginalLine
		}
		details.ReviewComments = append(details.ReviewComments, forge.PullRequestReviewComment{
			ID:          c.ID,
			InReplyToID: c.InReplyToID,
			Author:      c.User.Login,
			Path:        c.Path,
			Line:        line,
			DiffHunk:    c.DiffHunk,
			Body:        c.Body,
			CreatedAt:   c.CreatedAt,
			UpdatedAt:   c.UpdatedAt,
		})
	}
	for _, r := range ghReviews {
		details.Reviews = append(details.Reviews, forge.PullRequestReview{
			ID:          r.ID,
			Author:      r.User.Login,
			State:       r.State,
			Body:        r.Body,
			SubmittedAt: r.SubmittedAt,
		})
	}

	if ghPR.Head.SHA != "" {
		ghChecks, err := f.fetchCheckRuns(ctx, repoURL, base, ghPR.Head.SHA)
		if err != nil {
			var statusErr *httpStatusError
			if errors.As(err, &statusErr) && (statusErr.statusCode == http.StatusForbidden || statusErr.statusCode == http.StatusNotFound) {
				scoped.Log(ctx).V(1).Info("skipping pull request check runs",
					"repo", repoURL, "number", number, "status", statusErr.statusCode)
			} else {
				return nil, err
			}
		} else {
			for _, cr := range ghChecks {
				check := checkRunFromGitHub(cr)
				if cr.Output.AnnotationsCount > 0 && cr.ID > 0 {
					annotations, err := f.fetchCheckRunAnnotations(ctx, repoURL, base, number, cr.ID)
					if err != nil {
						return nil, err
					}
					check.Annotations = annotations
				}
				details.Checks = append(details.Checks, check)
			}
		}
	}

	return details, nil
}

// ListCheckRuns queries CI check-run summaries for commitSHA in repoURL without
// fetching individual annotation bodies. It returns nil and a nil error when
// commitSHA is empty. ListCheckRuns caches responses by ETag and fails with a
// [forge.RateLimitFloorError] when the remaining rate limit drops below the
// configured floor.
func (f *Forge) ListCheckRuns(ctx context.Context, repoURL, commitSHA string) ([]forge.CheckRun, error) {
	if commitSHA == "" {
		return nil, nil
	}
	owner, name, err := parseRepo(repoURL)
	if err != nil {
		return nil, err
	}
	base := f.baseURL + repoPath(owner, name)
	ghChecks, err := f.fetchCheckRuns(ctx, repoURL, base, commitSHA)
	if err != nil {
		return nil, err
	}
	checks := make([]forge.CheckRun, 0, len(ghChecks))
	for _, cr := range ghChecks {
		checks = append(checks, checkRunFromGitHub(cr))
	}
	return checks, nil
}

func (f *Forge) fetchCheckRuns(ctx context.Context, repoURL, base, commitSHA string) ([]githubCheckRun, error) {
	var ghChecks githubCheckRunsResponse
	checksURL := fmt.Sprintf("%s/commits/%s/check-runs?per_page=100", base, url.PathEscape(commitSHA))
	if err := f.getJSON(ctx, repoURL, checksURL, &ghChecks); err != nil {
		return nil, err
	}
	return ghChecks.CheckRuns, nil
}

func checkRunFromGitHub(cr githubCheckRun) forge.CheckRun {
	detailsURL := cr.DetailsURL
	if detailsURL == "" {
		detailsURL = cr.HTMLURL
	}
	return forge.CheckRun{
		Name:            cr.Name,
		Status:          cr.Status,
		Conclusion:      cr.Conclusion,
		DetailsURL:      detailsURL,
		AnnotationCount: cr.Output.AnnotationsCount,
	}
}

func (f *Forge) fetchCheckRunAnnotations(ctx context.Context, repoURL, base string, number int, checkRunID int64) ([]forge.CheckRunAnnotation, error) {
	var ghAnnotations []githubCheckRunAnnotation
	annotationsURL := fmt.Sprintf("%s/check-runs/%d/annotations?per_page=50", base, checkRunID)
	if err := f.getJSON(ctx, repoURL, annotationsURL, &ghAnnotations); err != nil {
		var statusErr *httpStatusError
		if errors.As(err, &statusErr) && (statusErr.statusCode == http.StatusForbidden || statusErr.statusCode == http.StatusNotFound) {
			scoped.Log(ctx).V(1).Info("skipping check run annotations",
				"repo", repoURL, "number", number, "checkRunID", checkRunID, "status", statusErr.statusCode)
			return nil, nil
		}
		return nil, err
	}
	annotations := make([]forge.CheckRunAnnotation, 0, len(ghAnnotations))
	for _, a := range ghAnnotations {
		annotations = append(annotations, forge.CheckRunAnnotation{
			Path:      a.Path,
			StartLine: a.StartLine,
			EndLine:   a.EndLine,
			Level:     a.AnnotationLevel,
			Title:     a.Title,
			Message:   a.Message,
		})
	}
	return annotations, nil
}

type githubUser struct {
	Login string `json:"login"`
}

type githubPullRequestDetail struct {
	githubPullRequest
	Mergeable      *bool  `json:"mergeable"`
	MergeableState string `json:"mergeable_state"`
}

type githubIssueComment struct {
	ID        int64      `json:"id"`
	User      githubUser `json:"user"`
	Body      string     `json:"body"`
	CreatedAt time.Time  `json:"created_at"`
	UpdatedAt time.Time  `json:"updated_at"`
}

type githubReviewComment struct {
	ID           int64      `json:"id"`
	InReplyToID  int64      `json:"in_reply_to_id"`
	User         githubUser `json:"user"`
	Path         string     `json:"path"`
	Line         int        `json:"line"`
	OriginalLine int        `json:"original_line"`
	DiffHunk     string     `json:"diff_hunk"`
	Body         string     `json:"body"`
	CreatedAt    time.Time  `json:"created_at"`
	UpdatedAt    time.Time  `json:"updated_at"`
}

type githubReview struct {
	ID          int64      `json:"id"`
	User        githubUser `json:"user"`
	State       string     `json:"state"`
	Body        string     `json:"body"`
	SubmittedAt time.Time  `json:"submitted_at"`
}

type githubCheckRun struct {
	ID         int64  `json:"id"`
	Name       string `json:"name"`
	Status     string `json:"status"`
	Conclusion string `json:"conclusion"`
	DetailsURL string `json:"details_url"`
	HTMLURL    string `json:"html_url"`
	Output     struct {
		AnnotationsCount int `json:"annotations_count"`
	} `json:"output"`
}

type githubCheckRunsResponse struct {
	CheckRuns []githubCheckRun `json:"check_runs"`
}

type githubCheckRunAnnotation struct {
	Path            string `json:"path"`
	StartLine       int    `json:"start_line"`
	EndLine         int    `json:"end_line"`
	AnnotationLevel string `json:"annotation_level"`
	Title           string `json:"title"`
	Message         string `json:"message"`
}
