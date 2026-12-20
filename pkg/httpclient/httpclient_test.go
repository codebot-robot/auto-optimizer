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

package httpclient

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/iotest"
	"time"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestNewAndWithDefaults(t *testing.T) {
	if c := New(0); c == http.DefaultClient || c.Timeout != DefaultTimeout || c.CheckRedirect == nil {
		t.Fatalf("New(0) = %+v; want dedicated client with DefaultTimeout and CheckRedirect", c)
	}
	if c := New(5 * time.Second); c.Timeout != 5*time.Second || c.CheckRedirect == nil {
		t.Fatalf("New(5s) = %+v; want 5s timeout and CheckRedirect", c)
	}
	if c := WithDefaults(nil, 2*time.Minute); c.Timeout != 2*time.Minute || c.CheckRedirect == nil {
		t.Fatalf("WithDefaults(nil, 2m) = %+v; want 2m timeout and CheckRedirect", c)
	}

	caller := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) { return nil, nil })}
	hardened := WithDefaults(caller, 0)
	if hardened == caller || hardened.Timeout != DefaultTimeout || hardened.CheckRedirect == nil || hardened.Transport == nil {
		t.Fatalf("WithDefaults(caller, 0) = %+v; want shallow copy with defaults", hardened)
	}
	if caller.Timeout != 0 || caller.CheckRedirect != nil {
		t.Fatalf("WithDefaults mutated caller: Timeout=%v CheckRedirect=%v", caller.Timeout, caller.CheckRedirect != nil)
	}

	customErr := errors.New("custom redirect")
	custom := &http.Client{
		Timeout:       7 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return customErr },
	}
	got := WithDefaults(custom, 99*time.Second)
	if got == custom || got.Timeout != 7*time.Second {
		t.Fatalf("WithDefaults(custom) = %+v; want shallow copy preserving 7s timeout", got)
	}
	if err := got.CheckRedirect(nil, nil); !errors.Is(err, customErr) {
		t.Fatalf("preserved CheckRedirect error = %v; want %v", err, customErr)
	}
}

type redirectHop struct {
	status int
	loc    string
}

type seenRequest struct {
	headers http.Header
	body    string
}

func newRedirectHarness(t *testing.T, routes map[string]redirectHop) (func(method, rawURL, body string) error, map[string]seenRequest) {
	t.Helper()
	seen := make(map[string]seenRequest)
	client := WithDefaults(&http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		var bodyBytes []byte
		if r.Body != nil {
			var err error
			bodyBytes, err = io.ReadAll(r.Body)
			if err != nil {
				return nil, err
			}
		}
		seen[r.URL.String()] = seenRequest{headers: r.Header.Clone(), body: string(bodyBytes)}
		if hop, ok := routes[r.URL.String()]; ok {
			return &http.Response{StatusCode: hop.status, Header: http.Header{"Location": {hop.loc}}, Body: io.NopCloser(strings.NewReader(""))}, nil
		}
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("ok"))}, nil
	})}, 0)

	do := func(method, rawURL, body string) error {
		var r io.Reader
		if body != "" {
			r = bytes.NewReader([]byte(body))
		}
		req, err := http.NewRequestWithContext(t.Context(), method, rawURL, r)
		if err != nil {
			t.Fatalf("NewRequest(%s, %q): %v", method, rawURL, err)
		}
		req.Header.Set("Authorization", "Bearer tok")
		req.Header.Set("Proxy-Authorization", "Basic p")
		req.Header.Set("Cookie", "sid=1")
		resp, err := client.Do(req)
		if resp != nil && resp.Body != nil {
			if closeErr := resp.Body.Close(); closeErr != nil {
				t.Errorf("close body for %s: %v", rawURL, closeErr)
			}
		}
		return err
	}
	return do, seen
}

func TestCheckRedirect_Headers(t *testing.T) {
	do, seen := newRedirectHarness(t, map[string]redirectHop{
		"https://example.com/same":       {http.StatusFound, "https://EXAMPLE.COM:443/same-end"},
		"http://example.com:80/same":     {http.StatusFound, "http://example.com/same-http-end"},
		"https://[::1]/same":             {http.StatusFound, "https://[::1]:443/same-end"},
		"https://[::1]/port":             {http.StatusFound, "https://[::1]:8443/port-end"},
		"https://example.com/sub":        {http.StatusFound, "https://sub.example.com/sub-end"},
		"https://example.com/port":       {http.StatusFound, "https://example.com:8443/port-end"},
		"https://example.com/down":       {http.StatusFound, "http://example.com/down-end"},
		"http://example.com/up":          {http.StatusFound, "https://example.com/up-end"},
		"https://example.com/bounce":     {http.StatusFound, "https://other.example.com/mid"},
		"https://other.example.com/mid":  {http.StatusFound, "https://example.com/bounce-end"},
		"http://example.com/updown":      {http.StatusFound, "https://example.com/updown-mid"},
		"https://example.com/updown-mid": {http.StatusFound, "http://example.com/updown-end"},
		"https://example.com/downup":     {http.StatusFound, "http://example.com/downup-mid"},
		"http://example.com/downup-mid":  {http.StatusFound, "https://example.com/downup-end"},
	})

	for _, tc := range []struct {
		start string
		check []string
		keep  bool
	}{
		{"https://example.com/same", []string{"https://EXAMPLE.COM:443/same-end"}, true},
		{"http://example.com:80/same", []string{"http://example.com/same-http-end"}, true},
		{"https://[::1]/same", []string{"https://[::1]:443/same-end"}, true},
		{"https://[::1]/port", []string{"https://[::1]:8443/port-end"}, false},
		{"https://example.com/sub", []string{"https://sub.example.com/sub-end"}, false},
		{"https://example.com/port", []string{"https://example.com:8443/port-end"}, false},
		{"https://example.com/down", []string{"http://example.com/down-end"}, false},
		{"http://example.com/up", []string{"https://example.com/up-end"}, false},
		{"https://example.com/bounce", []string{"https://other.example.com/mid", "https://example.com/bounce-end"}, false},
		{"http://example.com/updown", []string{"https://example.com/updown-mid", "http://example.com/updown-end"}, false},
		{"https://example.com/downup", []string{"http://example.com/downup-mid", "https://example.com/downup-end"}, false},
	} {
		if err := do(http.MethodGet, tc.start, ""); err != nil {
			t.Fatalf("Do(%q) error = %v", tc.start, err)
		}
		for _, u := range tc.check {
			gotReq, ok := seen[u]
			if !ok {
				t.Fatalf("missing hop %s for %s", u, tc.start)
			}
			for _, h := range []string{"Authorization", "Proxy-Authorization", "Cookie"} {
				if got := gotReq.headers.Get(h); tc.keep && got == "" {
					t.Errorf("%s -> %s: %s stripped; want preserved", tc.start, u, h)
				} else if !tc.keep && got != "" {
					t.Errorf("%s -> %s: %s = %q; want stripped", tc.start, u, h, got)
				}
			}
		}
	}
}

func TestCheckRedirect_Validation(t *testing.T) {
	do, seen := newRedirectHarness(t, map[string]redirectHop{
		"https://example.com/bad":         {http.StatusFound, "file:///etc/passwd"},
		"https://example.com/ftp":         {http.StatusFound, "ftp://example.com/x"},
		"https://example.com/loop":        {http.StatusFound, "https://example.com/loop"},
		"https://example.com/post-same":   {http.StatusTemporaryRedirect, "https://example.com:443/post-same-end"},
		"https://example.com/post-307":    {http.StatusTemporaryRedirect, "https://other.example.com/post-307-end"},
		"https://example.com/post-308":    {http.StatusPermanentRedirect, "https://other.example.com/post-308-end"},
		"https://example.com/post-down-7": {http.StatusTemporaryRedirect, "http://example.com/post-down-7-end"},
		"https://example.com/post-down-8": {http.StatusPermanentRedirect, "http://example.com/post-down-8-end"},
		"https://example.com/post-302":    {http.StatusFound, "https://other.example.com/post-302-end"},
	})

	for _, u := range []string{"https://example.com/bad", "https://example.com/ftp"} {
		if err := do(http.MethodGet, u, ""); !errors.Is(err, ErrDisallowedRedirect) {
			t.Errorf("GET %q = %v; want %v", u, err, ErrDisallowedRedirect)
		}
	}
	if err := CheckRedirect(&http.Request{}, nil); !errors.Is(err, ErrDisallowedRedirect) {
		t.Errorf("CheckRedirect(nil URL) = %v; want %v", err, ErrDisallowedRedirect)
	}
	if err := do(http.MethodGet, "https://example.com/loop", ""); err == nil || !strings.Contains(err.Error(), "stopped after 10 redirects") {
		t.Errorf("GET loop = %v; want hop limit error", err)
	}

	if err := do(http.MethodPost, "https://example.com/post-same", "secret-body"); err != nil {
		t.Fatalf("same-origin POST 307 error = %v", err)
	}
	if got := seen["https://example.com:443/post-same-end"]; got.body != "secret-body" || got.headers.Get("Authorization") != "Bearer tok" {
		t.Errorf("same-origin POST 307 = %+v; want preserved body and auth", got)
	}

	for _, tc := range []struct{ start, target string }{
		{"https://example.com/post-307", "https://other.example.com/post-307-end"},
		{"https://example.com/post-308", "https://other.example.com/post-308-end"},
		{"https://example.com/post-down-7", "http://example.com/post-down-7-end"},
		{"https://example.com/post-down-8", "http://example.com/post-down-8-end"},
	} {
		if err := do(http.MethodPost, tc.start, "secret-body"); !errors.Is(err, ErrDisallowedRedirect) {
			t.Errorf("POST %q = %v; want %v", tc.start, err, ErrDisallowedRedirect)
		}
		if _, hit := seen[tc.target]; hit {
			t.Errorf("POST %q reached disallowed target %s", tc.start, tc.target)
		}
	}

	if err := do(http.MethodPost, "https://example.com/post-302", "secret-body"); err != nil {
		t.Fatalf("cross-origin POST 302 error = %v", err)
	}
	if got := seen["https://other.example.com/post-302-end"]; got.body != "" || got.headers.Get("Authorization") != "" {
		t.Errorf("cross-origin POST 302 = %+v; want empty body and stripped auth", got)
	}
}

func TestReadBody(t *testing.T) {
	if got, err := ReadBody(strings.NewReader("hello"), 5); err != nil || string(got) != "hello" {
		t.Fatalf("ReadBody exact limit = (%q, %v); want (%q, nil)", got, err, "hello")
	}
	if got, err := ReadBody(strings.NewReader("hi"), 0); err != nil || string(got) != "hi" {
		t.Fatalf("ReadBody default limit = (%q, %v); want (%q, nil)", got, err, "hi")
	}
	if _, err := ReadBody(bytes.NewReader(bytes.Repeat([]byte("a"), 6)), 5); !errors.Is(err, ErrResponseTooLarge) {
		t.Fatalf("ReadBody oversized = %v; want %v", err, ErrResponseTooLarge)
	}
	readErr := errors.New("read failed")
	if _, err := ReadBody(iotest.ErrReader(readErr), 5); !errors.Is(err, readErr) || errors.Is(err, ErrResponseTooLarge) {
		t.Fatalf("ReadBody read error = %v; want %v without ErrResponseTooLarge", err, readErr)
	}
}
