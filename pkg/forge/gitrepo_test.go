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
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/gke-labs/auto-optimizer/pkg/scoped"
	"github.com/go-logr/logr/funcr"
)

func assertNoSecrets(t *testing.T, label, got string, secrets ...string) {
	t.Helper()
	for _, s := range secrets {
		if strings.Contains(got, s) {
			t.Errorf("%s leaked secret %q: %s", label, s, got)
		}
	}
}

func contextWithLogCapture(t *testing.T) (context.Context, func() string) {
	t.Helper()
	var mu sync.Mutex
	var buf strings.Builder
	logger := funcr.New(func(_, args string) {
		mu.Lock()
		buf.WriteString(args)
		mu.Unlock()
	}, funcr.Options{Verbosity: 2})
	return scoped.WithLog(t.Context(), logger), func() string {
		mu.Lock()
		defer mu.Unlock()
		return buf.String()
	}
}

func TestParseGitRepo(t *testing.T) {
	tests := []struct {
		rawURL, wantURL, wantUser, wantPass string
		wantAuth, wantHTTP                  bool
	}{
		{"https://alice:s3cr3t@github.com/org/repo.git", "https://github.com/org/repo.git", "alice", "s3cr3t", true, true},
		{"http://ghp_tok@example.com:8080/repo.git", "http://example.com:8080/repo.git", "ghp_tok", "", true, true},
		{"https://github.com/org/repo.git", "https://github.com/org/repo.git", "", "", false, true},
		{"ssh://git@github.com/org/repo.git", "ssh://git@github.com/org/repo.git", "", "", false, false},
		{"git@github.com:org/repo.git", "git@github.com:org/repo.git", "", "", false, false},
		{"file:///tmp/repo.git", "file:///tmp/repo.git", "", "", false, false},
		{"/tmp/repo.git", "/tmp/repo.git", "", "", false, false},
	}

	for _, tc := range tests {
		repo, err := ParseGitRepo(tc.rawURL)
		if err != nil {
			t.Fatalf("ParseGitRepo(%q) error = %v", tc.rawURL, err)
		}
		if repo.URL() != tc.wantURL || repo.isHTTP() != tc.wantHTTP {
			t.Errorf("ParseGitRepo(%q) = (url=%q, http=%v), want (%q, %v)", tc.rawURL, repo.URL(), repo.isHTTP(), tc.wantURL, tc.wantHTTP)
		}
		u, p, ok := repo.basicAuth()
		if u != tc.wantUser || p != tc.wantPass || ok != tc.wantAuth || (repo.transportAuth() != nil) != tc.wantAuth {
			t.Errorf("ParseGitRepo(%q) auth = (%q, %q, %v), want (%q, %q, %v)", tc.rawURL, u, p, ok, tc.wantUser, tc.wantPass, tc.wantAuth)
		}
	}

	badURLs := []string{
		"",
		"https://",
		"https:alice:s3cr3t@github.com/org/repo.git",
		"https://alice:s3cr3t@host:badport/repo.git",
		"http://alice:s3cr3t@host\x7f/repo.git",
	}
	for _, bad := range badURLs {
		_, err := ParseGitRepo(bad)
		if err == nil {
			t.Errorf("ParseGitRepo(%q) expected error, got nil", bad)
			continue
		}
		assertNoSecrets(t, "ParseGitRepo error", err.Error(), "alice", "s3cr3t")
	}
}

func TestGitRepoFormattingAndWithBasicAuth(t *testing.T) {
	orig, err := ParseGitRepo("https://urluser:urlsecret@github.com/org/repo.git")
	if err != nil {
		t.Fatalf("ParseGitRepo: %v", err)
	}
	overridden := orig.WithBasicAuth("overrideuser", "overridesecret")
	cleared := orig.WithBasicAuth("", "")

	if u, p, ok := orig.basicAuth(); u != "urluser" || p != "urlsecret" || !ok {
		t.Fatalf("WithBasicAuth mutated original: got (%q, %q, %v)", u, p, ok)
	}
	if u, p, ok := overridden.basicAuth(); u != "overrideuser" || p != "overridesecret" || !ok {
		t.Fatalf("overridden.basicAuth() = (%q, %q, %v)", u, p, ok)
	}
	if _, _, ok := cleared.basicAuth(); ok || cleared.transportAuth() != nil {
		t.Fatal("WithBasicAuth empty should clear auth")
	}

	secrets := []string{"urluser", "urlsecret", "overrideuser", "overridesecret"}
	const wantURL = "https://github.com/org/repo.git"

	for _, repo := range []GitRepo{orig, overridden} {
		jsonBytes, err := json.Marshal(repo)
		if err != nil {
			t.Fatalf("json.Marshal: %v", err)
		}
		ctx, readLogs := contextWithLogCapture(t)
		scoped.Log(ctx).Info("check", "repo", repo)

		for label, got := range map[string]string{
			"String":     repo.String(),
			"%v":         fmt.Sprintf("%v", repo),
			"%+v":        fmt.Sprintf("%+v", repo),
			"%#v":        fmt.Sprintf("%#v", repo),
			"json":       string(jsonBytes),
			"MarshalLog": fmt.Sprint(repo.MarshalLog()),
			"log":        readLogs(),
		} {
			assertNoSecrets(t, label, got, secrets...)
			if !strings.Contains(got, wantURL) {
				t.Errorf("%s = %q, missing clean URL %q", label, got, wantURL)
			}
		}
	}
}

func newSmartHTTPAuthServer(t *testing.T, failMode *atomic.Int32) (*httptest.Server, *atomic.Value) {
	t.Helper()
	var gotAuth atomic.Value
	var v2Discovery, v2Refs bytes.Buffer
	_ = writePktLine(&v2Discovery, "# service=git-upload-pack\n")
	_ = writePktFlush(&v2Discovery)
	_ = writePktLine(&v2Discovery, "version 2\n")
	_ = writePktFlush(&v2Discovery)
	_ = writePktLine(&v2Refs, "1111111111111111111111111111111111111111 refs/heads/main\n")
	_ = writePktFlush(&v2Refs)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u, p, ok := r.BasicAuth()
		if !ok {
			http.Error(w, "missing auth", http.StatusUnauthorized)
			return
		}
		gotAuth.Store(u + ":" + p)
		switch {
		case r.Method == http.MethodGet && failMode.Load() == 2:
			http.Error(w, "boom", http.StatusInternalServerError)
		case r.Method == http.MethodGet:
			_, _ = w.Write(v2Discovery.Bytes())
		case failMode.CompareAndSwap(1, 0):
			http.Error(w, "downgraded", http.StatusBadRequest)
		default:
			_, _ = w.Write(v2Refs.Bytes())
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &gotAuth
}

func TestGitRemoteSecretSafety(t *testing.T) {
	var failMode atomic.Int32 // 0: ok, 1: 400 on POST, 2: 500 on GET
	srv, gotAuth := newSmartHTTPAuthServer(t, &failMode)
	cleanURL := srv.URL + "/repo.git"
	credURL := strings.Replace(cleanURL, "http://", "http://urluser:urlsecret@", 1)
	ctx, readLogs := contextWithLogCapture(t)
	client := NewGitRemote(WithHTTPClient(srv.Client()))

	if _, err := client.ListRefs(ctx, credURL); err != nil {
		t.Fatalf("ListRefs: %v", err)
	}
	if got := gotAuth.Load(); got != "urluser:urlsecret" {
		t.Errorf("BasicAuth = %v, want urluser:urlsecret", got)
	}

	// Trigger v2 POST 400 rediscovery (logged) and verify cache keys are credential-free.
	failMode.Store(1)
	if _, err := client.ListRefs(ctx, credURL); err != nil {
		t.Fatalf("ListRefs rediscovery: %v", err)
	}
	client.mu.Lock()
	if _, ok := client.cache[cleanURL]; !ok || len(client.cache) != 1 || len(client.v2Servers) != 1 || !client.v2Servers[cleanURL] {
		t.Errorf("unexpected cache keys: cache=%v v2=%v", client.cache, client.v2Servers)
	}
	delete(client.v2Servers, cleanURL)
	client.mu.Unlock()

	failMode.Store(2)
	if _, err := client.ListRefs(ctx, credURL); err == nil {
		t.Fatal("expected ListRefs error")
	} else {
		assertNoSecrets(t, "ListRefs error", err.Error(), "urluser", "urlsecret")
	}
	if _, err := client.FetchTree(ctx, credURL, "1111111111111111111111111111111111111111", ""); err == nil {
		t.Fatal("expected FetchTree error")
	} else {
		assertNoSecrets(t, "FetchTree error", err.Error(), "urluser", "urlsecret")
	}
	logs := readLogs()
	assertNoSecrets(t, "GitRemote logs", logs, "urluser", "urlsecret")
	if !strings.Contains(logs, cleanURL) {
		t.Errorf("GitRemote logs missing clean URL %q: %s", cleanURL, logs)
	}

	failMode.Store(0)
	override := NewGitRemoteWithCredentials("explicituser", "explicitsecret", WithHTTPClient(srv.Client()))
	if _, err := override.ListRefs(ctx, credURL); err != nil {
		t.Fatalf("override ListRefs: %v", err)
	}
	if got := gotAuth.Load(); got != "explicituser:explicitsecret" {
		t.Errorf("override BasicAuth = %v, want explicituser:explicitsecret", got)
	}
}

func TestPushPackfileSecretSafety(t *testing.T) {
	var gotAuth atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u, p, _ := r.BasicAuth()
		gotAuth.Store(u + ":" + p)
		http.Error(w, "denied", http.StatusForbidden)
	}))
	t.Cleanup(srv.Close)

	cleanURL := srv.URL + "/repo.git"
	credURL := strings.Replace(cleanURL, "http://", "http://urluser:urlsecret@", 1)
	secrets := []string{"urluser", "urlsecret", "creduser", "credsecret"}

	for _, tc := range []struct {
		creds    *fakeCredentialer
		wantAuth string
	}{
		{wantAuth: "urluser:urlsecret"},
		{creds: &fakeCredentialer{user: "creduser", pass: "credsecret"}, wantAuth: "creduser:credsecret"},
	} {
		ctx, readLogs := contextWithLogCapture(t)
		opts := PushPackfileOptions{RemoteURL: credURL, Branch: "ao/test/r1", Packfile: bytes.NewReader(nil)}
		if tc.creds != nil {
			opts.Credentials = tc.creds
		}
		err := PushPackfile(ctx, opts)
		if err == nil {
			t.Fatal("expected PushPackfile error")
		}
		if tc.creds != nil && tc.creds.calledWith != cleanURL {
			t.Errorf("PushCredentials called with %q, want %q", tc.creds.calledWith, cleanURL)
		}
		if got := gotAuth.Load(); got != tc.wantAuth {
			t.Errorf("BasicAuth = %v, want %q", got, tc.wantAuth)
		}
		assertNoSecrets(t, "PushPackfile error", err.Error(), secrets...)
		assertNoSecrets(t, "PushPackfile log", readLogs(), secrets...)
	}
}
