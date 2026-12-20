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
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gke-labs/auto-optimizer/pkg/httpclient"
	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/config"
	"github.com/go-git/go-git/v5/plumbing/object"
)

func TestGitRemoteBareRepo(t *testing.T) {
	ctx := t.Context()
	t.Setenv("GIT_CONFIG_GLOBAL", "")
	t.Setenv("GIT_CONFIG_SYSTEM", "")
	t.Setenv("GIT_CONFIG_NOSYSTEM", "")

	// Create a bare repository
	bareDir := filepath.Join(t.TempDir(), "repo.git")
	_, err := git.PlainInit(bareDir, true)
	if err != nil {
		t.Fatalf("PlainInit bare repo: %v", err)
	}

	// Create a working repository to commit and push
	workDir := filepath.Join(t.TempDir(), "work")
	workRepo, err := git.PlainInit(workDir, false)
	if err != nil {
		t.Fatalf("PlainInit work repo: %v", err)
	}

	wt, err := workRepo.Worktree()
	if err != nil {
		t.Fatalf("Worktree: %v", err)
	}

	goalsDir := filepath.Join(workDir, ".goals")
	if err := os.MkdirAll(goalsDir, 0755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}

	goalContent := []byte("# Hello Goal\n\nTest goal description.\n")
	if err := os.WriteFile(filepath.Join(goalsDir, "hello.md"), goalContent, 0644); err != nil {
		t.Fatalf("WriteFile hello.md: %v", err)
	}

	readmeContent := []byte("# Bare Repo Readme\n")
	if err := os.WriteFile(filepath.Join(workDir, "README.md"), readmeContent, 0644); err != nil {
		t.Fatalf("WriteFile README.md: %v", err)
	}

	if _, err := wt.Add(".goals/hello.md"); err != nil {
		t.Fatalf("Add: %v", err)
	}
	if _, err := wt.Add("README.md"); err != nil {
		t.Fatalf("Add: %v", err)
	}

	commitHash, err := wt.Commit("add hello.md goal and readme", &git.CommitOptions{
		Author: &object.Signature{
			Name:  "Test Committer",
			Email: "test@example.com",
			When:  time.Now(),
		},
	})
	if err != nil {
		t.Fatalf("Commit: %v", err)
	}

	// Push from work repository to bare repository
	_, err = workRepo.CreateRemote(&config.RemoteConfig{
		Name: "origin",
		URLs: []string{bareDir},
	})
	if err != nil {
		t.Fatalf("CreateRemote: %v", err)
	}

	if err := workRepo.Push(&git.PushOptions{RemoteName: "origin"}); err != nil {
		t.Fatalf("Push to bare repo: %v", err)
	}

	// Now exercise GitRemote against bareDir
	client := NewGitRemote()

	// 1. ListRefs
	refs, err := client.ListRefs(ctx, bareDir)
	if err != nil {
		t.Fatalf("ListRefs: %v", err)
	}

	commitHex := commitHash.String()
	foundBranch := false
	for refName, hash := range refs {
		if hash == commitHex {
			foundBranch = true
		}
		t.Logf("Found ref %s -> %s", refName, hash)
	}
	if !foundBranch {
		t.Errorf("commit %s not found in listed refs: %+v", commitHex, refs)
	}
	if _, ok := refs["HEAD"]; ok {
		t.Errorf("expected no synthetic HEAD entry in refs map, got %+v", refs)
	}

	// 2. DefaultBranch
	branch, err := client.DefaultBranch(ctx, bareDir)
	if err != nil {
		t.Fatalf("DefaultBranch: %v", err)
	}
	if branch == "" {
		t.Error("expected non-empty default branch")
	}
	t.Logf("Default branch: %s", branch)

	// 3. FetchTree with prefix ".goals"
	inMemoryFS, err := client.FetchTree(ctx, bareDir, commitHex, ".goals")
	if err != nil {
		t.Fatalf("FetchTree: %v", err)
	}

	readBytes, err := fs.ReadFile(inMemoryFS, ".goals/hello.md")
	if err != nil {
		t.Fatalf("ReadFile from fetched tree: %v", err)
	}

	if string(readBytes) != string(goalContent) {
		t.Errorf("file content mismatch: got %q, want %q", string(readBytes), string(goalContent))
	}

	// Files outside prefix must not be in inMemoryFS
	if _, err := fs.ReadFile(inMemoryFS, "README.md"); err == nil {
		t.Fatal("expected README.md to not exist in inMemoryFS with .goals prefix, but it was found")
	}

	// FetchTree with empty prefix fetches full tree
	fullFS, err := client.FetchTree(ctx, bareDir, commitHex, "")
	if err != nil {
		t.Fatalf("FetchTree full: %v", err)
	}
	if _, err := fs.ReadFile(fullFS, ".goals/hello.md"); err != nil {
		t.Fatalf("ReadFile .goals/hello.md from full tree: %v", err)
	}
	readmeBytes, err := fs.ReadFile(fullFS, "README.md")
	if err != nil {
		t.Fatalf("ReadFile README.md from full tree: %v", err)
	}
	if string(readmeBytes) != string(readmeContent) {
		t.Errorf("readme mismatch: got %q, want %q", string(readmeBytes), string(readmeContent))
	}

	// FetchTree with nonexistent prefix returns empty tree
	emptyFS, err := client.FetchTree(ctx, bareDir, commitHex, "nonexistent")
	if err != nil {
		t.Fatalf("FetchTree nonexistent prefix: %v", err)
	}
	if _, err := fs.ReadFile(emptyFS, ".goals/hello.md"); err == nil {
		t.Fatal("expected .goals/hello.md to not exist in emptyFS, but it was found")
	}

	// FetchTree with file prefix fetches single file
	fileFS, err := client.FetchTree(ctx, bareDir, commitHex, ".goals/hello.md")
	if err != nil {
		t.Fatalf("FetchTree file prefix: %v", err)
	}
	fileBytes, err := fs.ReadFile(fileFS, ".goals/hello.md")
	if err != nil {
		t.Fatalf("ReadFile .goals/hello.md from fileFS: %v", err)
	}
	if string(fileBytes) != string(goalContent) {
		t.Errorf("file content mismatch: got %q, want %q", string(fileBytes), string(goalContent))
	}
	if _, err := fs.ReadFile(fileFS, "README.md"); err == nil {
		t.Fatal("expected README.md to not exist in fileFS, but it was found")
	}

	// Verify DefaultBranch fails when remote has no HEAD symref
	noHeadDir := filepath.Join(t.TempDir(), "nohead.git")
	if _, err := git.PlainInit(noHeadDir, true); err != nil {
		t.Fatalf("PlainInit: %v", err)
	}
	if err := os.Remove(filepath.Join(noHeadDir, "HEAD")); err != nil {
		t.Fatalf("Remove HEAD: %v", err)
	}
	if _, err := client.DefaultBranch(ctx, noHeadDir); err == nil {
		t.Error("expected error from DefaultBranch when HEAD symref is missing, got nil")
	}

	// 4. PushCredentials
	u, p := client.PushCredentials(bareDir)
	if u != "" || p != "" {
		t.Errorf("expected empty push credentials, got (%q, %q)", u, p)
	}

	credClient := NewGitRemoteWithCredentials("user", "pass")
	u, p = credClient.PushCredentials(bareDir)
	if u != "user" || p != "pass" {
		t.Errorf("expected ('user', 'pass'), got (%q, %q)", u, p)
	}
}

func TestSmartHTTP_ProtocolV2(t *testing.T) {
	ctx := t.Context()

	var getCalled, postCalled int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/repo.git/info/refs":
			atomic.AddInt32(&getCalled, 1)
			if r.URL.Query().Get("service") != "git-upload-pack" {
				http.Error(w, "missing service query param", http.StatusBadRequest)
				return
			}
			if r.Header.Get("Git-Protocol") != "version=2" {
				http.Error(w, "missing Git-Protocol header", http.StatusBadRequest)
				return
			}
			if r.Header.Get("User-Agent") != "auto-optimizer" {
				http.Error(w, "unexpected User-Agent: "+r.Header.Get("User-Agent"), http.StatusBadRequest)
				return
			}

			w.Header().Set("Content-Type", "application/x-git-upload-pack-advertisement")
			var buf bytes.Buffer
			_ = writePktLine(&buf, "# service=git-upload-pack\n")
			_ = writePktFlush(&buf)
			_ = writePktLine(&buf, "version 2\n")
			_ = writePktLine(&buf, "agent=git/test\n")
			_ = writePktLine(&buf, "ls-refs=unborn\n")
			_ = writePktFlush(&buf)
			_, _ = w.Write(buf.Bytes())

		case r.Method == http.MethodPost && r.URL.Path == "/repo.git/git-upload-pack":
			atomic.AddInt32(&postCalled, 1)
			if r.Header.Get("Git-Protocol") != "version=2" {
				http.Error(w, "missing Git-Protocol header", http.StatusBadRequest)
				return
			}
			if r.Header.Get("Content-Type") != "application/x-git-upload-pack-request" {
				http.Error(w, "unexpected Content-Type", http.StatusBadRequest)
				return
			}
			if r.Header.Get("Accept") != "application/x-git-upload-pack-result" {
				http.Error(w, "unexpected Accept", http.StatusBadRequest)
				return
			}
			if r.Header.Get("User-Agent") != "auto-optimizer" {
				http.Error(w, "unexpected User-Agent", http.StatusBadRequest)
				return
			}

			bodyBytes, err := io.ReadAll(r.Body)
			if err != nil {
				http.Error(w, "read error", http.StatusInternalServerError)
				return
			}
			lines, err := parsePktLines(bodyBytes)
			if err != nil {
				http.Error(w, "invalid pkt-lines: "+err.Error(), http.StatusBadRequest)
				return
			}

			// Validate expected commands/arguments in POST body
			var hasLsRefs, hasSymrefs, hasPeel, hasHeadPrefix, hasHeadsPrefix bool
			for _, l := range lines {
				if l.pType == pktData {
					switch string(l.payload) {
					case "command=ls-refs":
						hasLsRefs = true
					case "symrefs":
						hasSymrefs = true
					case "peel":
						hasPeel = true
					case "ref-prefix HEAD":
						hasHeadPrefix = true
					case "ref-prefix refs/heads/":
						hasHeadsPrefix = true
					}
				}
			}
			if !hasLsRefs || !hasSymrefs || !hasPeel || !hasHeadPrefix || !hasHeadsPrefix {
				http.Error(w, "missing expected ls-refs arguments", http.StatusBadRequest)
				return
			}

			w.Header().Set("Content-Type", "application/x-git-upload-pack-result")
			var buf bytes.Buffer
			_ = writePktLine(&buf, "1111111111111111111111111111111111111111 HEAD symref-target:refs/heads/main\n")
			_ = writePktLine(&buf, "1111111111111111111111111111111111111111 refs/heads/main\n")
			_ = writePktLine(&buf, "2222222222222222222222222222222222222222 refs/heads/feature\n")
			_ = writePktFlush(&buf)
			_, _ = w.Write(buf.Bytes())

		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	repoURL := server.URL + "/repo.git"
	client := NewGitRemote(WithHTTPClient(server.Client()))

	// 1. ListRefs
	refs, err := client.ListRefs(ctx, repoURL)
	if err != nil {
		t.Fatalf("ListRefs failed: %v", err)
	}

	if _, ok := refs["HEAD"]; ok {
		t.Errorf("expected no HEAD ref in advertised refs map, got %q", refs["HEAD"])
	}
	if refs["refs/heads/main"] != "1111111111111111111111111111111111111111" {
		t.Errorf("expected refs/heads/main to be 1111..., got %q", refs["refs/heads/main"])
	}
	if refs["refs/heads/feature"] != "2222222222222222222222222222222222222222" {
		t.Errorf("expected refs/heads/feature to be 2222..., got %q", refs["refs/heads/feature"])
	}

	// 2. DefaultBranch - extracted from HEAD symref target in the same response
	branch, err := client.DefaultBranch(ctx, repoURL)
	if err != nil {
		t.Fatalf("DefaultBranch failed: %v", err)
	}
	if branch != "main" {
		t.Errorf("expected default branch 'main', got %q", branch)
	}

	// First call (ListRefs) did GET + POST. Second call (DefaultBranch) skipped GET
	// and did only POST because protocol v2 was remembered.
	if get := atomic.LoadInt32(&getCalled); get != 1 {
		t.Errorf("expected exactly 1 GET call, got %d", get)
	}
	if post := atomic.LoadInt32(&postCalled); post != 2 {
		t.Errorf("expected 2 POST calls (1 per operation), got %d", post)
	}
}

func TestSmartHTTP_ProtocolV2_SingleRequestPollingAndRediscovery(t *testing.T) {
	ctx := t.Context()

	var getCount, postCount int32
	var postFailCode atomic.Int32

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/repo.git/info/refs":
			atomic.AddInt32(&getCount, 1)
			w.Header().Set("Content-Type", "application/x-git-upload-pack-advertisement")
			var buf bytes.Buffer
			_ = writePktLine(&buf, "# service=git-upload-pack\n")
			_ = writePktFlush(&buf)
			_ = writePktLine(&buf, "version 2\n")
			_ = writePktLine(&buf, "agent=git/test\n")
			_ = writePktLine(&buf, "ls-refs=unborn\n")
			_ = writePktFlush(&buf)
			_, _ = w.Write(buf.Bytes())

		case r.Method == http.MethodPost && r.URL.Path == "/repo.git/git-upload-pack":
			atomic.AddInt32(&postCount, 1)
			if code := postFailCode.Swap(0); code != 0 {
				http.Error(w, "simulated post failure", int(code))
				return
			}
			w.Header().Set("Content-Type", "application/x-git-upload-pack-result")
			var buf bytes.Buffer
			_ = writePktLine(&buf, "1111111111111111111111111111111111111111 HEAD symref-target:refs/heads/main\n")
			_ = writePktLine(&buf, "1111111111111111111111111111111111111111 refs/heads/main\n")
			_ = writePktFlush(&buf)
			_, _ = w.Write(buf.Bytes())

		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	repoURL := server.URL + "/repo.git"
	client := NewGitRemote(WithHTTPClient(server.Client()))

	// Poll 1: First call does GET then POST (initial capability discovery + ls-refs)
	refs, err := client.ListRefs(ctx, repoURL)
	if err != nil {
		t.Fatalf("Poll 1 ListRefs failed: %v", err)
	}
	if _, ok := refs["HEAD"]; ok {
		t.Errorf("expected no HEAD ref in advertised refs map, got %q", refs["HEAD"])
	}
	if refs["refs/heads/main"] != "1111111111111111111111111111111111111111" {
		t.Errorf("unexpected refs/heads/main ref: %q", refs["refs/heads/main"])
	}
	if g, p := atomic.LoadInt32(&getCount), atomic.LoadInt32(&postCount); g != 1 || p != 1 {
		t.Fatalf("Poll 1 expected GET=1 POST=1, got GET=%d POST=%d", g, p)
	}

	// Poll 2: Second call does only POST (discovery skipped)
	refs, err = client.ListRefs(ctx, repoURL)
	if err != nil {
		t.Fatalf("Poll 2 ListRefs failed: %v", err)
	}
	if g, p := atomic.LoadInt32(&getCount), atomic.LoadInt32(&postCount); g != 1 || p != 2 {
		t.Fatalf("Poll 2 expected GET=1 POST=2 (1 request for poll 2), got GET=%d POST=%d", g, p)
	}

	// Poll 3: Third call does only POST
	refs, err = client.ListRefs(ctx, repoURL)
	if err != nil {
		t.Fatalf("Poll 3 ListRefs failed: %v", err)
	}
	if g, p := atomic.LoadInt32(&getCount), atomic.LoadInt32(&postCount); g != 1 || p != 3 {
		t.Fatalf("Poll 3 expected GET=1 POST=3 (1 request for poll 3), got GET=%d POST=%d", g, p)
	}

	// Poll 4: Direct POST fails with HTTP 400 Bad Request (suggesting server no longer speaks v2).
	// This must trigger rediscovery: client forgets v2, sends GET /info/refs, then renegotiated POST.
	postFailCode.Store(http.StatusBadRequest)
	refs, err = client.ListRefs(ctx, repoURL)
	if err != nil {
		t.Fatalf("Poll 4 ListRefs failed after rediscovery: %v", err)
	}
	if g, p := atomic.LoadInt32(&getCount), atomic.LoadInt32(&postCount); g != 2 || p != 5 {
		t.Fatalf("Poll 4 expected GET=2 POST=5 (failed direct POST + GET rediscovery + POST), got GET=%d POST=%d", g, p)
	}

	// Poll 5: After successful rediscovery, server is known to speak v2 again; next poll costs only 1 POST.
	refs, err = client.ListRefs(ctx, repoURL)
	if err != nil {
		t.Fatalf("Poll 5 ListRefs failed: %v", err)
	}
	if g, p := atomic.LoadInt32(&getCount), atomic.LoadInt32(&postCount); g != 2 || p != 6 {
		t.Fatalf("Poll 5 expected GET=2 POST=6 (1 request for poll 5), got GET=%d POST=%d", g, p)
	}

	// Poll 6: Direct POST fails with HTTP 404 Not Found.
	// This also triggers rediscovery.
	postFailCode.Store(http.StatusNotFound)
	refs, err = client.ListRefs(ctx, repoURL)
	if err != nil {
		t.Fatalf("Poll 6 ListRefs failed after rediscovery: %v", err)
	}
	if g, p := atomic.LoadInt32(&getCount), atomic.LoadInt32(&postCount); g != 3 || p != 8 {
		t.Fatalf("Poll 6 expected GET=3 POST=8 (failed direct POST + GET rediscovery + POST), got GET=%d POST=%d", g, p)
	}

	// Poll 7: After 404 rediscovery, next poll costs only 1 POST.
	refs, err = client.ListRefs(ctx, repoURL)
	if err != nil {
		t.Fatalf("Poll 7 ListRefs failed: %v", err)
	}
	if g, p := atomic.LoadInt32(&getCount), atomic.LoadInt32(&postCount); g != 3 || p != 9 {
		t.Fatalf("Poll 7 expected GET=3 POST=9 (1 request for poll 7), got GET=%d POST=%d", g, p)
	}
}

func TestSmartHTTP_ProtocolV2_RediscoveryFallbackToV0(t *testing.T) {
	ctx := t.Context()

	var getCount, postCount int32
	var v2Enabled atomic.Bool
	v2Enabled.Store(true)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/repo.git/info/refs":
			atomic.AddInt32(&getCount, 1)
			w.Header().Set("Content-Type", "application/x-git-upload-pack-advertisement")

			var buf bytes.Buffer
			_ = writePktLine(&buf, "# service=git-upload-pack\n")
			_ = writePktFlush(&buf)

			if v2Enabled.Load() {
				_ = writePktLine(&buf, "version 2\n")
				_ = writePktLine(&buf, "ls-refs=unborn\n")
				_ = writePktFlush(&buf)
			} else {
				// Server downgraded to protocol v0
				_ = writePktLine(&buf, "aaaa1111aaaa1111aaaa1111aaaa1111aaaa1111 HEAD\x00multi_ack thin-pack symref=HEAD:refs/heads/master agent=git/test\n")
				_ = writePktLine(&buf, "aaaa1111aaaa1111aaaa1111aaaa1111aaaa1111 refs/heads/master\n")
				_ = writePktFlush(&buf)
			}
			_, _ = w.Write(buf.Bytes())

		case r.Method == http.MethodPost && r.URL.Path == "/repo.git/git-upload-pack":
			atomic.AddInt32(&postCount, 1)
			if !v2Enabled.Load() {
				// Protocol v0 server rejects v2 git-upload-pack POST with 404
				http.NotFound(w, r)
				return
			}

			w.Header().Set("Content-Type", "application/x-git-upload-pack-result")
			var buf bytes.Buffer
			_ = writePktLine(&buf, "bbbb2222bbbb2222bbbb2222bbbb2222bbbb2222 HEAD symref-target:refs/heads/main\n")
			_ = writePktLine(&buf, "bbbb2222bbbb2222bbbb2222bbbb2222bbbb2222 refs/heads/main\n")
			_ = writePktFlush(&buf)
			_, _ = w.Write(buf.Bytes())

		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	repoURL := server.URL + "/repo.git"
	client := NewGitRemote(WithHTTPClient(server.Client()))

	// Poll 1: Initial discovery under v2 -> GET + POST
	refs, err := client.ListRefs(ctx, repoURL)
	if err != nil {
		t.Fatalf("Poll 1 ListRefs failed: %v", err)
	}
	if _, ok := refs["HEAD"]; ok {
		t.Errorf("expected no HEAD ref in advertised refs map, got %q", refs["HEAD"])
	}
	if refs["refs/heads/main"] != "bbbb2222bbbb2222bbbb2222bbbb2222bbbb2222" {
		t.Errorf("unexpected ref hash: %v", refs["refs/heads/main"])
	}
	if g, p := atomic.LoadInt32(&getCount), atomic.LoadInt32(&postCount); g != 1 || p != 1 {
		t.Fatalf("Poll 1 expected GET=1 POST=1, got GET=%d POST=%d", g, p)
	}

	// Poll 2: Direct POST under v2 -> only POST
	refs, err = client.ListRefs(ctx, repoURL)
	if err != nil {
		t.Fatalf("Poll 2 ListRefs failed: %v", err)
	}
	if g, p := atomic.LoadInt32(&getCount), atomic.LoadInt32(&postCount); g != 1 || p != 2 {
		t.Fatalf("Poll 2 expected GET=1 POST=2, got GET=%d POST=%d", g, p)
	}

	// Server downgrades to v0
	v2Enabled.Store(false)

	// Poll 3: Direct POST fails with 404 -> forgets v2 -> rediscovers via GET -> gets v0 response
	refs, err = client.ListRefs(ctx, repoURL)
	if err != nil {
		t.Fatalf("Poll 3 ListRefs failed on v0 fallback: %v", err)
	}
	if _, ok := refs["HEAD"]; ok {
		t.Errorf("expected no HEAD ref in advertised refs map, got %q", refs["HEAD"])
	}
	if refs["refs/heads/master"] != "aaaa1111aaaa1111aaaa1111aaaa1111aaaa1111" {
		t.Errorf("unexpected v0 ref hash: %v", refs["refs/heads/master"])
	}
	if g, p := atomic.LoadInt32(&getCount), atomic.LoadInt32(&postCount); g != 2 || p != 3 {
		t.Fatalf("Poll 3 expected GET=2 POST=3 (failed direct POST + GET rediscovery), got GET=%d POST=%d", g, p)
	}

	// Poll 4: Since repo is now known to be v0, it uses GET (1 request per poll for v0)
	refs, err = client.ListRefs(ctx, repoURL)
	if err != nil {
		t.Fatalf("Poll 4 ListRefs failed: %v", err)
	}
	if _, ok := refs["HEAD"]; ok {
		t.Errorf("expected no HEAD ref in advertised refs map, got %q", refs["HEAD"])
	}
	if refs["refs/heads/master"] != "aaaa1111aaaa1111aaaa1111aaaa1111aaaa1111" {
		t.Errorf("unexpected v0 ref hash: %v", refs["refs/heads/master"])
	}
	if g, p := atomic.LoadInt32(&getCount), atomic.LoadInt32(&postCount); g != 3 || p != 3 {
		t.Fatalf("Poll 4 expected GET=3 POST=3 (1 GET request, no POST), got GET=%d POST=%d", g, p)
	}
}

func TestSmartHTTP_ProtocolV0(t *testing.T) {
	ctx := t.Context()

	var getCalled, postCalled int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/repo.git/info/refs":
			atomic.AddInt32(&getCalled, 1)
			w.Header().Set("Content-Type", "application/x-git-upload-pack-advertisement")

			var buf bytes.Buffer
			_ = writePktLine(&buf, "# service=git-upload-pack\n")
			_ = writePktFlush(&buf)
			// V0 advertisement: first ref carries capabilities after NUL
			_ = writePktLine(&buf, "3333333333333333333333333333333333333333 HEAD\x00multi_ack thin-pack symref=HEAD:refs/heads/master agent=git/test\n")
			_ = writePktLine(&buf, "3333333333333333333333333333333333333333 refs/heads/master\n")
			_ = writePktLine(&buf, "4444444444444444444444444444444444444444 refs/heads/dev\n")
			_ = writePktLine(&buf, "5555555555555555555555555555555555555555 refs/tags/v1.0^{}\n") // peeled tag, should be skipped
			_ = writePktFlush(&buf)
			_, _ = w.Write(buf.Bytes())

		case r.Method == http.MethodPost:
			atomic.AddInt32(&postCalled, 1)
			http.Error(w, "protocol v0 should not trigger POST", http.StatusBadRequest)

		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	repoURL := server.URL + "/repo.git"
	client := NewGitRemote(WithHTTPClient(server.Client()))

	refs, err := client.ListRefs(ctx, repoURL)
	if err != nil {
		t.Fatalf("ListRefs failed for v0: %v", err)
	}

	if postCount := atomic.LoadInt32(&postCalled); postCount > 0 {
		t.Errorf("expected 0 POST calls for protocol v0, got %d", postCount)
	}

	if _, ok := refs["HEAD"]; ok {
		t.Errorf("expected no HEAD ref in advertised refs map, got %q", refs["HEAD"])
	}
	if refs["refs/heads/master"] != "3333333333333333333333333333333333333333" {
		t.Errorf("expected master 3333..., got %q", refs["refs/heads/master"])
	}
	if refs["refs/heads/dev"] != "4444444444444444444444444444444444444444" {
		t.Errorf("expected dev 4444..., got %q", refs["refs/heads/dev"])
	}
	if _, ok := refs["refs/tags/v1.0^{}"]; ok {
		t.Errorf("peeled tag was not excluded from refs map")
	}

	branch, err := client.DefaultBranch(ctx, repoURL)
	if err != nil {
		t.Fatalf("DefaultBranch failed for v0: %v", err)
	}
	if branch != "master" {
		t.Errorf("expected default branch 'master', got %q", branch)
	}
}

func TestSmartHTTP_Conditional304(t *testing.T) {
	ctx := t.Context()

	var getCount int32
	etag := `"etag-abc-123"`

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		call := atomic.AddInt32(&getCount, 1)

		if call == 1 {
			w.Header().Set("ETag", etag)
			w.Header().Set("Content-Type", "application/x-git-upload-pack-advertisement")
			var buf bytes.Buffer
			_ = writePktLine(&buf, "version 2\n")
			_ = writePktFlush(&buf)
			_, _ = w.Write(buf.Bytes())
			return
		}

		if r.Header.Get("If-None-Match") != "" {
			if r.Header.Get("If-None-Match") != etag {
				http.Error(w, "missing or incorrect If-None-Match header", http.StatusBadRequest)
				return
			}
			w.WriteHeader(http.StatusNotModified)
			return
		}

		if r.Method == http.MethodPost {
			var buf bytes.Buffer
			_ = writePktLine(&buf, "9999999999999999999999999999999999999999 HEAD symref-target:refs/heads/main\n")
			_ = writePktLine(&buf, "9999999999999999999999999999999999999999 refs/heads/main\n")
			_ = writePktFlush(&buf)
			_, _ = w.Write(buf.Bytes())
		}
	}))
	defer server.Close()

	repoURL := server.URL + "/repo.git"
	client := NewGitRemote(WithHTTPClient(server.Client()))

	// Initial request: 200 OK + cached
	refs1, err := client.ListRefs(ctx, repoURL)
	if err != nil {
		t.Fatalf("Initial ListRefs failed: %v", err)
	}
	if _, ok := refs1["HEAD"]; ok {
		t.Errorf("unexpected HEAD in initial refs: %q", refs1["HEAD"])
	}
	if refs1["refs/heads/main"] != "9999999999999999999999999999999999999999" {
		t.Errorf("unexpected initial refs/heads/main: %q", refs1["refs/heads/main"])
	}

	// Second request: server returns 304 Not Modified
	refs2, err := client.ListRefs(ctx, repoURL)
	if err != nil {
		t.Fatalf("Second ListRefs on 304 failed: %v", err)
	}
	if _, ok := refs2["HEAD"]; ok {
		t.Errorf("unexpected cached HEAD after 304: %q", refs2["HEAD"])
	}
	if refs2["refs/heads/main"] != "9999999999999999999999999999999999999999" {
		t.Errorf("unexpected cached refs/heads/main after 304: %q", refs2["refs/heads/main"])
	}

	branch, err := client.DefaultBranch(ctx, repoURL)
	if err != nil {
		t.Fatalf("DefaultBranch failed: %v", err)
	}
	if branch != "main" {
		t.Errorf("expected default branch 'main', got %q", branch)
	}
}

func TestSmartHTTP_401Unauthorized(t *testing.T) {
	ctx := t.Context()

	expectedUser := "testuser"
	expectedPass := "secrettoken"
	expectedAuth := "Basic " + base64.StdEncoding.EncodeToString([]byte(expectedUser+":"+expectedPass))

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		if auth != expectedAuth {
			w.Header().Set("WWW-Authenticate", `Basic realm="Git Access"`)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}

		w.Header().Set("Content-Type", "application/x-git-upload-pack-advertisement")
		var buf bytes.Buffer
		_ = writePktLine(&buf, "version 2\n")
		_ = writePktFlush(&buf)
		_, _ = w.Write(buf.Bytes())
	}))
	defer server.Close()

	repoURL := server.URL + "/repo.git"

	// 1. Client without credentials should fail with 401
	unauthClient := NewGitRemote(WithHTTPClient(server.Client()))
	_, err := unauthClient.ListRefs(ctx, repoURL)
	if err == nil {
		t.Fatal("expected error from unauthenticated request, got nil")
	}
	if !strings.Contains(err.Error(), "401") {
		t.Errorf("expected error to mention status 401, got: %v", err)
	}

	// 2. Client with credentials succeeds in passing Basic Auth
	authClient := NewGitRemoteWithCredentials(expectedUser, expectedPass, WithHTTPClient(server.Client()))
	// Also mock POST git-upload-pack handler
	server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		if auth != expectedAuth {
			w.Header().Set("WWW-Authenticate", `Basic realm="Git Access"`)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}

		if r.Method == http.MethodGet {
			var buf bytes.Buffer
			_ = writePktLine(&buf, "version 2\n")
			_ = writePktFlush(&buf)
			_, _ = w.Write(buf.Bytes())
			return
		}

		if r.Method == http.MethodPost {
			var buf bytes.Buffer
			_ = writePktLine(&buf, "abcdef1234567890abcdef1234567890abcdef12 HEAD symref-target:refs/heads/main\n")
			_ = writePktLine(&buf, "abcdef1234567890abcdef1234567890abcdef12 refs/heads/main\n")
			_ = writePktFlush(&buf)
			_, _ = w.Write(buf.Bytes())
		}
	})

	refs, err := authClient.ListRefs(ctx, repoURL)
	if err != nil {
		t.Fatalf("authenticated ListRefs failed: %v", err)
	}
	if _, ok := refs["HEAD"]; ok {
		t.Errorf("unexpected HEAD in refs: %q", refs["HEAD"])
	}
	if refs["refs/heads/main"] != "abcdef1234567890abcdef1234567890abcdef12" {
		t.Errorf("expected refs/heads/main hash abcdef..., got %q", refs["refs/heads/main"])
	}
}

func TestSmartHTTP_Timeout(t *testing.T) {
	ctx := t.Context()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(500 * time.Millisecond):
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer server.Close()

	repoURL := server.URL + "/repo.git"
	client := NewGitRemote(
		WithTimeout(30*time.Millisecond),
		WithHTTPClient(server.Client()),
	)

	_, err := client.ListRefs(ctx, repoURL)
	if err == nil {
		t.Fatal("expected timeout error, got nil")
	}
}

func TestWithHTTPClient_NilPanics(t *testing.T) {
	defer func() {
		if r := recover(); r == nil {
			t.Fatal("expected WithHTTPClient(nil) to panic, but it did not")
		}
	}()
	WithHTTPClient(nil)
}

func padPktLinesToSize(t *testing.T, buf *bytes.Buffer, oid string, target int) {
	t.Helper()
	const minLineLen, maxLineLen = 64, 65520
	for rem := target - buf.Len() - 4; rem > 0; rem = target - buf.Len() - 4 {
		lineLen := min(rem, maxLineLen)
		if rem > lineLen && rem-lineLen < minLineLen {
			lineLen = rem - minLineLen
		}
		prefix := oid + " refs/heads/p"
		padLen := lineLen - 4 - len(prefix) - 1
		if padLen < 0 {
			t.Fatalf("cannot pad remaining %d bytes into valid pkt-line", rem)
		}
		if err := writePktLine(buf, prefix+strings.Repeat("a", padLen)+"\n"); err != nil {
			t.Fatalf("writePktLine: %v", err)
		}
	}
	if err := writePktFlush(buf); err != nil {
		t.Fatalf("writePktFlush: %v", err)
	}
	if buf.Len() != target {
		t.Fatalf("padded pkt-line buffer length = %d; want %d", buf.Len(), target)
	}
}

func TestSmartHTTP_ResponseBodyLimit(t *testing.T) {
	ctx := t.Context()
	const oid = "1111111111111111111111111111111111111111"

	var exactV0, exactV2Post, v2Discovery, smallV2Post bytes.Buffer
	_ = writePktLine(&exactV0, "# service=git-upload-pack\n")
	_ = writePktFlush(&exactV0)
	_ = writePktLine(&exactV0, oid+" HEAD\x00symref=HEAD:refs/heads/main\n")
	_ = writePktLine(&exactV0, oid+" refs/heads/main\n")
	padPktLinesToSize(t, &exactV0, oid, int(httpclient.DefaultMaxResponseBytes))

	_ = writePktLine(&exactV2Post, oid+" HEAD symref-target:refs/heads/main\n")
	_ = writePktLine(&exactV2Post, oid+" refs/heads/main\n")
	padPktLinesToSize(t, &exactV2Post, oid, int(httpclient.DefaultMaxResponseBytes))

	_ = writePktLine(&v2Discovery, "# service=git-upload-pack\n")
	_ = writePktFlush(&v2Discovery)
	_ = writePktLine(&v2Discovery, "version 2\n")
	_ = writePktFlush(&v2Discovery)

	_ = writePktLine(&smallV2Post, oid+" HEAD symref-target:refs/heads/main\n")
	_ = writePktLine(&smallV2Post, oid+" refs/heads/main\n")
	_ = writePktFlush(&smallV2Post)

	oversized := bytes.Repeat([]byte("a"), int(httpclient.DefaultMaxResponseBytes)+1)
	var directV2Gets atomic.Int32
	var failDirectV2Oversized400 atomic.Bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v0-exact/info/refs":
			_, _ = w.Write(exactV0.Bytes())
		case "/v0-oversized-200/info/refs":
			_, _ = w.Write(oversized)
		case "/v0-oversized-500/info/refs":
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write(oversized)
		case "/v2-exact/info/refs", "/v2-oversized-200/info/refs":
			_, _ = w.Write(v2Discovery.Bytes())
		case "/v2-exact/git-upload-pack":
			_, _ = w.Write(exactV2Post.Bytes())
		case "/v2-oversized-200/git-upload-pack":
			_, _ = w.Write(oversized)
		case "/v2-direct-400/info/refs":
			directV2Gets.Add(1)
			_, _ = w.Write(v2Discovery.Bytes())
		case "/v2-direct-400/git-upload-pack":
			if failDirectV2Oversized400.Load() {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write(oversized)
				return
			}
			_, _ = w.Write(smallV2Post.Bytes())
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	for _, tc := range []struct{ name, path string }{
		{name: "GET exact limit succeeds", path: "/v0-exact"},
		{name: "POST exact limit succeeds", path: "/v2-exact"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := NewGitRemote(WithHTTPClient(srv.Client()))
			refs, err := client.ListRefs(ctx, srv.URL+tc.path)
			if err != nil {
				t.Fatalf("ListRefs at exact limit failed: %v", err)
			}
			if refs["refs/heads/main"] != oid {
				t.Errorf("refs/heads/main = %q; want %q", refs["refs/heads/main"], oid)
			}
			branch, err := client.DefaultBranch(ctx, srv.URL+tc.path)
			if err != nil {
				t.Fatalf("DefaultBranch at exact limit failed: %v", err)
			}
			if branch != "main" {
				t.Errorf("DefaultBranch = %q; want main", branch)
			}
		})
	}

	for _, tc := range []struct{ name, path string }{
		{name: "GET oversized 200 fails", path: "/v0-oversized-200"},
		{name: "GET oversized 500 fails", path: "/v0-oversized-500"},
		{name: "POST oversized 200 fails", path: "/v2-oversized-200"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := NewGitRemote(WithHTTPClient(srv.Client()))
			_, err := client.ListRefs(ctx, srv.URL+tc.path)
			if !errors.Is(err, httpclient.ErrResponseTooLarge) {
				t.Fatalf("error = %v; want %v", err, httpclient.ErrResponseTooLarge)
			}
		})
	}

	t.Run("direct v2 POST oversized 400 fails without rediscovery", func(t *testing.T) {
		client := NewGitRemote(WithHTTPClient(srv.Client()))
		repoURL := srv.URL + "/v2-direct-400"
		if _, err := client.ListRefs(ctx, repoURL); err != nil {
			t.Fatalf("initial ListRefs failed: %v", err)
		}
		if got := directV2Gets.Load(); got != 1 {
			t.Fatalf("initial GET count = %d; want 1", got)
		}

		failDirectV2Oversized400.Store(true)
		_, err := client.ListRefs(ctx, repoURL)
		if !errors.Is(err, httpclient.ErrResponseTooLarge) {
			t.Fatalf("error = %v; want %v", err, httpclient.ErrResponseTooLarge)
		}
		if got := directV2Gets.Load(); got != 1 {
			t.Errorf("GET count after oversized 400 POST = %d; want 1 (no rediscovery)", got)
		}
	})
}

func TestSmartHTTP_LiveGitHub(t *testing.T) {
	if os.Getenv("FORGE_LIVE_TESTS") != "1" {
		t.Skip("skipping live github test: FORGE_LIVE_TESTS=1 not set")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	client := NewGitRemote()
	repoURL := "https://github.com/gke-labs/auto-optimizer.git"
	refs, err := client.ListRefs(ctx, repoURL)
	if err != nil {
		t.Fatalf("ListRefs failed: %v", err)
	}
	if _, ok := refs["HEAD"]; ok {
		t.Errorf("expected no HEAD ref from live github, got %q", refs["HEAD"])
	}
	if refs["refs/heads/main"] == "" {
		t.Errorf("expected refs/heads/main from live github")
	}
	branch, err := client.DefaultBranch(ctx, repoURL)
	if err != nil {
		t.Fatalf("DefaultBranch failed: %v", err)
	}
	if branch != "main" {
		t.Errorf("expected default branch 'main', got %q", branch)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestSmartHTTP_RedirectPolicy(t *testing.T) {
	ctx := t.Context()
	const oid = "1111111111111111111111111111111111111111"
	wantAuth := "Basic " + base64.StdEncoding.EncodeToString([]byte("x-access-token:secret-token"))

	var v0Resp, v2Disc, v2Resp bytes.Buffer
	_ = writePktLine(&v0Resp, "# service=git-upload-pack\n")
	_ = writePktFlush(&v0Resp)
	_ = writePktLine(&v0Resp, oid+" HEAD\x00symref=HEAD:refs/heads/main\n")
	_ = writePktLine(&v0Resp, oid+" refs/heads/main\n")
	_ = writePktFlush(&v0Resp)
	_ = writePktLine(&v2Disc, "# service=git-upload-pack\n")
	_ = writePktFlush(&v2Disc)
	_ = writePktLine(&v2Disc, "version 2\n")
	_ = writePktFlush(&v2Disc)
	_ = writePktLine(&v2Resp, oid+" HEAD symref-target:refs/heads/main\n")
	_ = writePktLine(&v2Resp, oid+" refs/heads/main\n")
	_ = writePktFlush(&v2Resp)

	var mu sync.Mutex
	httpAuth := make(map[string]string)
	httpTarget := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		httpAuth[r.URL.Path] = r.Header.Get("Authorization")
		mu.Unlock()
		if r.URL.Path == "/git-upload-pack" {
			_, _ = w.Write(v2Resp.Bytes())
			return
		}
		_, _ = w.Write(v0Resp.Bytes())
	}))
	defer httpTarget.Close()

	var crossPortAuth, sameOriginAuth atomic.Value
	httpsTarget := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		crossPortAuth.Store(r.Header.Get("Authorization"))
		_, _ = w.Write(v0Resp.Bytes())
	}))
	defer httpsTarget.Close()

	httpsSource := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/downgrade-get/info/refs":
			http.Redirect(w, r, httpTarget.URL+"/info/refs", http.StatusFound)
		case "/downgrade-post/info/refs":
			_, _ = w.Write(v2Disc.Bytes())
		case "/downgrade-post/git-upload-pack":
			http.Redirect(w, r, httpTarget.URL+"/git-upload-pack", http.StatusTemporaryRedirect)
		case "/cross-port/info/refs":
			http.Redirect(w, r, httpsTarget.URL+"/info/refs", http.StatusFound)
		case "/same-origin/info/refs":
			http.Redirect(w, r, "/renamed/info/refs?service=git-upload-pack", http.StatusFound)
		case "/renamed/info/refs":
			sameOriginAuth.Store(r.Header.Get("Authorization"))
			_, _ = w.Write(v0Resp.Bytes())
		default:
			http.NotFound(w, r)
		}
	}))
	defer httpsSource.Close()

	pool := x509.NewCertPool()
	pool.AddCert(httpsSource.Certificate())
	pool.AddCert(httpsTarget.Certificate())
	tlsClient := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool}}}
	newRemote := func(c *http.Client) *GitRemote {
		return NewGitRemoteWithCredentials("x-access-token", "secret-token", WithHTTPClient(c))
	}

	refs, err := newRemote(tlsClient).ListRefs(ctx, httpsSource.URL+"/downgrade-get")
	if err != nil || refs["refs/heads/main"] != oid {
		t.Fatalf("path /downgrade-get ListRefs = (%v, %v); want oid %s", refs, err, oid)
	}
	mu.Lock()
	got, seen := httpAuth["/info/refs"]
	mu.Unlock()
	if !seen || got != "" {
		t.Errorf("path /downgrade-get HTTP target saw=%v Authorization=%q; want seen with empty auth", seen, got)
	}

	if _, err := newRemote(tlsClient).ListRefs(ctx, httpsSource.URL+"/downgrade-post"); !errors.Is(err, httpclient.ErrDisallowedRedirect) {
		t.Fatalf("path /downgrade-post ListRefs error = %v; want %v", err, httpclient.ErrDisallowedRedirect)
	}
	mu.Lock()
	_, postSeen := httpAuth["/git-upload-pack"]
	mu.Unlock()
	if postSeen {
		t.Errorf("path /downgrade-post reached downgraded HTTP target; want blocked")
	}
	if tlsClient.Timeout != 0 || tlsClient.CheckRedirect != nil {
		t.Errorf("WithHTTPClient mutated caller client: Timeout=%v CheckRedirect=%v", tlsClient.Timeout, tlsClient.CheckRedirect != nil)
	}

	if refs, err := newRemote(tlsClient).ListRefs(ctx, httpsSource.URL+"/cross-port"); err != nil || refs["refs/heads/main"] != oid {
		t.Fatalf("cross-port ListRefs = (%v, %v); want oid %s", refs, err, oid)
	}
	if got, _ := crossPortAuth.Load().(string); got != "" {
		t.Errorf("cross-port redirect sent Authorization = %q; want empty", got)
	}

	if refs, err := newRemote(tlsClient).ListRefs(ctx, httpsSource.URL+"/same-origin"); err != nil || refs["refs/heads/main"] != oid {
		t.Fatalf("same-origin ListRefs = (%v, %v); want oid %s", refs, err, oid)
	}
	if got, _ := sameOriginAuth.Load().(string); got != wantAuth {
		t.Errorf("same-origin redirect Authorization = %q; want %q", got, wantAuth)
	}

	seenAuth := make(map[string]string)
	redirects := map[string]string{
		"https://git.example.com/sub/info/refs?service=git-upload-pack":       "https://sub.git.example.com/sub/info/refs",
		"https://git.example.com/bounce/info/refs?service=git-upload-pack":    "https://other.example.com/hop",
		"https://other.example.com/hop":                                       "https://git.example.com/bounce-end/info/refs",
		"https://git.example.com/port443/info/refs?service=git-upload-pack":   "https://git.example.com:443/port443-end/info/refs",
		"http://git.example.com/updown/info/refs?service=git-upload-pack":     "https://git.example.com/updown-mid",
		"https://git.example.com/updown-mid":                                  "http://git.example.com/updown-end",
		"https://git.example.com/badscheme/info/refs?service=git-upload-pack": "file:///etc/passwd",
		"https://git.example.com/loop/info/refs?service=git-upload-pack":      "https://git.example.com/loop/info/refs?service=git-upload-pack",
	}
	virtualClient := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		seenAuth[r.URL.String()] = r.Header.Get("Authorization")
		if loc, ok := redirects[r.URL.String()]; ok {
			return &http.Response{StatusCode: http.StatusFound, Header: http.Header{"Location": {loc}}, Body: io.NopCloser(strings.NewReader(""))}, nil
		}
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(bytes.NewReader(v0Resp.Bytes()))}, nil
	})}

	for _, tc := range []struct {
		name      string
		repoURL   string
		checkURLs []string
		wantAuth  string
		wantErr   error
		wantSub   string
	}{
		{name: "subdomain strips auth", repoURL: "https://git.example.com/sub", checkURLs: []string{"https://sub.git.example.com/sub/info/refs"}},
		{name: "bounce strips auth", repoURL: "https://git.example.com/bounce", checkURLs: []string{"https://other.example.com/hop", "https://git.example.com/bounce-end/info/refs"}},
		{name: "default port preserves auth", repoURL: "https://git.example.com/port443", checkURLs: []string{"https://git.example.com:443/port443-end/info/refs"}, wantAuth: wantAuth},
		{name: "http-https-http downgrade strips auth", repoURL: "http://git.example.com/updown", checkURLs: []string{"https://git.example.com/updown-mid", "http://git.example.com/updown-end"}},
		{name: "non-HTTP scheme", repoURL: "https://git.example.com/badscheme", wantErr: httpclient.ErrDisallowedRedirect},
		{name: "redirect loop cap", repoURL: "https://git.example.com/loop", wantSub: "stopped after 10 redirects"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := newRemote(virtualClient).ListRefs(ctx, tc.repoURL)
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

	t.Run("strips proxy auth and cookie on cross-origin and downgrade", func(t *testing.T) {
		for _, tc := range []struct {
			name, target string
			via          []string
			keep         bool
		}{
			{"same-origin", "https://git.example.com:443/b", []string{"https://git.example.com/a"}, true},
			{"downgrade", "http://git.example.com/b", []string{"https://git.example.com/a"}, false},
			{"cross-host", "https://other.example.com/b", []string{"https://git.example.com/a"}, false},
			{"bounce", "https://git.example.com/c", []string{"https://git.example.com/a", "https://other.example.com/b"}, false},
		} {
			req, _ := http.NewRequestWithContext(ctx, http.MethodGet, tc.target, nil)
			req.Header.Set("Authorization", "Bearer tok")
			req.Header.Set("Proxy-Authorization", "Basic p")
			req.Header.Set("Cookie", "sid=1")
			var via []*http.Request
			for _, u := range tc.via {
				v, _ := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
				via = append(via, v)
			}
			if err := httpclient.CheckRedirect(req, via); err != nil {
				t.Fatalf("%s: CheckRedirect error = %v", tc.name, err)
			}
			for _, hdr := range []string{"Authorization", "Proxy-Authorization", "Cookie"} {
				got := req.Header.Get(hdr)
				if tc.keep && got == "" {
					t.Errorf("%s: %s was stripped, want preserved", tc.name, hdr)
				}
				if !tc.keep && got != "" {
					t.Errorf("%s: %s = %q, want empty", tc.name, hdr, got)
				}
			}
		}
	})

	customErr := errors.New("custom redirect refusal")
	customClient := &http.Client{
		Transport:     tlsClient.Transport,
		CheckRedirect: func(*http.Request, []*http.Request) error { return customErr },
	}
	if _, err := newRemote(customClient).ListRefs(ctx, httpsSource.URL+"/same-origin"); !errors.Is(err, customErr) {
		t.Errorf("custom CheckRedirect error = %v; want %v", err, customErr)
	}
}
