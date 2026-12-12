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
	"maps"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gke-labs/auto-optimizer/pkg/forge"
)

func strPtr(s string) *string { return &s }

func TestUpdatePullRequest(t *testing.T) {
	for _, tc := range []struct {
		name        string
		title       *string
		body        *string
		wantPayload map[string]any
		wantTitle   string
		wantBody    string
	}{
		{
			name:        "title only",
			title:       strPtr("New title"),
			wantPayload: map[string]any{"title": "New title"},
			wantTitle:   "New title",
			wantBody:    "Existing body",
		},
		{
			name:        "body only",
			body:        strPtr("New body"),
			wantPayload: map[string]any{"body": "New body"},
			wantTitle:   "Existing title",
			wantBody:    "New body",
		},
		{
			name:        "title and body",
			title:       strPtr("Updated title"),
			body:        strPtr("Updated body"),
			wantPayload: map[string]any{"title": "Updated title", "body": "Updated body"},
			wantTitle:   "Updated title",
			wantBody:    "Updated body",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var gotAuth, gotVersion, gotAccept, gotContentType string
			var gotPayload map[string]any

			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPatch || r.URL.Path != "/repos/testowner/testrepo/pulls/42" {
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
				fmt.Fprintf(w, `{
					"number": 42,
					"title": %q,
					"body": %q,
					"html_url": "https://github.com/testowner/testrepo/pull/42",
					"state": "open",
					"updated_at": "2026-12-12T11:00:00Z",
					"head": {"ref": "ao/goal/run-1", "sha": "abc123"},
					"base": {"ref": "main"}
				}`, tc.wantTitle, tc.wantBody)
			}))
			defer server.Close()

			client := New("secret-token", WithBaseURL(server.URL), WithHTTPClient(server.Client()), WithRateLimitFloor(100))
			got, err := client.UpdatePullRequest(t.Context(), "https://github.com/testowner/testrepo", 42, tc.title, tc.body)
			if err != nil {
				t.Fatalf("UpdatePullRequest: %v", err)
			}

			if !maps.Equal(gotPayload, tc.wantPayload) {
				t.Errorf("payload = %v; want %v", gotPayload, tc.wantPayload)
			}
			wantUpdated := time.Date(2026, 12, 12, 11, 0, 0, 0, time.UTC)
			if got.Number != 42 || got.Title != tc.wantTitle || got.Body != tc.wantBody ||
				got.Head != "ao/goal/run-1" || got.HeadSHA != "abc123" || got.Base != "main" ||
				got.URL != "https://github.com/testowner/testrepo/pull/42" || got.State != "open" ||
				!got.UpdatedAt.Equal(wantUpdated) {
				t.Errorf("unexpected pull request: %+v", got)
			}
			if gotAuth != "Bearer secret-token" || gotVersion != githubAPIVersion || gotAccept != "application/vnd.github+json" || gotContentType != "application/json" {
				t.Errorf("unexpected headers: auth=%q version=%q accept=%q contentType=%q", gotAuth, gotVersion, gotAccept, gotContentType)
			}

			// Verify updateRateLimit recorded X-RateLimit-Remaining: 42 below floor 100.
			if _, err := client.ListPullRequests(t.Context(), "https://github.com/testowner/testrepo", ""); !errors.Is(err, forge.ErrRateLimitExceeded) {
				t.Errorf("expected rate limit floor to trigger after update response, got %v", err)
			}
		})
	}
}

func TestUpdatePullRequest_ValidationAndErrors(t *testing.T) {
	var requests int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&requests, 1)
		http.Error(w, "unprocessable", http.StatusUnprocessableEntity)
	}))
	defer server.Close()

	client := New("token", WithBaseURL(server.URL), WithHTTPClient(server.Client()))
	repoURL := "https://github.com/testowner/testrepo"

	for _, tc := range []struct {
		name   string
		number int
		title  *string
		body   *string
	}{
		{name: "zero PR number", number: 0, title: strPtr("t")},
		{name: "negative PR number", number: -1, body: strPtr("b")},
		{name: "nil title and body", number: 42},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := client.UpdatePullRequest(t.Context(), repoURL, tc.number, tc.title, tc.body); err == nil {
				t.Fatal("expected validation error, got nil")
			}
		})
	}
	if got := atomic.LoadInt32(&requests); got != 0 {
		t.Errorf("expected 0 HTTP requests for invalid inputs, got %d", got)
	}

	if _, err := client.UpdatePullRequest(t.Context(), repoURL, 42, strPtr("title"), nil); err == nil {
		t.Fatal("expected error for 422 response, got nil")
	}
}
