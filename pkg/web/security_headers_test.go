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

package web

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/gke-labs/auto-optimizer/pkg/goals"
	"github.com/gke-labs/auto-optimizer/pkg/session"
	"github.com/gke-labs/auto-optimizer/pkg/state"
)

func TestServer_SecurityHeaders(t *testing.T) {
	repoKey := state.RepoKey{Host: "github.com", Owner: "gke-labs", Name: "auto-optimizer"}
	runID := "20261030T120000Z-beef"

	store := state.NewFileStore(t.TempDir())
	if err := store.PutRepo(t.Context(), &state.Repo{
		Host: repoKey.Host, Owner: repoKey.Owner, Name: repoKey.Name, DefaultBranch: "main",
	}); err != nil {
		t.Fatalf("PutRepo: %v", err)
	}
	kubeClient := setupFakeKubeClient(t)
	if err := createHeroRun(t.Context(), kubeClient, &state.Run{
		ID:       runID,
		Repo:     repoKey,
		GoalName: "bench",
		Phase:    state.PhaseWorking,
		Goal: &goals.Goal{
			Name:     "bench",
			Schedule: "daily",
			Verify:   "go test ./...",
			Body:     "# Bench\nImprove throughput.\n",
		},
	}, ""); err != nil {
		t.Fatalf("createHeroRun: %v", err)
	}

	tests := []struct {
		name         string
		svc          *fakeSessionService
		method       string
		path         string
		withCSRF     bool
		form         url.Values
		wantStatus   int
		wantBodyPart string
		checkHTML    bool
	}{
		{name: "repos page", svc: &fakeSessionService{}, method: http.MethodGet, path: "/", wantStatus: http.StatusOK, checkHTML: true},
		{name: "run page with frozen goal", svc: &fakeSessionService{}, method: http.MethodGet, path: "/runs/" + runID, wantStatus: http.StatusOK, wantBodyPart: "Frozen Goal: bench", checkHTML: true},
		{name: "static css", svc: &fakeSessionService{}, method: http.MethodGet, path: "/static/style.css", wantStatus: http.StatusOK},
		{name: "static js", svc: &fakeSessionService{}, method: http.MethodGet, path: "/static/ui.js", wantStatus: http.StatusOK},
		{name: "healthz", svc: &fakeSessionService{}, method: http.MethodGet, path: "/healthz", wantStatus: http.StatusOK},
		{name: "not found", svc: &fakeSessionService{}, method: http.MethodGet, path: "/does-not-exist", wantStatus: http.StatusNotFound, checkHTML: true},
		{name: "csrf rejected", svc: &fakeSessionService{}, method: http.MethodPost, path: "/sessions", form: url.Values{"name": {"alpha"}}, wantStatus: http.StatusForbidden},
		{name: "post redirect", svc: &fakeSessionService{}, method: http.MethodPost, path: "/sessions", withCSRF: true, form: url.Values{"name": {"alpha"}}, wantStatus: http.StatusSeeOther},
		{name: "internal error", svc: &fakeSessionService{listErr: errors.New("backend failure")}, method: http.MethodGet, path: "/sessions", wantStatus: http.StatusInternalServerError},
	}

	wantDirectives := []string{
		"default-src 'none'",
		"script-src 'self'",
		"style-src 'self'",
		"img-src 'self'",
		"connect-src 'self'",
		"base-uri 'none'",
		"frame-ancestors 'none'",
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv, err := NewServer(tc.svc, store, nil, ServerOptions{
				KubeClient: kubeClient,
				Namespace:  session.DefaultNamespace,
			})
			if err != nil {
				t.Fatalf("NewServer: %v", err)
			}

			var req *http.Request
			if tc.method == http.MethodPost {
				form := url.Values{}
				for k, v := range tc.form {
					form[k] = v
				}
				if tc.withCSRF {
					form.Set(csrfFormField, "valid-csrf")
				}
				req = httptest.NewRequest(tc.method, tc.path, strings.NewReader(form.Encode()))
				req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
				if tc.withCSRF {
					req.AddCookie(&http.Cookie{Name: csrfCookieName, Value: "valid-csrf"})
				}
			} else {
				req = httptest.NewRequest(tc.method, tc.path, nil)
			}

			rec := httptest.NewRecorder()
			srv.ServeHTTP(rec, req)

			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d (body=%q)", rec.Code, tc.wantStatus, rec.Body.String())
			}

			if got := rec.Header().Get("X-Content-Type-Options"); got != "nosniff" {
				t.Errorf("X-Content-Type-Options = %q, want %q", got, "nosniff")
			}
			if got := rec.Header().Get("X-Frame-Options"); got != "DENY" {
				t.Errorf("X-Frame-Options = %q, want %q", got, "DENY")
			}
			if got := rec.Header().Get("Referrer-Policy"); got != "no-referrer" {
				t.Errorf("Referrer-Policy = %q, want %q", got, "no-referrer")
			}

			csp := rec.Header().Get("Content-Security-Policy")
			if strings.Contains(csp, "'unsafe-inline'") || strings.Contains(csp, "'unsafe-eval'") {
				t.Errorf("Content-Security-Policy must not allow unsafe-inline or unsafe-eval: %q", csp)
			}
			for _, dir := range wantDirectives {
				if !strings.Contains(csp, dir) {
					t.Errorf("Content-Security-Policy %q missing directive %q", csp, dir)
				}
			}

			body := rec.Body.String()
			if tc.wantBodyPart != "" && !strings.Contains(body, tc.wantBodyPart) {
				t.Errorf("body missing %q:\n%s", tc.wantBodyPart, body)
			}
			if tc.checkHTML {
				if strings.Contains(body, "style=") {
					t.Errorf("rendered HTML contains inline style attribute incompatible with style-src 'self':\n%s", body)
				}
				if strings.Contains(body, "<script>") {
					t.Errorf("rendered HTML contains inline script incompatible with script-src 'self':\n%s", body)
				}
			}
		})
	}
}
