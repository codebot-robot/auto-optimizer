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
	"encoding"
	"errors"
	"fmt"
	"net/url"
	"strings"

	"github.com/go-git/go-git/v5/plumbing/transport"
	githttp "github.com/go-git/go-git/v5/plumbing/transport/http"
	"github.com/go-logr/logr"
)

// GitRepo pairs a credential-free git remote URL with optional unexported HTTP
// basic authentication credentials. All formatting, logging, and text encoding
// methods emit only the credential-free URL so secrets cannot leak by default.
type GitRepo struct {
	rawURL   string
	username string
	password string
	hasAuth  bool
}

var (
	_ fmt.Stringer           = GitRepo{}
	_ fmt.GoStringer         = GitRepo{}
	_ encoding.TextMarshaler = GitRepo{}
	_ logr.Marshaler         = GitRepo{}
)

// ParseGitRepo parses rawURL into a GitRepo. For http:// and https:// URLs that
// embed userinfo, ParseGitRepo moves the credentials into unexported fields and
// keeps only the credential-free URL. For non-HTTP remotes such as local paths,
// file://, ssh://, and SCP-style addresses, ParseGitRepo stores the address as
// provided without extracting HTTP basic auth.
func ParseGitRepo(rawURL string) (GitRepo, error) {
	if strings.TrimSpace(rawURL) == "" {
		return GitRepo{}, errors.New("empty git repository URL")
	}
	if isSCPLike(rawURL) {
		return GitRepo{rawURL: rawURL}, nil
	}

	u, err := url.Parse(rawURL)
	if err != nil {
		var urlErr *url.Error
		if errors.As(err, &urlErr) {
			return GitRepo{}, fmt.Errorf("invalid git repository URL: %w", urlErr.Err)
		}
		return GitRepo{}, fmt.Errorf("invalid git repository URL: %w", err)
	}

	if u.Scheme == "http" || u.Scheme == "https" {
		if u.Opaque != "" || u.Host == "" {
			return GitRepo{}, errors.New("invalid git repository URL: missing host")
		}
		var repo GitRepo
		if u.User != nil {
			repo.username = u.User.Username()
			repo.password, _ = u.User.Password()
			repo.hasAuth = repo.username != "" || repo.password != ""
			u.User = nil
		}
		repo.rawURL = u.String()
		return repo, nil
	}

	return GitRepo{rawURL: rawURL}, nil
}

// URL returns the credential-free remote URL.
func (r GitRepo) URL() string {
	return r.rawURL
}

// WithBasicAuth returns a copy of r with explicit HTTP basic auth credentials,
// overriding any credentials parsed from the URL.
func (r GitRepo) WithBasicAuth(username, password string) GitRepo {
	r.username = username
	r.password = password
	r.hasAuth = username != "" || password != ""
	return r
}

// String returns only the credential-free remote URL.
func (r GitRepo) String() string {
	return r.rawURL
}

// GoString returns a Go-syntax representation of r without credentials.
func (r GitRepo) GoString() string {
	return fmt.Sprintf("forge.GitRepo{url:%q}", r.rawURL)
}

// MarshalLog implements logr.Marshaler and returns only the credential-free URL.
func (r GitRepo) MarshalLog() any {
	return r.rawURL
}

// MarshalText implements encoding.TextMarshaler and returns only the
// credential-free URL.
func (r GitRepo) MarshalText() ([]byte, error) {
	return []byte(r.rawURL), nil
}

func (r GitRepo) isHTTP() bool {
	return strings.HasPrefix(r.rawURL, "http://") || strings.HasPrefix(r.rawURL, "https://")
}

func (r GitRepo) basicAuth() (username, password string, ok bool) {
	if !r.hasAuth {
		return "", "", false
	}
	return r.username, r.password, true
}

func (r GitRepo) transportAuth() transport.AuthMethod {
	if !r.hasAuth {
		return nil
	}
	return &githttp.BasicAuth{
		Username: r.username,
		Password: r.password,
	}
}

func isSCPLike(rawURL string) bool {
	if strings.Contains(rawURL, "://") {
		return false
	}
	if strings.IndexFunc(rawURL, func(r rune) bool {
		return r < 0x20 || r == 0x7f
	}) != -1 {
		return false
	}
	at := strings.IndexByte(rawURL, '@')
	colon := strings.IndexByte(rawURL, ':')
	if at <= 0 || colon <= at+1 || colon == len(rawURL)-1 {
		return false
	}
	slash := strings.IndexByte(rawURL, '/')
	return slash == -1 || colon < slash
}
