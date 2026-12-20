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

package forge

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

var _ ChangeRequestCreator = (*FakeForge)(nil)
var _ PullRequestReader = (*FakeForge)(nil)
var _ CheckRunLister = (*FakeForge)(nil)
var _ PullRequestCommenter = (*FakeForge)(nil)
var _ PullRequestUpdater = (*FakeForge)(nil)

type fakePRKey struct {
	repoURL string
	number  int
}

type fakePRDetails struct {
	mergeable      *bool
	mergeableState string
	comments       []PullRequestComment
	reviewComments []PullRequestReviewComment
	reviews        []PullRequestReview
	checks         []CheckRun
}

// OpenPullRequest creates an in-memory pull request for repoURL.
// It consumes and returns any one-shot error from [FakeForge.SetOpenPullRequestError].
// When an open pull request already exists for head and base, it returns [PullRequestExistsError].
func (f *FakeForge) OpenPullRequest(ctx context.Context, repoURL, head, base, title, body string) (*PullRequest, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	if f.openPullRequestError != nil {
		err := f.openPullRequestError
		f.openPullRequestError = nil
		return nil, err
	}

	for _, existing := range f.pullRequests[repoURL] {
		if existing.State == "open" && existing.Head == head && existing.Base == base {
			return nil, &PullRequestExistsError{
				Repo: repoURL,
				Head: head,
				Base: base,
			}
		}
	}

	number := len(f.pullRequests[repoURL]) + 1
	pr := PullRequest{
		Number: number,
		Title:  title,
		Body:   body,
		Head:   head,
		Base:   base,
		URL:    fmt.Sprintf("%s/pull/%d", strings.TrimSuffix(repoURL, "/"), number),
		State:  "open",
	}

	if f.pullRequests == nil {
		f.pullRequests = make(map[string][]PullRequest)
	}
	f.pullRequests[repoURL] = append(f.pullRequests[repoURL], pr)

	cpy := pr
	return &cpy, nil
}

// ListPullRequests lists pull requests for repoURL whose head branch begins with headPrefix, newest first.
// An empty headPrefix matches all pull requests.
func (f *FakeForge) ListPullRequests(ctx context.Context, repoURL, headPrefix string) ([]PullRequest, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	if f.listPullRequestsError != nil {
		err := f.listPullRequestsError
		f.listPullRequestsError = nil
		return nil, err
	}

	var result []PullRequest
	prs := f.pullRequests[repoURL]
	for i := len(prs) - 1; i >= 0; i-- {
		pr := prs[i]
		if strings.HasPrefix(pr.Head, headPrefix) {
			result = append(result, pr)
		}
	}
	return result, nil
}

// PullRequests returns all pull requests recorded for repoURL in the order they were opened.
func (f *FakeForge) PullRequests(repoURL string) []PullRequest {
	f.mu.RLock()
	defer f.mu.RUnlock()

	prs := f.pullRequests[repoURL]
	cpy := make([]PullRequest, len(prs))
	copy(cpy, prs)
	return cpy
}

// SetPullRequests sets the pull requests recorded for repoURL.
func (f *FakeForge) SetPullRequests(repoURL string, prs []PullRequest) {
	f.mu.Lock()
	defer f.mu.Unlock()

	if f.pullRequests == nil {
		f.pullRequests = make(map[string][]PullRequest)
	}
	cpy := make([]PullRequest, len(prs))
	copy(cpy, prs)
	f.pullRequests[repoURL] = cpy
}

// SetOpenPullRequestError configures a one-shot error that the next OpenPullRequest call returns.
func (f *FakeForge) SetOpenPullRequestError(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.openPullRequestError = err
}

// SetListPullRequestsError configures a one-shot error that the next ListPullRequests call returns.
func (f *FakeForge) SetListPullRequestsError(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.listPullRequestsError = err
}

// GetPullRequest returns pull request metadata along with any configured comments, reviews, and check runs.
func (f *FakeForge) GetPullRequest(ctx context.Context, repoURL string, number int) (*PullRequestDetails, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	if f.getPullRequestError != nil {
		err := f.getPullRequestError
		f.getPullRequestError = nil
		return nil, err
	}

	for _, pr := range f.pullRequests[repoURL] {
		if pr.Number != number {
			continue
		}
		details := &PullRequestDetails{PullRequest: pr}
		if d := f.prDetails[fakePRKey{repoURL: repoURL, number: number}]; d != nil {
			if d.mergeable != nil {
				v := *d.mergeable
				details.Mergeable = &v
			}
			details.MergeableState = d.mergeableState
			details.Comments = slices.Clone(d.comments)
			details.ReviewComments = slices.Clone(d.reviewComments)
			details.Reviews = slices.Clone(d.reviews)
			details.Checks = cloneCheckRuns(d.checks)
		}
		return details, nil
	}
	return nil, fmt.Errorf("pull request %d not found in %s", number, repoURL)
}

func cloneCheckRuns(checks []CheckRun) []CheckRun {
	if checks == nil {
		return nil
	}
	cpy := make([]CheckRun, len(checks))
	for i, c := range checks {
		c.Annotations = slices.Clone(c.Annotations)
		cpy[i] = c
	}
	return cpy
}

func (f *FakeForge) ensurePRDetails(repoURL string, number int) *fakePRDetails {
	if f.prDetails == nil {
		f.prDetails = make(map[fakePRKey]*fakePRDetails)
	}
	key := fakePRKey{repoURL: repoURL, number: number}
	d := f.prDetails[key]
	if d == nil {
		d = &fakePRDetails{}
		f.prDetails[key] = d
	}
	return d
}

// SetPullRequestComments sets the top-level comments returned by GetPullRequest.
func (f *FakeForge) SetPullRequestComments(repoURL string, number int, comments []PullRequestComment) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ensurePRDetails(repoURL, number).comments = slices.Clone(comments)
}

// SetPullRequestReviewComments sets the inline review comments returned by GetPullRequest.
func (f *FakeForge) SetPullRequestReviewComments(repoURL string, number int, comments []PullRequestReviewComment) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ensurePRDetails(repoURL, number).reviewComments = slices.Clone(comments)
}

// SetPullRequestReviews sets the reviews returned by GetPullRequest.
func (f *FakeForge) SetPullRequestReviews(repoURL string, number int, reviews []PullRequestReview) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ensurePRDetails(repoURL, number).reviews = slices.Clone(reviews)
}

// SetPullRequestChecks sets the check runs returned by GetPullRequest.
func (f *FakeForge) SetPullRequestChecks(repoURL string, number int, checks []CheckRun) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ensurePRDetails(repoURL, number).checks = cloneCheckRuns(checks)
}

// SetPullRequestMergeable sets the mergeable flag and state returned by GetPullRequest.
func (f *FakeForge) SetPullRequestMergeable(repoURL string, number int, mergeable *bool, state string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	d := f.ensurePRDetails(repoURL, number)
	if mergeable != nil {
		v := *mergeable
		d.mergeable = &v
	} else {
		d.mergeable = nil
	}
	d.mergeableState = state
}

// SetGetPullRequestError sets an error to be returned once by the next GetPullRequest call.
func (f *FakeForge) SetGetPullRequestError(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.getPullRequestError = err
}

// ListCheckRuns returns check run summaries for the pull request in repoURL
// whose HeadSHA matches commitSHA, omitting annotation bodies.
func (f *FakeForge) ListCheckRuns(ctx context.Context, repoURL, commitSHA string) ([]CheckRun, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	if f.listCheckRunsError != nil {
		err := f.listCheckRunsError
		f.listCheckRunsError = nil
		return nil, err
	}
	if commitSHA == "" {
		return nil, nil
	}
	for _, pr := range f.pullRequests[repoURL] {
		if pr.HeadSHA != commitSHA {
			continue
		}
		d := f.prDetails[fakePRKey{repoURL: repoURL, number: pr.Number}]
		if d == nil || len(d.checks) == 0 {
			continue
		}
		out := make([]CheckRun, len(d.checks))
		for i, c := range d.checks {
			out[i] = CheckRun{
				Name:            c.Name,
				Status:          c.Status,
				Conclusion:      c.Conclusion,
				DetailsURL:      c.DetailsURL,
				AnnotationCount: max(c.AnnotationCount, len(c.Annotations)),
			}
		}
		return out, nil
	}
	return nil, nil
}

// SetListCheckRunsError sets an error to be returned once by the next ListCheckRuns call.
func (f *FakeForge) SetListCheckRunsError(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.listCheckRunsError = err
}

// CreatePullRequestComment appends a top-level comment when replyTo is 0,
// or an inline review reply when replyTo is positive, so subsequent
// GetPullRequest calls observe it.
func (f *FakeForge) CreatePullRequestComment(ctx context.Context, repoURL string, number int, body string, replyTo int64) (*PullRequestComment, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	if f.createPullRequestCommentError != nil {
		err := f.createPullRequestCommentError
		f.createPullRequestCommentError = nil
		return nil, err
	}
	if number <= 0 {
		return nil, fmt.Errorf("invalid pull request number %d", number)
	}
	if strings.TrimSpace(body) == "" {
		return nil, errors.New("comment body must not be empty")
	}
	if replyTo < 0 {
		return nil, fmt.Errorf("invalid reply-to comment ID %d", replyTo)
	}

	found := false
	for _, pr := range f.pullRequests[repoURL] {
		if pr.Number == number {
			found = true
			break
		}
	}
	if !found {
		return nil, fmt.Errorf("pull request %d not found in %s", number, repoURL)
	}

	d := f.ensurePRDetails(repoURL, number)
	id := f.nextCommentID + 1
	for _, c := range d.comments {
		if c.ID >= id {
			id = c.ID + 1
		}
	}
	for _, c := range d.reviewComments {
		if c.ID >= id {
			id = c.ID + 1
		}
	}
	f.nextCommentID = id

	now := time.Now().UTC()
	comment := PullRequestComment{
		ID:        id,
		Body:      body,
		CreatedAt: now,
		UpdatedAt: now,
	}
	if replyTo > 0 {
		d.reviewComments = append(d.reviewComments, PullRequestReviewComment{
			ID:          id,
			InReplyToID: replyTo,
			Body:        body,
			CreatedAt:   now,
			UpdatedAt:   now,
		})
	} else {
		d.comments = append(d.comments, comment)
	}
	return &comment, nil
}

// SetCreatePullRequestCommentError sets an error to be returned once by the next CreatePullRequestComment call.
func (f *FakeForge) SetCreatePullRequestCommentError(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.createPullRequestCommentError = err
}

// UpdatePullRequest updates the title and body of the matching pull request and refreshes UpdatedAt.
// Nil fields remain unchanged.
func (f *FakeForge) UpdatePullRequest(ctx context.Context, repoURL string, number int, title, body *string) (*PullRequest, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	if f.updatePullRequestError != nil {
		err := f.updatePullRequestError
		f.updatePullRequestError = nil
		return nil, err
	}
	if number <= 0 {
		return nil, fmt.Errorf("invalid pull request number %d", number)
	}
	if title == nil && body == nil {
		return nil, errors.New("at least one of title or body must be set")
	}

	prs := f.pullRequests[repoURL]
	for i := range prs {
		if prs[i].Number != number {
			continue
		}
		if title != nil {
			prs[i].Title = *title
		}
		if body != nil {
			prs[i].Body = *body
		}
		prs[i].UpdatedAt = time.Now().UTC()
		cpy := prs[i]
		return &cpy, nil
	}
	return nil, fmt.Errorf("pull request %d not found in %s", number, repoURL)
}

// SetUpdatePullRequestError sets an error to be returned once by the next UpdatePullRequest call.
func (f *FakeForge) SetUpdatePullRequestError(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.updatePullRequestError = err
}
