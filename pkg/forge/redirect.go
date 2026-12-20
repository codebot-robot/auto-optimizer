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
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
)

const maxHTTPRedirects = 10

// ErrDisallowedRedirect indicates that an HTTP redirect targets a scheme other
// than http or https.
var ErrDisallowedRedirect = errors.New("disallowed redirect scheme")

// CheckRedirect validates HTTP redirect chains for forge clients.
// It rejects chains longer than 10 hops and redirects to non-HTTP(S) schemes.
// It strips Authorization, Proxy-Authorization, and Cookie headers whenever a
// redirect changes origin (scheme, host, or effective port) or downgrades from
// HTTPS to HTTP, and keeps those headers stripped on subsequent hops in the
// chain so bounce redirects do not re-attach credentials.
func CheckRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= maxHTTPRedirects {
		return fmt.Errorf("stopped after %d redirects", maxHTTPRedirects)
	}
	if req.URL == nil {
		return ErrDisallowedRedirect
	}
	scheme := strings.ToLower(req.URL.Scheme)
	if scheme != "http" && scheme != "https" {
		return fmt.Errorf("%w %q", ErrDisallowedRedirect, req.URL.Scheme)
	}
	if len(via) == 0 {
		return nil
	}
	originOK := sameOrigin(via[0].URL, req.URL)
	for _, prev := range via {
		if prev.URL != nil && strings.EqualFold(prev.URL.Scheme, "https") && scheme != "https" {
			originOK = false
		}
		if !sameOrigin(via[0].URL, prev.URL) {
			originOK = false
		}
	}
	if !originOK {
		req.Header.Del("Authorization")
		req.Header.Del("Proxy-Authorization")
		req.Header.Del("Cookie")
	}
	return nil
}

func sameOrigin(a, b *url.URL) bool {
	if a == nil || b == nil {
		return false
	}
	schemeA, schemeB := strings.ToLower(a.Scheme), strings.ToLower(b.Scheme)
	if schemeA != schemeB || !strings.EqualFold(a.Hostname(), b.Hostname()) {
		return false
	}
	return effectivePort(schemeA, a.Port()) == effectivePort(schemeB, b.Port())
}

func effectivePort(scheme, port string) string {
	if port != "" {
		return port
	}
	if scheme == "https" {
		return "443"
	}
	if scheme == "http" {
		return "80"
	}
	return ""
}
