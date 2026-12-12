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
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gke-labs/auto-optimizer/pkg/forge"
)

func TestCreatePullRequestComment(t *testing.T) {
	for _, tc := range []struct {
		name     string
		replyTo  int64
		body     string
		wantPath string
		wantID   int64
	}{
		{
			name:     "top-level comment",
			replyTo:  0,
			body:     "Updated the benchmark numbers.",
			wantPath: "/repos/testowner/testrepo/issues/42/comments",
			wantID:   501,
		},
		{
			name:     "inline review reply",
			replyTo:  201,
			body:     "Added the nil check.",
			wantPath: "/repos/testowner/testrepo/pulls/42/comments/201/replies",
			wantID:   502,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var gotAuth, gotVersion, gotAccept, gotContentType string
			var gotPayload struct {
				Body string `json:"body"`
			}

			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPost || r.URL.Path != tc.wantPath {
					http.Error(w, fmt.Sprintf("unexpected %s %s", r.Method, r.URL.Path), http.StatusNotFound)
					return
				}
				gotAuth = r.Header.Get("Authorization")
				gotVersion = r.Header.Get("X-GitHub-Api-Version")
				gotAccept = r.Header.Get("Accept")
				gotContentType = r.Header.Get("Content-Type")
				if err := json.NewDecoder(r.Body).Decode(&gotPayload); err != nil {
					http.Error(w, err.Error(), http.StatusBadRequest)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("X-RateLimit-Remaining", "42")
				w.WriteHeader(http.StatusCreated)
				fmt.Fprintf(w, `{
					"id": %d,
					"user": {"login": "ao-bot"},
					"body": %q,
					"created_at": "2026-12-12T10:00:00Z",
					"updated_at": "2026-12-12T10:01:00Z"
				}`, tc.wantID, gotPayload.Body)
			}))
			defer server.Close()

			client := New("secret-token", WithBaseURL(server.URL), WithHTTPClient(server.Client()), WithRateLimitFloor(100))
			got, err := client.CreatePullRequestComment(t.Context(), "https://github.com/testowner/testrepo", 42, tc.body, tc.replyTo)
			if err != nil {
				t.Fatalf("CreatePullRequestComment: %v", err)
			}

			wantCreated := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
			wantUpdated := time.Date(2026, 12, 12, 10, 1, 0, 0, time.UTC)
			if got.ID != tc.wantID || got.Author != "ao-bot" || got.Body != tc.body || !got.CreatedAt.Equal(wantCreated) || !got.UpdatedAt.Equal(wantUpdated) {
				t.Errorf("unexpected comment: %+v", got)
			}
			if gotPayload.Body != tc.body {
				t.Errorf("payload body = %q; want %q", gotPayload.Body, tc.body)
			}
			if gotAuth != "Bearer secret-token" || gotVersion != githubAPIVersion || gotAccept != "application/vnd.github+json" || gotContentType != "application/json" {
				t.Errorf("unexpected headers: auth=%q version=%q accept=%q contentType=%q", gotAuth, gotVersion, gotAccept, gotContentType)
			}

			// Verify updateRateLimit recorded X-RateLimit-Remaining: 42 below floor 100.
			if _, err := client.ListPullRequests(t.Context(), "https://github.com/testowner/testrepo", ""); !errors.Is(err, forge.ErrRateLimitExceeded) {
				t.Errorf("expected rate limit floor to trigger after comment response, got %v", err)
			}
		})
	}
}

func TestCreatePullRequestComment_ValidationAndErrors(t *testing.T) {
	var requests int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&requests, 1)
		http.Error(w, "unprocessable", http.StatusUnprocessableEntity)
	}))
	defer server.Close()

	client := New("token", WithBaseURL(server.URL), WithHTTPClient(server.Client()))
	repoURL := "https://github.com/testowner/testrepo"

	for _, tc := range []struct {
		name    string
		number  int
		body    string
		replyTo int64
	}{
		{name: "zero PR number", number: 0, body: "hi", replyTo: 0},
		{name: "negative PR number", number: -1, body: "hi", replyTo: 0},
		{name: "empty body", number: 42, body: "", replyTo: 0},
		{name: "whitespace body", number: 42, body: " \t\n", replyTo: 0},
		{name: "negative replyTo", number: 42, body: "hi", replyTo: -5},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := client.CreatePullRequestComment(t.Context(), repoURL, tc.number, tc.body, tc.replyTo); err == nil {
				t.Fatal("expected validation error, got nil")
			}
		})
	}
	if got := atomic.LoadInt32(&requests); got != 0 {
		t.Errorf("expected 0 HTTP requests for invalid inputs, got %d", got)
	}

	if _, err := client.CreatePullRequestComment(t.Context(), repoURL, 42, "valid body", 0); err == nil {
		t.Fatal("expected error for 422 response, got nil")
	}
}
