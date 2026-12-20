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
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/gke-labs/auto-optimizer/pkg/forge"
)

func TestGetPullRequest(t *testing.T) {
	var annotationRequests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-RateLimit-Remaining", "4900")
		if strings.Contains(r.URL.Path, "/annotations") {
			annotationRequests.Add(1)
		}
		switch r.URL.RequestURI() {
		case "/repos/testowner/testrepo/pulls/42":
			fmt.Fprintln(w, `{
				"number": 42,
				"title": "Improve cache",
				"body": "Speeds up lookups",
				"html_url": "https://github.com/testowner/testrepo/pull/42",
				"state": "open",
				"updated_at": "2026-12-12T10:00:00Z",
				"head": {"ref": "ao/goal-1/run-1", "sha": "deadbeef"},
				"base": {"ref": "main"},
				"mergeable": true,
				"mergeable_state": "clean"
			}`)
		case "/repos/testowner/testrepo/issues/42/comments?per_page=100":
			fmt.Fprintln(w, `[
				{
					"id": 101,
					"user": {"login": "alice"},
					"body": "Looks promising!",
					"created_at": "2026-12-12T08:00:00Z",
					"updated_at": "2026-12-12T08:05:00Z"
				}
			]`)
		case "/repos/testowner/testrepo/pulls/42/comments?per_page=100":
			fmt.Fprintln(w, `[
				{
					"id": 201,
					"in_reply_to_id": 200,
					"user": {"login": "bob"},
					"path": "pkg/cache.go",
					"line": 55,
					"diff_hunk": "@@ -50,4 +50,6 @@",
					"body": "Guard against nil map.",
					"created_at": "2026-12-12T09:00:00Z",
					"updated_at": "2026-12-12T09:01:00Z"
				},
				{
					"id": 202,
					"user": {"login": "bob"},
					"path": "pkg/cache.go",
					"line": null,
					"original_line": 12,
					"body": "Outdated note",
					"created_at": "2026-12-12T09:02:00Z",
					"updated_at": "2026-12-12T09:02:00Z"
				}
			]`)
		case "/repos/testowner/testrepo/pulls/42/reviews?per_page=100":
			fmt.Fprintln(w, `[
				{
					"id": 301,
					"user": {"login": "carol"},
					"state": "CHANGES_REQUESTED",
					"body": "Please fix the nil map.",
					"submitted_at": "2026-12-12T09:30:00Z"
				}
			]`)
		case "/repos/testowner/testrepo/commits/deadbeef/check-runs?per_page=100":
			fmt.Fprintln(w, `{
				"check_runs": [
					{
						"id": 1001,
						"name": "unit-tests",
						"status": "completed",
						"conclusion": "success",
						"details_url": "https://ci.example.com/runs/1",
						"output": {"annotations_count": 0}
					},
					{
						"id": 1002,
						"name": "lint",
						"status": "completed",
						"conclusion": "success",
						"html_url": "https://github.com/testowner/testrepo/runs/2",
						"output": {"annotations_count": 1}
					}
				]
			}`)
		case "/repos/testowner/testrepo/check-runs/1002/annotations?per_page=50":
			fmt.Fprintln(w, `[
				{
					"path": "pkg/cache_test.go",
					"start_line": 14,
					"end_line": 14,
					"annotation_level": "warning",
					"title": "usetesting",
					"message": "consider using t.Context() instead of context.Background()"
				}
			]`)
		default:
			http.Error(w, "unexpected URI: "+r.URL.RequestURI(), http.StatusNotFound)
		}
	}))
	defer server.Close()

	client := New("token", WithBaseURL(server.URL), WithHTTPClient(server.Client()))
	got, err := client.GetPullRequest(t.Context(), "https://github.com/testowner/testrepo", 42)
	if err != nil {
		t.Fatalf("GetPullRequest: %v", err)
	}

	if got.Number != 42 || got.Head != "ao/goal-1/run-1" || got.HeadSHA != "deadbeef" || got.Base != "main" || got.Merged {
		t.Errorf("unexpected PR metadata: %+v", got.PullRequest)
	}
	if got.Mergeable == nil || !*got.Mergeable || got.MergeableState != "clean" {
		t.Errorf("unexpected mergeable fields: mergeable=%v state=%q", got.Mergeable, got.MergeableState)
	}
	if len(got.Comments) != 1 || got.Comments[0].ID != 101 || got.Comments[0].Author != "alice" || got.Comments[0].Body != "Looks promising!" {
		t.Errorf("unexpected comments: %+v", got.Comments)
	}
	if len(got.ReviewComments) != 2 {
		t.Fatalf("expected 2 review comments, got %d", len(got.ReviewComments))
	}
	rc0 := got.ReviewComments[0]
	if rc0.ID != 201 || rc0.InReplyToID != 200 || rc0.Author != "bob" || rc0.Path != "pkg/cache.go" || rc0.Line != 55 || rc0.DiffHunk != "@@ -50,4 +50,6 @@" {
		t.Errorf("unexpected first review comment: %+v", rc0)
	}
	if got.ReviewComments[1].Line != 12 {
		t.Errorf("expected outdated review comment line fallback to 12, got %d", got.ReviewComments[1].Line)
	}
	if len(got.Reviews) != 1 || got.Reviews[0].ID != 301 || got.Reviews[0].Author != "carol" || got.Reviews[0].State != "CHANGES_REQUESTED" {
		t.Errorf("unexpected reviews: %+v", got.Reviews)
	}
	if len(got.Checks) != 2 || got.Checks[0].Name != "unit-tests" || got.Checks[0].DetailsURL != "https://ci.example.com/runs/1" || got.Checks[1].DetailsURL != "https://github.com/testowner/testrepo/runs/2" {
		t.Errorf("unexpected checks: %+v", got.Checks)
	}
	if gotReqs := annotationRequests.Load(); gotReqs != 1 {
		t.Errorf("expected 1 annotations request (only for check with annotations_count > 0), got %d", gotReqs)
	}
	if len(got.Checks[0].Annotations) != 0 {
		t.Errorf("expected no annotations for unit-tests, got %+v", got.Checks[0].Annotations)
	}
	wantAnnotations := []forge.CheckRunAnnotation{{
		Path:      "pkg/cache_test.go",
		StartLine: 14,
		EndLine:   14,
		Level:     "warning",
		Title:     "usetesting",
		Message:   "consider using t.Context() instead of context.Background()",
	}}
	if !reflect.DeepEqual(got.Checks[1].Annotations, wantAnnotations) {
		t.Errorf("lint annotations = %+v, want %+v", got.Checks[1].Annotations, wantAnnotations)
	}
}

func TestGetPullRequest_CheckRunsStatusHandling(t *testing.T) {
	for _, tc := range []struct {
		name       string
		statusCode int
		wantErr    bool
	}{
		{name: "403 forbidden skipped", statusCode: http.StatusForbidden, wantErr: false},
		{name: "404 not found skipped", statusCode: http.StatusNotFound, wantErr: false},
		{name: "500 server error fails", statusCode: http.StatusInternalServerError, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("X-RateLimit-Remaining", "4900")
				switch r.URL.Path {
				case "/repos/testowner/testrepo/pulls/7":
					fmt.Fprintln(w, `{"number": 7, "title": "PR 7", "state": "open", "head": {"ref": "b", "sha": "abc123"}, "base": {"ref": "main"}}`)
				case "/repos/testowner/testrepo/issues/7/comments",
					"/repos/testowner/testrepo/pulls/7/comments",
					"/repos/testowner/testrepo/pulls/7/reviews":
					fmt.Fprintln(w, `[]`)
				case "/repos/testowner/testrepo/commits/abc123/check-runs":
					http.Error(w, "check-runs error", tc.statusCode)
				default:
					http.Error(w, "not found", http.StatusNotFound)
				}
			}))
			defer server.Close()

			client := New("token", WithBaseURL(server.URL), WithHTTPClient(server.Client()))
			got, err := client.GetPullRequest(t.Context(), "https://github.com/testowner/testrepo", 7)
			if tc.wantErr {
				if err == nil {
					t.Fatal("expected error, got nil")
				}
				return
			}
			if err != nil {
				t.Fatalf("GetPullRequest: %v", err)
			}
			if got.Number != 7 || len(got.Checks) != 0 {
				t.Errorf("expected PR 7 with empty checks, got number=%d checks=%+v", got.Number, got.Checks)
			}
		})
	}
}

func TestGetPullRequest_MergedAt(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-RateLimit-Remaining", "4900")
		switch r.URL.Path {
		case "/repos/testowner/testrepo/pulls/9":
			fmt.Fprintln(w, `{"number":9,"title":"Merged","state":"closed","merged_at":"2026-12-12T11:00:00Z","head":{"ref":"b"},"base":{"ref":"main"}}`)
		case "/repos/testowner/testrepo/pulls/10":
			fmt.Fprintln(w, `{"number":10,"title":"Closed","state":"closed","merged_at":null,"head":{"ref":"b"},"base":{"ref":"main"}}`)
		default:
			fmt.Fprintln(w, `[]`)
		}
	}))
	defer server.Close()

	client := New("token", WithBaseURL(server.URL), WithHTTPClient(server.Client()))
	merged, err := client.GetPullRequest(t.Context(), "https://github.com/testowner/testrepo", 9)
	if err != nil || !merged.Merged {
		t.Fatalf("PR #9 = (%+v, %v), want Merged=true", merged, err)
	}
	closed, err := client.GetPullRequest(t.Context(), "https://github.com/testowner/testrepo", 10)
	if err != nil || closed.Merged {
		t.Fatalf("PR #10 = (%+v, %v), want Merged=false", closed, err)
	}
}

func TestGetPullRequest_CheckRunAnnotationsStatusHandling(t *testing.T) {
	for _, tc := range []struct {
		name       string
		statusCode int
		wantErr    bool
	}{
		{name: "403 forbidden skipped", statusCode: http.StatusForbidden, wantErr: false},
		{name: "404 not found skipped", statusCode: http.StatusNotFound, wantErr: false},
		{name: "500 server error fails", statusCode: http.StatusInternalServerError, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("X-RateLimit-Remaining", "4900")
				switch r.URL.Path {
				case "/repos/testowner/testrepo/pulls/7":
					fmt.Fprintln(w, `{"number": 7, "title": "PR 7", "state": "open", "head": {"ref": "b", "sha": "abc123"}, "base": {"ref": "main"}}`)
				case "/repos/testowner/testrepo/issues/7/comments",
					"/repos/testowner/testrepo/pulls/7/comments",
					"/repos/testowner/testrepo/pulls/7/reviews":
					fmt.Fprintln(w, `[]`)
				case "/repos/testowner/testrepo/commits/abc123/check-runs":
					fmt.Fprintln(w, `{"check_runs": [{"id": 55, "name": "ap-lint", "status": "completed", "conclusion": "success", "details_url": "https://ci.example.com/55", "output": {"annotations_count": 2}}]}`)
				case "/repos/testowner/testrepo/check-runs/55/annotations":
					http.Error(w, "annotations error", tc.statusCode)
				default:
					http.Error(w, "not found", http.StatusNotFound)
				}
			}))
			defer server.Close()

			client := New("token", WithBaseURL(server.URL), WithHTTPClient(server.Client()))
			got, err := client.GetPullRequest(t.Context(), "https://github.com/testowner/testrepo", 7)
			if tc.wantErr {
				if err == nil {
					t.Fatal("expected error, got nil")
				}
				return
			}
			if err != nil {
				t.Fatalf("GetPullRequest: %v", err)
			}
			if len(got.Checks) != 1 || got.Checks[0].Name != "ap-lint" || got.Checks[0].Conclusion != "success" || got.Checks[0].DetailsURL != "https://ci.example.com/55" {
				t.Fatalf("expected check run metadata preserved, got %+v", got.Checks)
			}
			if len(got.Checks[0].Annotations) != 0 {
				t.Errorf("expected empty annotations, got %+v", got.Checks[0].Annotations)
			}
		})
	}
}

func TestListCheckRuns(t *testing.T) {
	var annotationRequests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-RateLimit-Remaining", "4900")
		if strings.Contains(r.URL.Path, "/annotations") {
			annotationRequests.Add(1)
		}
		switch r.URL.RequestURI() {
		case "/repos/testowner/testrepo/commits/deadbeef/check-runs?per_page=100":
			fmt.Fprintln(w, `{"check_runs": [
				{"id": 1, "name": "ap-lint", "status": "completed", "conclusion": "success", "html_url": "https://github.com/testowner/testrepo/runs/1", "output": {"annotations_count": 3}}
			]}`)
		case "/repos/testowner/testrepo/commits/forbidden/check-runs?per_page=100":
			http.Error(w, "forbidden", http.StatusForbidden)
		case "/repos/testowner/testrepo/commits/missing/check-runs?per_page=100":
			http.Error(w, "not found", http.StatusNotFound)
		case "/repos/testowner/testrepo/commits/servererr/check-runs?per_page=100":
			http.Error(w, "boom", http.StatusInternalServerError)
		default:
			http.Error(w, "unexpected URI: "+r.URL.RequestURI(), http.StatusNotFound)
		}
	}))
	defer server.Close()

	client := New("token", WithBaseURL(server.URL), WithHTTPClient(server.Client()))
	got, err := client.ListCheckRuns(t.Context(), "https://github.com/testowner/testrepo", "deadbeef")
	if err != nil {
		t.Fatalf("ListCheckRuns: %v", err)
	}
	want := []forge.CheckRun{{
		Name:            "ap-lint",
		Status:          "completed",
		Conclusion:      "success",
		DetailsURL:      "https://github.com/testowner/testrepo/runs/1",
		AnnotationCount: 3,
	}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("ListCheckRuns = %+v, want %+v", got, want)
	}
	if annotationRequests.Load() != 0 {
		t.Errorf("ListCheckRuns made %d annotation requests, want 0", annotationRequests.Load())
	}

	if checks, err := client.ListCheckRuns(t.Context(), "https://github.com/testowner/testrepo", ""); err != nil || len(checks) != 0 {
		t.Errorf("ListCheckRuns(\"\") = (%+v, %v), want empty slice and nil error", checks, err)
	}
	for _, tc := range []struct {
		sha  string
		want int
	}{
		{sha: "forbidden", want: http.StatusForbidden},
		{sha: "missing", want: http.StatusNotFound},
		{sha: "servererr", want: http.StatusInternalServerError},
	} {
		_, err := client.ListCheckRuns(t.Context(), "https://github.com/testowner/testrepo", tc.sha)
		var statusErr *httpStatusError
		if !errors.As(err, &statusErr) || statusErr.statusCode != tc.want {
			t.Errorf("ListCheckRuns(%q) err = %v, want HTTP %d", tc.sha, err, tc.want)
		}
	}
}
