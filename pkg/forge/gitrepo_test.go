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

	for _, bad := range []string{"", "https://alice:s3cr3t@host:badport/repo.git", "http://alice:s3cr3t@host\x7f/repo.git"} {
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
		var logged strings.Builder
		funcr.New(func(_, args string) { logged.WriteString(args) }, funcr.Options{}).Info("check", "repo", repo)

		for label, got := range map[string]string{
			"String":     repo.String(),
			"%v":         fmt.Sprintf("%v", repo),
			"%#v":        fmt.Sprintf("%#v", repo),
			"json":       string(jsonBytes),
			"MarshalLog": fmt.Sprint(repo.MarshalLog()),
			"log":        logged.String(),
		} {
			assertNoSecrets(t, label, got, secrets...)
			if !strings.Contains(got, wantURL) {
				t.Errorf("%s = %q, missing clean URL %q", label, got, wantURL)
			}
		}
	}
}

func TestGitRemoteAndPushPackfileSecretSafety(t *testing.T) {
	t.Run("GitRemote", func(t *testing.T) {
		var mu sync.Mutex
		var gotUser, gotPass string
		var failMode atomic.Int32 // 0: ok, 1: 400 on POST, 2: 500 on GET

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			u, p, ok := r.BasicAuth()
			if !ok {
				http.Error(w, "missing auth", http.StatusUnauthorized)
				return
			}
			mu.Lock()
			gotUser, gotPass = u, p
			mu.Unlock()

			var buf bytes.Buffer
			if r.Method == http.MethodGet {
				if failMode.Load() == 2 {
					http.Error(w, "boom", http.StatusInternalServerError)
					return
				}
				_ = writePktLine(&buf, "# service=git-upload-pack\n")
				_ = writePktFlush(&buf)
				_ = writePktLine(&buf, "version 2\n")
				_ = writePktFlush(&buf)
			} else {
				if failMode.CompareAndSwap(1, 0) {
					http.Error(w, "downgraded", http.StatusBadRequest)
					return
				}
				_ = writePktLine(&buf, "1111111111111111111111111111111111111111 HEAD symref-target:refs/heads/main\n")
				_ = writePktLine(&buf, "1111111111111111111111111111111111111111 refs/heads/main\n")
				_ = writePktFlush(&buf)
			}
			_, _ = w.Write(buf.Bytes())
		}))
		defer srv.Close()

		cleanURL := srv.URL + "/repo.git"
		credURL := strings.Replace(cleanURL, "http://", "http://urluser:urlsecret@", 1)

		var logBuf strings.Builder
		ctx := scoped.WithLog(t.Context(), funcr.New(func(_, args string) {
			mu.Lock()
			logBuf.WriteString(args)
			mu.Unlock()
		}, funcr.Options{Verbosity: 2}))

		client := NewGitRemote(WithHTTPClient(srv.Client()))
		if _, err := client.ListRefs(ctx, credURL); err != nil {
			t.Fatalf("ListRefs: %v", err)
		}
		mu.Lock()
		if gotUser != "urluser" || gotPass != "urlsecret" {
			t.Errorf("BasicAuth = (%q, %q), want (urluser, urlsecret)", gotUser, gotPass)
		}
		mu.Unlock()

		// Trigger v2 POST 400 rediscovery (logged) and then GET 500 error.
		failMode.Store(1)
		if _, err := client.ListRefs(ctx, credURL); err != nil {
			t.Fatalf("ListRefs rediscovery: %v", err)
		}
		client.mu.Lock()
		for k := range client.cache {
			assertNoSecrets(t, "cache key", k, "urluser", "urlsecret")
		}
		for k := range client.v2Servers {
			assertNoSecrets(t, "v2Servers key", k, "urluser", "urlsecret")
		}
		delete(client.v2Servers, cleanURL)
		client.mu.Unlock()

		failMode.Store(2)
		_, err := client.ListRefs(ctx, credURL)
		if err == nil {
			t.Fatal("expected ListRefs error")
		}
		assertNoSecrets(t, "ListRefs error", err.Error(), "urluser", "urlsecret")

		_, err = client.FetchTree(ctx, credURL, "1111111111111111111111111111111111111111", "")
		if err == nil {
			t.Fatal("expected FetchTree error")
		}
		assertNoSecrets(t, "FetchTree error", err.Error(), "urluser", "urlsecret")

		mu.Lock()
		logs := logBuf.String()
		mu.Unlock()
		assertNoSecrets(t, "GitRemote logs", logs, "urluser", "urlsecret")
		if !strings.Contains(logs, cleanURL) {
			t.Errorf("GitRemote logs missing clean URL %q: %s", cleanURL, logs)
		}

		// Explicit GitRemote credentials override URL credentials.
		failMode.Store(0)
		overrideClient := NewGitRemoteWithCredentials("explicituser", "explicitsecret", WithHTTPClient(srv.Client()))
		if _, err := overrideClient.ListRefs(ctx, credURL); err != nil {
			t.Fatalf("override ListRefs: %v", err)
		}
		mu.Lock()
		if gotUser != "explicituser" || gotPass != "explicitsecret" {
			t.Errorf("override BasicAuth = (%q, %q), want (explicituser, explicitsecret)", gotUser, gotPass)
		}
		mu.Unlock()
	})

	t.Run("PushPackfile", func(t *testing.T) {
		var mu sync.Mutex
		var gotUser, gotPass string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			u, p, _ := r.BasicAuth()
			mu.Lock()
			gotUser, gotPass = u, p
			mu.Unlock()
			http.Error(w, "denied", http.StatusForbidden)
		}))
		defer srv.Close()

		cleanURL := srv.URL + "/repo.git"
		credURL := strings.Replace(cleanURL, "http://", "http://urluser:urlsecret@", 1)

		var logBuf strings.Builder
		ctx := scoped.WithLog(t.Context(), funcr.New(func(_, args string) {
			logBuf.WriteString(args)
		}, funcr.Options{Verbosity: 2}))

		err := PushPackfile(ctx, PushPackfileOptions{RemoteURL: credURL, Branch: "ao/test/r1", Packfile: bytes.NewReader(nil)})
		if err == nil {
			t.Fatal("expected PushPackfile error")
		}
		mu.Lock()
		if gotUser != "urluser" || gotPass != "urlsecret" {
			t.Errorf("URL BasicAuth = (%q, %q), want (urluser, urlsecret)", gotUser, gotPass)
		}
		mu.Unlock()
		assertNoSecrets(t, "PushPackfile error", err.Error(), "urluser", "urlsecret")
		assertNoSecrets(t, "PushPackfile log", logBuf.String(), "urluser", "urlsecret")

		logBuf.Reset()
		creds := &fakeCredentialer{user: "creduser", pass: "credsecret"}
		err = PushPackfile(ctx, PushPackfileOptions{RemoteURL: credURL, Branch: "ao/test/r1", Packfile: bytes.NewReader(nil), Credentials: creds})
		if err == nil {
			t.Fatal("expected PushPackfile error with credentials")
		}
		if creds.calledWith != cleanURL {
			t.Errorf("PushCredentials called with %q, want %q", creds.calledWith, cleanURL)
		}
		mu.Lock()
		if gotUser != "creduser" || gotPass != "credsecret" {
			t.Errorf("override BasicAuth = (%q, %q), want (creduser, credsecret)", gotUser, gotPass)
		}
		mu.Unlock()
		assertNoSecrets(t, "PushPackfile override error", err.Error(), "urluser", "urlsecret", "creduser", "credsecret")
		assertNoSecrets(t, "PushPackfile override log", logBuf.String(), "urluser", "urlsecret", "creduser", "credsecret")
	})
}
