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

// Package httpclient provides hardened [http.Client] defaults, redirect
// validation, and bounded response-body readers.
package httpclient

import (
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	// DefaultTimeout is the fallback timeout that [New] and [WithDefaults]
	// apply when callers pass a non-positive timeout.
	DefaultTimeout = 30 * time.Second

	// DefaultMaxResponseBytes is the fallback byte limit that [ReadBody]
	// applies when callers pass a non-positive limit.
	DefaultMaxResponseBytes int64 = 10 << 20

	maxRedirects = 10
)

var (
	// ErrDisallowedRedirect indicates that a redirect targets a non-HTTP(S)
	// scheme or replays a non-GET/HEAD request across origins or on an
	// HTTPS-to-HTTP downgrade.
	ErrDisallowedRedirect = errors.New("disallowed redirect")

	// ErrResponseTooLarge indicates that a response body exceeded the allowed
	// byte limit.
	ErrResponseTooLarge = errors.New("response body exceeded size limit")
)

// New returns a dedicated [http.Client] configured with timeout and
// [CheckRedirect]. When timeout is non-positive, New uses [DefaultTimeout].
func New(timeout time.Duration) *http.Client {
	return WithDefaults(nil, timeout)
}

// WithDefaults returns a shallow copy of client with timeout and
// [CheckRedirect] applied wherever those fields are unset. It never mutates
// client and preserves positive client.Timeout and non-nil
// client.CheckRedirect values. When client is nil, WithDefaults returns a new
// client. When timeout is non-positive, it uses [DefaultTimeout].
func WithDefaults(client *http.Client, timeout time.Duration) *http.Client {
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	if client == nil {
		return &http.Client{Timeout: timeout, CheckRedirect: CheckRedirect}
	}
	cp := *client
	if cp.Timeout <= 0 {
		cp.Timeout = timeout
	}
	if cp.CheckRedirect == nil {
		cp.CheckRedirect = CheckRedirect
	}
	return &cp
}

// ReadBody reads up to maxBytes from r. When maxBytes is non-positive,
// ReadBody uses [DefaultMaxResponseBytes]. If r yields more than maxBytes
// bytes, ReadBody returns an error wrapping [ErrResponseTooLarge].
func ReadBody(r io.Reader, maxBytes int64) ([]byte, error) {
	if maxBytes <= 0 {
		maxBytes = DefaultMaxResponseBytes
	}
	limit := maxBytes + 1
	if maxBytes == math.MaxInt64 {
		limit = math.MaxInt64
	}
	body, err := io.ReadAll(io.LimitReader(r, limit))
	if err != nil {
		return nil, err
	}
	if int64(len(body)) > maxBytes {
		return nil, fmt.Errorf("%w (%d bytes)", ErrResponseTooLarge, maxBytes)
	}
	return body, nil
}

// CheckRedirect validates HTTP redirect chains. It rejects chains of 10 or
// more redirects and rejects targets whose scheme is not http or https. When
// any hop changes scheme, host, or effective port or downgrades from HTTPS to
// HTTP, it rejects non-GET/HEAD requests with [ErrDisallowedRedirect] to
// prevent request-body replay and strips Authorization, Proxy-Authorization,
// and Cookie headers from GET and HEAD requests. It keeps those headers
// stripped on later hops so bounce redirects cannot re-attach them.
func CheckRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= maxRedirects {
		return fmt.Errorf("stopped after %d redirects", maxRedirects)
	}
	if req == nil || req.URL == nil {
		return ErrDisallowedRedirect
	}
	scheme := strings.ToLower(req.URL.Scheme)
	if scheme != "http" && scheme != "https" {
		return fmt.Errorf("%w: scheme %q", ErrDisallowedRedirect, req.URL.Scheme)
	}
	if len(via) == 0 {
		return nil
	}
	var origin *url.URL
	if via[0] != nil {
		origin = via[0].URL
	}
	originOK := sameOrigin(origin, req.URL)
	for _, prev := range via {
		if prev == nil || !sameOrigin(origin, prev.URL) || (strings.EqualFold(prev.URL.Scheme, "https") && scheme != "https") {
			originOK = false
			break
		}
	}
	if !originOK {
		if req.Method != "" && req.Method != http.MethodGet && req.Method != http.MethodHead {
			return fmt.Errorf("%w: %s across origin or downgrade", ErrDisallowedRedirect, req.Method)
		}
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
