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
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gke-labs/auto-optimizer/pkg/forge"
	"github.com/gke-labs/auto-optimizer/pkg/httpclient"
)

type fakeRemote struct {
	listRefsFunc      func(ctx context.Context, repoURL string) (map[string]string, error)
	fetchTreeFunc     func(ctx context.Context, repoURL, commit, prefix string) (fs.FS, error)
	defaultBranchFunc func(ctx context.Context, repoURL string) (string, error)
}

func (f *fakeRemote) ListRefs(ctx context.Context, repoURL string) (map[string]string, error) {
	if f.listRefsFunc != nil {
		return f.listRefsFunc(ctx, repoURL)
	}
	return nil, nil
}

func (f *fakeRemote) FetchTree(ctx context.Context, repoURL, commit, prefix string) (fs.FS, error) {
	if f.fetchTreeFunc != nil {
		return f.fetchTreeFunc(ctx, repoURL, commit, prefix)
	}
	return nil, nil
}

func (f *fakeRemote) DefaultBranch(ctx context.Context, repoURL string) (string, error) {
	if f.defaultBranchFunc != nil {
		return f.defaultBranchFunc(ctx, repoURL)
	}
	return "main", nil
}

func TestOpenPullRequest_Success(t *testing.T) {
	var receivedAuth, receivedVersion, receivedAccept string
	var receivedPayload map[string]string

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/repos/testowner/testrepo/pulls" {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		receivedAuth = r.Header.Get("Authorization")
		receivedVersion = r.Header.Get("X-GitHub-Api-Version")
		receivedAccept = r.Header.Get("Accept")

		if err := json.NewDecoder(r.Body).Decode(&receivedPayload); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}

		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-RateLimit-Remaining", "4900")
		w.WriteHeader(http.StatusCreated)
		fmt.Fprintf(w, `{
			"number": 42,
			"title": %q,
			"body": %q,
			"html_url": "https://github.com/testowner/testrepo/pull/42",
			"state": "open",
			"head": {"ref": %q, "sha": "headsha"},
			"base": {"ref": %q, "sha": "basesha"}
		}`, receivedPayload["title"], receivedPayload["body"], receivedPayload["head"], receivedPayload["base"])
	}))
	defer server.Close()

	client := New("secret-token",
		WithBaseURL(server.URL),
		WithHTTPClient(server.Client()),
	)

	ctx := t.Context()
	pr, err := client.OpenPullRequest(ctx, "https://github.com/testowner/testrepo", "ao/goal-1/run-1", "main", "Improve performance", "Automated summary")
	if err != nil {
		t.Fatalf("OpenPullRequest failed: %v", err)
	}

	if pr.Number != 42 {
		t.Errorf("pr.Number = %d; want 42", pr.Number)
	}
	if pr.Title != "Improve performance" {
		t.Errorf("pr.Title = %q; want %q", pr.Title, "Improve performance")
	}
	if pr.Head != "ao/goal-1/run-1" {
		t.Errorf("pr.Head = %q; want 'ao/goal-1/run-1'", pr.Head)
	}
	if pr.Base != "main" {
		t.Errorf("pr.Base = %q; want 'main'", pr.Base)
	}
	if pr.URL != "https://github.com/testowner/testrepo/pull/42" {
		t.Errorf("pr.URL = %q; want https://github.com/testowner/testrepo/pull/42", pr.URL)
	}

	if receivedAuth != "Bearer secret-token" {
		t.Errorf("receivedAuth = %q; want 'Bearer secret-token'", receivedAuth)
	}
	if receivedVersion != "2022-11-28" {
		t.Errorf("receivedVersion = %q; want '2022-11-28'", receivedVersion)
	}
	if receivedAccept != "application/vnd.github+json" {
		t.Errorf("receivedAccept = %q; want 'application/vnd.github+json'", receivedAccept)
	}
}

func TestOpenPullRequest_AlreadyExists(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-RateLimit-Remaining", "4800")
		w.WriteHeader(http.StatusUnprocessableEntity)
		fmt.Fprintln(w, `{
			"message": "Validation Failed",
			"errors": [
				{
					"resource": "PullRequest",
					"code": "custom",
					"message": "A pull request already exists for testowner:ao/goal-1."
				}
			]
		}`)
	}))
	defer server.Close()

	client := New("token",
		WithBaseURL(server.URL),
		WithHTTPClient(server.Client()),
	)

	ctx := t.Context()
	repoURL := "https://github.com/testowner/testrepo"
	_, err := client.OpenPullRequest(ctx, repoURL, "ao/goal-1", "main", "Title", "Body")
	if err == nil {
		t.Fatalf("expected error, got nil")
	}

	if !errors.Is(err, forge.ErrPullRequestExists) {
		t.Errorf("expected errors.Is(err, ErrPullRequestExists), got: %v", err)
	}

	var typedErr *forge.PullRequestExistsError
	if !errors.As(err, &typedErr) {
		t.Errorf("expected *forge.PullRequestExistsError, got %T: %v", err, err)
	} else {
		if typedErr.Repo != repoURL || typedErr.Head != "ao/goal-1" || typedErr.Base != "main" {
			t.Errorf("unexpected typedErr details: %+v", typedErr)
		}
	}
}

func TestListPullRequests_PrefixFiltering(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/repos/testowner/testrepo/pulls" {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-RateLimit-Remaining", "4700")
		fmt.Fprintln(w, `[
			{
				"number": 1,
				"title": "PR 1",
				"body": "Body 1",
				"html_url": "https://github.com/testowner/testrepo/pull/1",
				"state": "open",
				"merged_at": null,
				"updated_at": "2026-12-03T10:00:00Z",
				"head": {"ref": "ao/goal-1/run-1", "sha": "abc123"},
				"base": {"ref": "main"}
			},
			{
				"number": 2,
				"title": "PR 2",
				"body": "Body 2",
				"html_url": "https://github.com/testowner/testrepo/pull/2",
				"state": "closed",
				"merged_at": null,
				"head": {"ref": "ao/goal-2/run-1"},
				"base": {"ref": "main"}
			},
			{
				"number": 3,
				"title": "Manual PR",
				"body": "Body 3",
				"html_url": "https://github.com/testowner/testrepo/pull/3",
				"state": "closed",
				"merged_at": "2026-12-04T12:00:00Z",
				"head": {"ref": "feature/something-else"},
				"base": {"ref": "main"}
			}
		]`)
	}))
	defer server.Close()

	client := New("token",
		WithBaseURL(server.URL),
		WithHTTPClient(server.Client()),
	)

	ctx := t.Context()
	repoURL := "https://github.com/testowner/testrepo"

	// 1. Filter by prefix "ao/"
	aoPRs, err := client.ListPullRequests(ctx, repoURL, "ao/")
	if err != nil {
		t.Fatalf("ListPullRequests failed: %v", err)
	}
	if len(aoPRs) != 2 {
		t.Fatalf("expected 2 PRs matching 'ao/', got %d", len(aoPRs))
	}
	if aoPRs[0].Number != 1 || aoPRs[1].Number != 2 {
		t.Errorf("unexpected PR numbers: %v, %v", aoPRs[0].Number, aoPRs[1].Number)
	}
	if aoPRs[0].HeadSHA != "abc123" || aoPRs[0].UpdatedAt.IsZero() {
		t.Errorf("PR 1 HeadSHA=%q UpdatedAt=%v, want abc123 and non-zero timestamp", aoPRs[0].HeadSHA, aoPRs[0].UpdatedAt)
	}
	if aoPRs[0].Merged || aoPRs[1].Merged {
		t.Errorf("PR 1/2 Merged = (%v, %v), want (false, false)", aoPRs[0].Merged, aoPRs[1].Merged)
	}

	// 2. Filter by specific prefix "ao/goal-1"
	goal1PRs, err := client.ListPullRequests(ctx, repoURL, "ao/goal-1")
	if err != nil {
		t.Fatalf("ListPullRequests failed: %v", err)
	}
	if len(goal1PRs) != 1 || goal1PRs[0].Number != 1 {
		t.Errorf("expected PR 1, got %v", goal1PRs)
	}

	// 3. No prefix returns all 3, distinguishing merged from closed-without-merge.
	allPRs, err := client.ListPullRequests(ctx, repoURL, "")
	if err != nil {
		t.Fatalf("ListPullRequests without prefix failed: %v", err)
	}
	if len(allPRs) != 3 {
		t.Fatalf("expected 3 PRs, got %d", len(allPRs))
	}
	if !allPRs[2].Merged {
		t.Errorf("PR 3 Merged = false, want true when merged_at is set")
	}
}

func TestConditionalRequests_304ReturnsCachedBody(t *testing.T) {
	var requestCount int32

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		count := atomic.AddInt32(&requestCount, 1)
		w.Header().Set("X-RateLimit-Remaining", "4500")

		if count == 1 {
			w.Header().Set("ETag", `"etag-value-123"`)
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintln(w, `[
				{
					"number": 10,
					"title": "Cached PR",
					"head": {"ref": "ao/goal/run"},
					"base": {"ref": "main"}
				}
			]`)
			return
		}

		if r.Header.Get("If-None-Match") == `"etag-value-123"` {
			w.WriteHeader(http.StatusNotModified)
			return
		}

		http.Error(w, "missing expected ETag", http.StatusBadRequest)
	}))
	defer server.Close()

	client := New("token",
		WithBaseURL(server.URL),
		WithHTTPClient(server.Client()),
	)

	ctx := t.Context()
	repoURL := "https://github.com/owner/repo"

	// First call: 200 OK with ETag
	prs1, err := client.ListPullRequests(ctx, repoURL, "")
	if err != nil {
		t.Fatalf("first ListPullRequests call failed: %v", err)
	}
	if len(prs1) != 1 || prs1[0].Number != 10 {
		t.Fatalf("unexpected prs1: %v", prs1)
	}

	// Second call: server returns 304 Not Modified; client should return cached body
	prs2, err := client.ListPullRequests(ctx, repoURL, "")
	if err != nil {
		t.Fatalf("second ListPullRequests call failed: %v", err)
	}
	if len(prs2) != 1 || prs2[0].Number != 10 {
		t.Fatalf("unexpected prs2 on 304 response: %v", prs2)
	}

	if atomic.LoadInt32(&requestCount) != 2 {
		t.Errorf("expected 2 server requests, got %d", requestCount)
	}
}

func TestETagCache_LRUPromotionAndEviction(t *testing.T) {
	type repoState struct {
		etag string
		num  int
	}
	var mu sync.Mutex
	repos := map[string]repoState{
		"/repos/owner/r1/pulls": {etag: `"e1"`, num: 1},
		"/repos/owner/r2/pulls": {etag: `"e2"`, num: 2},
		"/repos/owner/r3/pulls": {etag: `"e3"`, num: 3},
		"/repos/owner/r4/pulls": {etag: `"e4"`, num: 4},
		"/repos/owner/r5/pulls": {etag: `"e5"`, num: 5},
	}
	lastINM := make(map[string]string)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		st := repos[r.URL.Path]
		inm := r.Header.Get("If-None-Match")
		lastINM[r.URL.Path] = inm
		mu.Unlock()

		if inm != "" && inm == st.etag {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("ETag", st.etag)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `[{"number": %d, "head": {"ref": "ao/g/1"}, "base": {"ref": "main"}}]`, st.num)
	}))
	defer server.Close()

	const limit = 3
	client := New("token", WithBaseURL(server.URL), WithHTTPClient(server.Client()), WithCacheSize(limit))
	ctx := t.Context()

	fetch := func(repo string, wantNum int, wantINM string) {
		t.Helper()
		prs, err := client.ListPullRequests(ctx, "https://github.com/owner/"+repo, "")
		if err != nil {
			t.Fatalf("ListPullRequests(%s) failed: %v", repo, err)
		}
		if len(prs) != 1 || prs[0].Number != wantNum {
			t.Fatalf("ListPullRequests(%s) = %v; want PR #%d", repo, prs, wantNum)
		}
		mu.Lock()
		gotINM := lastINM["/repos/owner/"+repo+"/pulls"]
		mu.Unlock()
		if gotINM != wantINM {
			t.Fatalf("If-None-Match for %s = %q; want %q", repo, gotINM, wantINM)
		}
		if got := len(client.cache.entries); got > limit || got != client.cache.order.Len() {
			t.Fatalf("cache size = %d (list=%d); want <= %d and matching", got, client.cache.order.Len(), limit)
		}
	}

	// Fill the cache with r1, r2, and r3.
	fetch("r1", 1, "")
	fetch("r2", 2, "")
	fetch("r3", 3, "")

	// Promote r1 via 304 Not Modified so r2 becomes least recently used.
	fetch("r1", 1, `"e1"`)

	// Insert r4 to evict untouched r2 while promoted r1 survives.
	fetch("r4", 4, "")
	fetch("r1", 1, `"e1"`)
	fetch("r2", 2, "")

	// Refresh r4 via 200 OK with a new ETag so r4 moves ahead of r1.
	mu.Lock()
	repos["/repos/owner/r4/pulls"] = repoState{etag: `"e4-v2"`, num: 40}
	mu.Unlock()
	fetch("r4", 40, `"e4"`)

	// Insert r5 to evict r1 while refreshed r4 survives.
	fetch("r5", 5, "")
	fetch("r4", 40, `"e4-v2"`)
	fetch("r1", 1, "")
}

func TestETagCache_SizeBoundAndDisabledCap(t *testing.T) {
	if got := New("token").cache.maxEntries; got != defaultCacheEntries {
		t.Fatalf("default cache cap = %d; want %d", got, defaultCacheEntries)
	}

	var calls atomic.Int32
	var lastINM atomic.Value
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		inm := r.Header.Get("If-None-Match")
		lastINM.Store(inm)
		etag := fmt.Sprintf(`"e-%s-%d"`, r.URL.Path, calls.Add(1)%2)
		if inm != "" && inm == etag {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("ETag", etag)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintln(w, `[]`)
	}))
	defer server.Close()

	const limit = 4
	client := New("token", WithBaseURL(server.URL), WithHTTPClient(server.Client()), WithCacheSize(limit))
	ctx := t.Context()

	for i := range 20 {
		repo := fmt.Sprintf("https://github.com/owner/repo-%d", i%7)
		if _, err := client.ListPullRequests(ctx, repo, ""); err != nil {
			t.Fatalf("request %d failed: %v", i, err)
		}
		if got := len(client.cache.entries); got > limit || got != client.cache.order.Len() {
			t.Fatalf("after request %d: cache len=%d list=%d; want <= %d", i, got, client.cache.order.Len(), limit)
		}
	}

	for _, capVal := range []int{0, -1} {
		disabled := New("token", WithBaseURL(server.URL), WithHTTPClient(server.Client()), WithCacheSize(capVal))
		for range 2 {
			if _, err := disabled.ListPullRequests(ctx, "https://github.com/owner/disabled", ""); err != nil {
				t.Fatalf("disabled cache (%d) read failed: %v", capVal, err)
			}
		}
		if got := len(disabled.cache.entries); got != 0 {
			t.Errorf("disabled cache (%d) len = %d; want 0", capVal, got)
		}
		if got, _ := lastINM.Load().(string); got != "" {
			t.Errorf("disabled cache (%d) sent If-None-Match = %q; want empty", capVal, got)
		}
	}
}

func TestRateLimitFloor_StopsReads(t *testing.T) {
	var serverRequests int32

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&serverRequests, 1)
		// Return remaining 50, which is below the default floor of 100
		w.Header().Set("X-RateLimit-Remaining", "50")
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintln(w, `[]`)
	}))
	defer server.Close()

	client := New("token",
		WithBaseURL(server.URL),
		WithHTTPClient(server.Client()),
		WithRateLimitFloor(100),
	)

	ctx := t.Context()
	repoURL := "https://github.com/owner/repo"

	// First read call: server returns 200 with X-RateLimit-Remaining: 50
	prs, err := client.ListPullRequests(ctx, repoURL, "")
	if err != nil {
		t.Fatalf("first read call failed: %v", err)
	}
	if len(prs) != 0 {
		t.Errorf("expected 0 PRs, got %d", len(prs))
	}
	if atomic.LoadInt32(&serverRequests) != 1 {
		t.Fatalf("expected 1 server request, got %d", serverRequests)
	}

	// Second read call: rate limit floor (100) must stop the read call before network request
	_, err = client.ListPullRequests(ctx, repoURL, "")
	if err == nil {
		t.Fatalf("second read call expected error due to rate limit floor, got nil")
	}

	if !errors.Is(err, forge.ErrRateLimitExceeded) {
		t.Errorf("expected errors.Is(err, ErrRateLimitExceeded), got: %v", err)
	}

	// Server should NOT have received a second request
	if atomic.LoadInt32(&serverRequests) != 1 {
		t.Errorf("server received %d requests; expected rate-limit floor to stop reads at 1", serverRequests)
	}

	// Third read call: still stopped, should not log multiple times
	_, err = client.ListPullRequests(ctx, repoURL, "")
	if !errors.Is(err, forge.ErrRateLimitExceeded) {
		t.Errorf("expected ErrRateLimitExceeded on third call, got: %v", err)
	}
	if atomic.LoadInt32(&serverRequests) != 1 {
		t.Errorf("server received %d requests; expected rate-limit floor to stop reads at 1", serverRequests)
	}
}

func TestRateLimitFloor_ResumesAfterReset(t *testing.T) {
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	reset1, reset2 := now.Add(time.Hour), now.Add(2*time.Hour)

	var serverRequests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := serverRequests.Add(1)
		w.Header().Set("Content-Type", "application/json")
		switch n {
		case 1:
			w.Header().Set("X-RateLimit-Remaining", "50")
			w.Header().Set("X-RateLimit-Reset", strconv.FormatInt(reset1.Unix(), 10))
			fmt.Fprintln(w, `[]`)
		case 2:
			w.Header().Set("X-RateLimit-Remaining", "40")
			w.Header().Set("X-RateLimit-Reset", strconv.FormatInt(reset2.Unix(), 10))
			fmt.Fprintln(w, `[{"number": 7, "title": "After reset 1", "head": {"ref": "ao/g/1"}, "base": {"ref": "main"}}]`)
		default:
			w.Header().Set("X-RateLimit-Remaining", "5000")
			w.Header().Set("X-RateLimit-Reset", strconv.FormatInt(reset2.Add(time.Hour).Unix(), 10))
			fmt.Fprintln(w, `[{"number": 8, "title": "After reset 2", "head": {"ref": "ao/g/2"}, "base": {"ref": "main"}}]`)
		}
	}))
	defer server.Close()

	client := New("token", WithBaseURL(server.URL), WithHTTPClient(server.Client()), WithRateLimitFloor(100), WithClock(func() time.Time { return now }))
	ctx, repoURL := t.Context(), "https://github.com/owner/repo"

	if _, err := client.ListPullRequests(ctx, repoURL, ""); err != nil {
		t.Fatalf("initial read failed: %v", err)
	}

	// Reads before reset1 remain blocked with RateLimitFloorError.
	now = reset1.Add(-time.Second)
	var floorErr *forge.RateLimitFloorError
	if _, err := client.ListPullRequests(ctx, repoURL, ""); !errors.As(err, &floorErr) || floorErr.Remaining != 50 || floorErr.Floor != 100 {
		t.Fatalf("before reset1: err = %v; want *forge.RateLimitFloorError{50, 100}", err)
	}
	if got := serverRequests.Load(); got != 1 {
		t.Fatalf("server received %d requests before reset1; want 1", got)
	}

	// Reaching reset1 clears the block and allows the next read through.
	now = reset1
	if prs, err := client.ListPullRequests(ctx, repoURL, ""); err != nil || len(prs) != 1 || prs[0].Number != 7 {
		t.Fatalf("read at reset1 = (%v, %v); want PR #7", prs, err)
	}

	// Second floor hit blocks again until reset2.
	floorErr = nil
	if _, err := client.ListPullRequests(ctx, repoURL, ""); !errors.As(err, &floorErr) || floorErr.Remaining != 40 || floorErr.Floor != 100 {
		t.Fatalf("before reset2: err = %v; want *forge.RateLimitFloorError{40, 100}", err)
	}

	// Advancing past reset2 resumes reads and fresh quota keeps subsequent reads open.
	now = reset2.Add(time.Second)
	if prs, err := client.ListPullRequests(ctx, repoURL, ""); err != nil || len(prs) != 1 || prs[0].Number != 8 {
		t.Fatalf("read after reset2 = (%v, %v); want PR #8", prs, err)
	}
	if _, err := client.ListPullRequests(ctx, repoURL, ""); err != nil {
		t.Fatalf("follow-up read with fresh quota failed: %v", err)
	}
	if got := serverRequests.Load(); got != 4 {
		t.Fatalf("server received %d requests; want 4", got)
	}
}

func TestRateLimitFloor_MissingOrMalformedResetStaysBlocked(t *testing.T) {
	for _, tc := range []struct{ name, resetHeader string }{
		{"missing", ""},
		{"non-numeric", "not-a-timestamp"},
		{"rfc3339", "2026-12-20T13:00:00Z"},
		{"zero", "0"},
		{"negative", "-100"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
			var serverRequests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				serverRequests.Add(1)
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("X-RateLimit-Remaining", "50")
				if tc.resetHeader != "" {
					w.Header().Set("X-RateLimit-Reset", tc.resetHeader)
				}
				fmt.Fprintln(w, `[]`)
			}))
			defer server.Close()

			client := New("token", WithBaseURL(server.URL), WithHTTPClient(server.Client()), WithRateLimitFloor(100), WithClock(func() time.Time { return now }))
			ctx, repoURL := t.Context(), "https://github.com/owner/repo"
			if _, err := client.ListPullRequests(ctx, repoURL, ""); err != nil {
				t.Fatalf("initial read failed: %v", err)
			}

			now = now.Add(24 * time.Hour)
			if _, err := client.ListPullRequests(ctx, repoURL, ""); !errors.Is(err, forge.ErrRateLimitExceeded) {
				t.Fatalf("read after 24h: err = %v; want ErrRateLimitExceeded", err)
			}
			if got := serverRequests.Load(); got != 1 {
				t.Fatalf("server received %d requests; want 1", got)
			}
		})
	}

	t.Run("stale reset cleared when later response omits reset", func(t *testing.T) {
		now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
		oldReset := now.Add(10 * time.Minute)
		var serverRequests atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if serverRequests.Add(1) == 1 {
				w.Header().Set("X-RateLimit-Remaining", "500")
				w.Header().Set("X-RateLimit-Reset", strconv.FormatInt(oldReset.Unix(), 10))
			} else {
				w.Header().Set("X-RateLimit-Remaining", "50")
			}
			fmt.Fprintln(w, `[]`)
		}))
		defer server.Close()

		client := New("token", WithBaseURL(server.URL), WithHTTPClient(server.Client()), WithRateLimitFloor(100), WithClock(func() time.Time { return now }))
		ctx, repoURL := t.Context(), "https://github.com/owner/repo"
		if _, err := client.ListPullRequests(ctx, repoURL, ""); err != nil {
			t.Fatalf("first read failed: %v", err)
		}

		// Advance past oldReset, then hit the floor without a reset header.
		now = oldReset.Add(10 * time.Minute)
		if _, err := client.ListPullRequests(ctx, repoURL, ""); err != nil {
			t.Fatalf("second read failed: %v", err)
		}
		if _, err := client.ListPullRequests(ctx, repoURL, ""); !errors.Is(err, forge.ErrRateLimitExceeded) {
			t.Fatalf("third read: err = %v; want ErrRateLimitExceeded", err)
		}
		if got := serverRequests.Load(); got != 2 {
			t.Fatalf("server received %d requests; want 2", got)
		}
	})
}

func TestPushCredentials(t *testing.T) {
	c1 := New("token123")
	u, p := c1.PushCredentials("https://github.com/owner/repo")
	if u != "x-access-token" || p != "token123" {
		t.Errorf("PushCredentials = (%q, %q); want ('x-access-token', 'token123')", u, p)
	}

	c2 := New("")
	u, p = c2.PushCredentials("https://github.com/owner/repo")
	if u != "" || p != "" {
		t.Errorf("PushCredentials on empty token = (%q, %q); want ('', '')", u, p)
	}
}

func TestForgeDelegation(t *testing.T) {
	var listRefsCalled, fetchTreeCalled, defaultBranchCalled bool
	remote := &fakeRemote{
		listRefsFunc: func(ctx context.Context, repoURL string) (map[string]string, error) {
			listRefsCalled = true
			return map[string]string{"refs/heads/main": "sha123"}, nil
		},
		fetchTreeFunc: func(ctx context.Context, repoURL, commit, prefix string) (fs.FS, error) {
			fetchTreeCalled = true
			if prefix != ".goals" {
				t.Errorf("expected prefix '.goals', got %q", prefix)
			}
			return forge.NewInMemoryFS(map[string][]byte{"file.txt": []byte("hi")}), nil
		},
		defaultBranchFunc: func(ctx context.Context, repoURL string) (string, error) {
			defaultBranchCalled = true
			return "trunk", nil
		},
	}

	client := New("token", WithRemote(remote))
	ctx := t.Context()

	refs, err := client.ListRefs(ctx, "https://github.com/foo/bar")
	if err != nil || !listRefsCalled || refs["refs/heads/main"] != "sha123" {
		t.Errorf("ListRefs delegation failed: err=%v, called=%v, refs=%v", err, listRefsCalled, refs)
	}

	tree, err := client.FetchTree(ctx, "https://github.com/foo/bar", "sha123", ".goals")
	if err != nil || !fetchTreeCalled {
		t.Errorf("FetchTree delegation failed: err=%v, called=%v", err, fetchTreeCalled)
	}
	data, err := fs.ReadFile(tree, "file.txt")
	if err != nil || string(data) != "hi" {
		t.Errorf("FetchTree tree read failed: %v, %q", err, string(data))
	}

	branch, err := client.DefaultBranch(ctx, "https://github.com/foo/bar")
	if err != nil || !defaultBranchCalled || branch != "trunk" {
		t.Errorf("DefaultBranch delegation failed: err=%v, called=%v, branch=%q", err, defaultBranchCalled, branch)
	}
}

func TestDefaultHTTPClient_TimeoutAndNilOption(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/owner/ok/pulls":
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintln(w, `[]`)
		case "/repos/owner/stalled/pulls":
			<-r.Context().Done()
		default:
			http.Error(w, "not found", http.StatusNotFound)
		}
	}))
	defer server.Close()

	client := New("token", WithBaseURL(server.URL), WithHTTPClient(nil))
	if client.httpClient == nil {
		t.Fatal("httpClient is nil after WithHTTPClient(nil)")
	}
	if client.httpClient == http.DefaultClient {
		t.Fatal("default httpClient must not share http.DefaultClient")
	}
	if client.httpClient.Timeout != httpclient.DefaultTimeout {
		t.Fatalf("httpClient.Timeout = %v; want %v", client.httpClient.Timeout, httpclient.DefaultTimeout)
	}

	prs, err := client.ListPullRequests(t.Context(), "https://github.com/owner/ok", "")
	if err != nil {
		t.Fatalf("ListPullRequests with default client failed: %v", err)
	}
	if len(prs) != 0 {
		t.Fatalf("got %d PRs; want 0", len(prs))
	}

	// Lower the client's timeout in this test to verify stalled requests fail promptly
	// without mutating http.DefaultClient.
	defaultTimeoutBefore := http.DefaultClient.Timeout
	client.httpClient.Timeout = 20 * time.Millisecond

	_, err = client.ListPullRequests(t.Context(), "https://github.com/owner/stalled", "")
	if err == nil {
		t.Fatal("expected timeout error from stalled server, got nil")
	}
	var netErr net.Error
	if !errors.Is(err, context.DeadlineExceeded) && (!errors.As(err, &netErr) || !netErr.Timeout()) {
		t.Errorf("expected timeout error, got: %v", err)
	}
	if http.DefaultClient.Timeout != defaultTimeoutBefore {
		t.Errorf("http.DefaultClient.Timeout changed from %v to %v", defaultTimeoutBefore, http.DefaultClient.Timeout)
	}
}

func TestResponseBodyLimit(t *testing.T) {
	exactBody := make([]byte, httpclient.DefaultMaxResponseBytes)
	exactBody[0] = '['
	for i := 1; i < len(exactBody)-1; i++ {
		exactBody[i] = ' '
	}
	exactBody[len(exactBody)-1] = ']'

	oversizedBody := bytes.Repeat([]byte("a"), int(httpclient.DefaultMaxResponseBytes)+1)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/repos/owner/exact/pulls" {
			_, _ = w.Write(exactBody)
			return
		}
		_, _ = w.Write(oversizedBody)
	}))
	defer server.Close()

	client := New("token", WithBaseURL(server.URL), WithHTTPClient(server.Client()))
	ctx := t.Context()

	prs, err := client.ListPullRequests(ctx, "https://github.com/owner/exact", "")
	if err != nil {
		t.Fatalf("ListPullRequests at exact size limit failed: %v", err)
	}
	if len(prs) != 0 {
		t.Fatalf("got %d PRs; want 0", len(prs))
	}

	_, pkcs1PEM, _ := generateTestRSAKey(t)
	appClient, err := NewApp("12345", pkcs1PEM, WithBaseURL(server.URL), WithHTTPClient(server.Client()))
	if err != nil {
		t.Fatalf("NewApp failed: %v", err)
	}

	title := "Updated title"
	cases := []struct {
		name string
		call func() error
	}{
		{
			name: "ListPullRequests",
			call: func() error {
				_, err := client.ListPullRequests(ctx, "https://github.com/owner/oversized", "")
				return err
			},
		},
		{
			name: "OpenPullRequest",
			call: func() error {
				_, err := client.OpenPullRequest(ctx, "https://github.com/owner/oversized", "head", "main", "title", "body")
				return err
			},
		},
		{
			name: "CreatePullRequestComment",
			call: func() error {
				_, err := client.CreatePullRequestComment(ctx, "https://github.com/owner/oversized", 7, "hello", 0)
				return err
			},
		},
		{
			name: "UpdatePullRequest",
			call: func() error {
				_, err := client.UpdatePullRequest(ctx, "https://github.com/owner/oversized", 7, &title, nil)
				return err
			},
		},
		{
			name: "AppRequest",
			call: func() error {
				_, err := appClient.ListPullRequests(ctx, "https://github.com/owner/oversized", "")
				return err
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.call()
			if !errors.Is(err, httpclient.ErrResponseTooLarge) {
				t.Errorf("%s error = %v; want %v", tc.name, err, httpclient.ErrResponseTooLarge)
			}
		})
	}
}

func TestParseRepo_ValidAndRejectedInputs(t *testing.T) {
	validCases := []struct {
		repoURL   string
		wantOwner string
		wantName  string
	}{
		{"https://github.com/gke-labs/auto-optimizer", "gke-labs", "auto-optimizer"},
		{"https://github.com/gke-labs/auto-optimizer.git", "gke-labs", "auto-optimizer"},
		{"https://github.com/gke-labs/.github", "gke-labs", ".github"},
		{"https://ghe.example.com/gke-labs/auto-optimizer", "gke-labs", "auto-optimizer"},
		{"http://127.0.0.1:8080/acme/widgets", "acme", "widgets"},
		{"git@github.com:gke-labs/auto-optimizer.git", "gke-labs", "auto-optimizer"},
		{"ssh://git@github.com/gke-labs/auto-optimizer.git", "gke-labs", "auto-optimizer"},
		{"github.com/gke-labs/auto-optimizer", "gke-labs", "auto-optimizer"},
		{"gke-labs/auto-optimizer", "gke-labs", "auto-optimizer"},
	}
	for _, tc := range validCases {
		owner, name, err := parseRepo(tc.repoURL)
		if err != nil {
			t.Errorf("parseRepo(%q) failed: %v", tc.repoURL, err)
			continue
		}
		if owner != tc.wantOwner || name != tc.wantName {
			t.Errorf("parseRepo(%q) = (%q, %q); want (%q, %q)", tc.repoURL, owner, name, tc.wantOwner, tc.wantName)
		}
	}

	const secret = "ghp_super_secret_token"
	rejectedCases := []struct {
		name    string
		repoURL string
	}{
		{"empty", ""},
		{"relative parent traversal", "../admin"},
		{"scp parent traversal", "git@github.com:../admin"},
		{"https parent traversal", "https://github.com/../admin"},
		{"https embedded credentials", "https://user:" + secret + "@github.com/org/repo"},
		{"https embedded credentials short host", "https://user:" + secret + "@evil/repo"},
		{"scp embedded password", "git:" + secret + "@github.com:org/repo"},
		{"ssh embedded password", "ssh://user:" + secret + "@github.com/org/repo"},
		{"opaque scheme credentials", "https:user:" + secret + "@github.com/org/repo"},
		{"missing owner on remote", "https://evil.example/onlyrepo"},
		{"bare repo name", "onlyrepo"},
		{"missing path", "https://github.com/"},
	}
	for _, tc := range rejectedCases {
		t.Run(tc.name, func(t *testing.T) {
			owner, name, err := parseRepo(tc.repoURL)
			if err == nil {
				t.Fatalf("parseRepo(%q) = (%q, %q), want error", tc.repoURL, owner, name)
			}
			if strings.Contains(err.Error(), secret) {
				t.Errorf("parseRepo error leaked embedded secret: %v", err)
			}
		})
	}
}

func TestForgeAPI_RejectsInvalidRepoURLAndEscapesSegments(t *testing.T) {
	var unexpectedRequests atomic.Int32
	var gotEscapedPath, gotRawQuery string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.EscapedPath() == "/repos/org/repo%3Fextra=1/pulls" {
			gotEscapedPath = r.URL.EscapedPath()
			gotRawQuery = r.URL.RawQuery
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintln(w, `[]`)
			return
		}
		unexpectedRequests.Add(1)
		http.Error(w, "unexpected request: "+r.URL.RequestURI(), http.StatusInternalServerError)
	}))
	defer server.Close()

	client := New("token", WithBaseURL(server.URL), WithHTTPClient(server.Client()))
	_, pkcs1PEM, _ := generateTestRSAKey(t)
	appClient, err := NewApp("12345", pkcs1PEM, WithBaseURL(server.URL), WithHTTPClient(server.Client()))
	if err != nil {
		t.Fatalf("NewApp failed: %v", err)
	}

	const secret = "ghp_api_secret_token"
	badURLs := []string{
		"../admin",
		"https://evil.example/onlyrepo",
		"https://user:" + secret + "@github.com/org/repo",
	}

	ctx := t.Context()
	title := "Updated title"
	for _, repoURL := range badURLs {
		for _, call := range []struct {
			name string
			fn   func() error
		}{
			{"ListPullRequests", func() error { _, err := client.ListPullRequests(ctx, repoURL, ""); return err }},
			{"OpenPullRequest", func() error { _, err := client.OpenPullRequest(ctx, repoURL, "head", "main", "t", "b"); return err }},
			{"GetPullRequest", func() error { _, err := client.GetPullRequest(ctx, repoURL, 1); return err }},
			{"CreatePullRequestComment", func() error { _, err := client.CreatePullRequestComment(ctx, repoURL, 1, "hi", 0); return err }},
			{"UpdatePullRequest", func() error { _, err := client.UpdatePullRequest(ctx, repoURL, 1, &title, nil); return err }},
			{"AppListPullRequests", func() error { _, err := appClient.ListPullRequests(ctx, repoURL, ""); return err }},
		} {
			err := call.fn()
			if err == nil {
				t.Errorf("%s(%q) succeeded, want error", call.name, repoURL)
			} else if strings.Contains(err.Error(), secret) {
				t.Errorf("%s leaked embedded secret in error: %v", call.name, err)
			}
		}
	}

	if _, err := client.ListPullRequests(ctx, "org/repo?extra=1", ""); err != nil {
		t.Fatalf("ListPullRequests with query-like segment failed: %v", err)
	}
	if gotEscapedPath != "/repos/org/repo%3Fextra=1/pulls" || gotRawQuery != "state=all&per_page=100" {
		t.Errorf("request = %s?%s; want /repos/org/repo%%3Fextra=1/pulls?state=all&per_page=100", gotEscapedPath, gotRawQuery)
	}
	if got := unexpectedRequests.Load(); got != 0 {
		t.Errorf("server received %d unexpected HTTP requests, want 0", got)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestForge_RedirectPolicy(t *testing.T) {
	ctx := t.Context()
	const wantAuth = "Bearer secret-token"

	var targetMu sync.Mutex
	var targetHits int
	var leakedAuth []string
	targetHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetMu.Lock()
		targetHits++
		if auth := r.Header.Get("Authorization"); auth != "" {
			leakedAuth = append(leakedAuth, fmt.Sprintf("%s %s: %q", r.Method, r.URL.Path, auth))
		}
		targetMu.Unlock()
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/pulls"):
			fmt.Fprintln(w, `[]`)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/pulls"):
			w.WriteHeader(http.StatusCreated)
			fmt.Fprintln(w, `{"number":1,"html_url":"https://github.com/owner/repo/pull/1"}`)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/comments"):
			w.WriteHeader(http.StatusCreated)
			fmt.Fprintln(w, `{"id":1}`)
		case r.Method == http.MethodPatch && strings.Contains(r.URL.Path, "/pulls/"):
			fmt.Fprintln(w, `{"number":1,"html_url":"https://github.com/owner/repo/pull/1"}`)
		case strings.HasSuffix(r.URL.Path, "/installation"):
			fmt.Fprintln(w, `{"id":42}`)
		case strings.HasSuffix(r.URL.Path, "/access_tokens"):
			w.WriteHeader(http.StatusCreated)
			fmt.Fprintln(w, `{"token":"inst-tok","expires_at":"2099-01-01T00:00:00Z"}`)
		default:
			http.NotFound(w, r)
		}
	})
	httpTarget := httptest.NewServer(targetHandler)
	defer httpTarget.Close()
	httpsTarget := httptest.NewTLSServer(targetHandler)
	defer httpsTarget.Close()

	var sameOriginAuth atomic.Value
	httpsSource := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/repos/owner/downgrade/"):
			http.Redirect(w, r, httpTarget.URL+r.URL.Path, http.StatusTemporaryRedirect)
		case strings.HasPrefix(r.URL.Path, "/repos/owner/crossport/"):
			http.Redirect(w, r, httpsTarget.URL+r.URL.Path, http.StatusTemporaryRedirect)
		case strings.HasSuffix(r.URL.Path, "/access_tokens"):
			w.WriteHeader(http.StatusCreated)
			fmt.Fprintln(w, `{"token":"inst-tok","expires_at":"2099-01-01T00:00:00Z"}`)
		case r.URL.Path == "/repos/owner/renamed/pulls":
			http.Redirect(w, r, "/repositories/123/pulls", http.StatusMovedPermanently)
		case r.URL.Path == "/repositories/123/pulls":
			sameOriginAuth.Store(r.Header.Get("Authorization"))
			fmt.Fprintln(w, `[{"number": 7, "head": {"ref": "ao/g/1"}, "base": {"ref": "main"}}]`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer httpsSource.Close()

	pool := x509.NewCertPool()
	pool.AddCert(httpsSource.Certificate())
	pool.AddCert(httpsTarget.Certificate())
	tlsClient := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool}}}
	forgeClient := New("secret-token", WithBaseURL(httpsSource.URL), WithHTTPClient(tlsClient))
	_, pkcs1PEM, _ := generateTestRSAKey(t)
	appClient, err := NewApp("12345", pkcs1PEM, WithBaseURL(httpsSource.URL), WithHTTPClient(tlsClient))
	if err != nil {
		t.Fatalf("NewApp: %v", err)
	}

	title := "Updated title"
	for _, tc := range []struct {
		name    string
		wantErr error
		call    func(string) error
	}{
		{"ListPullRequests", nil, func(u string) error { _, err := forgeClient.ListPullRequests(ctx, u, ""); return err }},
		{"OpenPullRequest", httpclient.ErrDisallowedRedirect, func(u string) error {
			_, err := forgeClient.OpenPullRequest(ctx, u, "head", "main", "t", "b")
			return err
		}},
		{"CreatePullRequestComment", httpclient.ErrDisallowedRedirect, func(u string) error { _, err := forgeClient.CreatePullRequestComment(ctx, u, 1, "hi", 0); return err }},
		{"UpdatePullRequest", httpclient.ErrDisallowedRedirect, func(u string) error { _, err := forgeClient.UpdatePullRequest(ctx, u, 1, &title, nil); return err }},
		{"AppRequest", nil, func(u string) error { _, err := appClient.ListPullRequests(ctx, u, ""); return err }},
	} {
		for _, repo := range []string{"https://github.com/owner/downgrade", "https://github.com/owner/crossport"} {
			err := tc.call(repo)
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Errorf("%s %s error = %v; want %v", repo, tc.name, err, tc.wantErr)
				}
			} else if err != nil {
				t.Errorf("%s %s error = %v; want nil", repo, tc.name, err)
			}
		}
	}
	targetMu.Lock()
	if targetHits != 6 {
		t.Errorf("redirect targets received %d requests; want 6 (GET only)", targetHits)
	}
	if len(leakedAuth) > 0 {
		t.Errorf("redirect targets received Authorization headers: %v", leakedAuth)
	}
	targetMu.Unlock()
	if tlsClient.Timeout != 0 || tlsClient.CheckRedirect != nil {
		t.Errorf("WithHTTPClient mutated caller client: Timeout=%v CheckRedirect=%v", tlsClient.Timeout, tlsClient.CheckRedirect != nil)
	}

	if prs, err := forgeClient.ListPullRequests(ctx, "https://github.com/owner/renamed", ""); err != nil || len(prs) != 1 || prs[0].Number != 7 {
		t.Fatalf("same-origin ListPullRequests = (%v, %v); want PR #7", prs, err)
	}
	if got, _ := sameOriginAuth.Load().(string); got != wantAuth {
		t.Errorf("same-origin redirect Authorization = %q; want %q", got, wantAuth)
	}

	seenAuth := make(map[string]string)
	redirects := map[string]string{
		"https://api.example.com/repos/owner/sub/pulls?state=all&per_page=100":       "https://sub.api.example.com/pulls",
		"https://api.example.com/repos/owner/other/pulls?state=all&per_page=100":     "https://codeload.github.com/pulls",
		"https://api.example.com/repos/owner/bounce/pulls?state=all&per_page=100":    "https://other.example.com/hop",
		"https://other.example.com/hop":                                              "https://api.example.com/bounce-end",
		"http://api.example.com/repos/owner/upgrade/pulls?state=all&per_page=100":    "https://api.example.com/pulls",
		"http://api.example.com/repos/owner/updown/pulls?state=all&per_page=100":     "https://api.example.com/updown-mid",
		"https://api.example.com/updown-mid":                                         "http://api.example.com/updown-end",
		"https://api.example.com/repos/owner/port443/pulls?state=all&per_page=100":   "https://api.example.com:443/repositories/443/pulls",
		"https://api.example.com/repos/owner/badscheme/pulls?state=all&per_page=100": "file:///etc/passwd",
		"https://api.example.com/repos/owner/loop/pulls?state=all&per_page=100":      "https://api.example.com/repos/owner/loop/pulls?state=all&per_page=100",
	}
	virtualClient := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		seenAuth[r.URL.String()] = r.Header.Get("Authorization")
		if loc, ok := redirects[r.URL.String()]; ok {
			return &http.Response{StatusCode: http.StatusFound, Header: http.Header{"Location": {loc}}, Body: io.NopCloser(strings.NewReader(""))}, nil
		}
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`[]`))}, nil
	})}

	for _, tc := range []struct {
		name, baseURL, repo, wantAuth, wantSub string
		checkURLs                              []string
		wantErr                                error
	}{
		{name: "subdomain strips auth", baseURL: "https://api.example.com", repo: "owner/sub", checkURLs: []string{"https://sub.api.example.com/pulls"}},
		{name: "different host strips auth", baseURL: "https://api.example.com", repo: "owner/other", checkURLs: []string{"https://codeload.github.com/pulls"}},
		{name: "bounce strips auth", baseURL: "https://api.example.com", repo: "owner/bounce", checkURLs: []string{"https://other.example.com/hop", "https://api.example.com/bounce-end"}},
		{name: "scheme upgrade strips auth", baseURL: "http://api.example.com", repo: "owner/upgrade", checkURLs: []string{"https://api.example.com/pulls"}},
		{name: "http-https-http downgrade strips auth", baseURL: "http://api.example.com", repo: "owner/updown", checkURLs: []string{"https://api.example.com/updown-mid", "http://api.example.com/updown-end"}},
		{name: "default port preserves auth", baseURL: "https://api.example.com", repo: "owner/port443", checkURLs: []string{"https://api.example.com:443/repositories/443/pulls"}, wantAuth: wantAuth},
		{name: "non-HTTP scheme", baseURL: "https://api.example.com", repo: "owner/badscheme", wantErr: httpclient.ErrDisallowedRedirect},
		{name: "redirect loop cap", baseURL: "https://api.example.com", repo: "owner/loop", wantSub: "stopped after 10 redirects"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := New("secret-token", WithBaseURL(tc.baseURL), WithHTTPClient(virtualClient)).ListPullRequests(ctx, "https://github.com/"+tc.repo, "")
			if tc.wantErr != nil && !errors.Is(err, tc.wantErr) {
				t.Fatalf("error = %v; want %v", err, tc.wantErr)
			}
			if tc.wantSub != "" && (err == nil || !strings.Contains(err.Error(), tc.wantSub)) {
				t.Fatalf("error = %v; want substring %q", err, tc.wantSub)
			}
			if tc.wantErr == nil && tc.wantSub == "" && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			for _, u := range tc.checkURLs {
				got, ok := seenAuth[u]
				if !ok {
					t.Errorf("expected request to %s", u)
				} else if got != tc.wantAuth {
					t.Errorf("Authorization at %s = %q; want %q", u, got, tc.wantAuth)
				}
			}
		})
	}

	customErr := errors.New("custom redirect refusal")
	customClient := &http.Client{
		Transport:     tlsClient.Transport,
		CheckRedirect: func(*http.Request, []*http.Request) error { return customErr },
	}
	if _, err := New("secret-token", WithBaseURL(httpsSource.URL), WithHTTPClient(customClient)).ListPullRequests(ctx, "https://github.com/owner/renamed", ""); !errors.Is(err, customErr) {
		t.Errorf("custom CheckRedirect error = %v; want %v", err, customErr)
	}
}
