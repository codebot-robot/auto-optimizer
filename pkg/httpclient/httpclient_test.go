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

func TestCheckRedirect(t *testing.T) {
	seen := make(map[string]http.Header)
	redirects := map[string]string{
		"https://example.com/same":       "https://EXAMPLE.COM:443/same-end",
		"http://example.com:80/same":     "http://example.com/same-http-end",
		"https://example.com/sub":        "https://sub.example.com/sub-end",
		"https://example.com/port":       "https://example.com:8443/port-end",
		"https://example.com/down":       "http://example.com/down-end",
		"http://example.com/up":          "https://example.com/up-end",
		"https://example.com/bounce":     "https://other.example.com/mid",
		"https://other.example.com/mid":  "https://example.com/bounce-end",
		"http://example.com/updown":      "https://example.com/updown-mid",
		"https://example.com/updown-mid": "http://example.com/updown-end",
		"https://example.com/bad":        "file:///etc/passwd",
		"https://example.com/ftp":        "ftp://example.com/x",
		"https://example.com/loop":       "https://example.com/loop",
	}
	client := WithDefaults(&http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		seen[r.URL.String()] = r.Header.Clone()
		if loc, ok := redirects[r.URL.String()]; ok {
			return &http.Response{StatusCode: http.StatusFound, Header: http.Header{"Location": {loc}}, Body: io.NopCloser(strings.NewReader(""))}, nil
		}
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("ok"))}, nil
	})}, 0)

	do := func(u string) error {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, u, nil)
		if err != nil {
			t.Fatalf("NewRequest(%q): %v", u, err)
		}
		req.Header.Set("Authorization", "Bearer tok")
		req.Header.Set("Proxy-Authorization", "Basic p")
		req.Header.Set("Cookie", "sid=1")
		resp, err := client.Do(req)
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}
		return err
	}

	for _, tc := range []struct {
		start string
		check []string
		keep  bool
	}{
		{"https://example.com/same", []string{"https://EXAMPLE.COM:443/same-end"}, true},
		{"http://example.com:80/same", []string{"http://example.com/same-http-end"}, true},
		{"https://example.com/sub", []string{"https://sub.example.com/sub-end"}, false},
		{"https://example.com/port", []string{"https://example.com:8443/port-end"}, false},
		{"https://example.com/down", []string{"http://example.com/down-end"}, false},
		{"http://example.com/up", []string{"https://example.com/up-end"}, false},
		{"https://example.com/bounce", []string{"https://other.example.com/mid", "https://example.com/bounce-end"}, false},
		{"http://example.com/updown", []string{"https://example.com/updown-mid", "http://example.com/updown-end"}, false},
	} {
		if err := do(tc.start); err != nil {
			t.Fatalf("Do(%q) error = %v", tc.start, err)
		}
		for _, u := range tc.check {
			hdrs, ok := seen[u]
			if !ok {
				t.Fatalf("missing hop %s for %s", u, tc.start)
			}
			for _, h := range []string{"Authorization", "Proxy-Authorization", "Cookie"} {
				if got := hdrs.Get(h); tc.keep && got == "" {
					t.Errorf("%s -> %s: %s stripped; want preserved", tc.start, u, h)
				} else if !tc.keep && got != "" {
					t.Errorf("%s -> %s: %s = %q; want stripped", tc.start, u, h, got)
				}
			}
		}
	}

	for _, u := range []string{"https://example.com/bad", "https://example.com/ftp"} {
		if err := do(u); !errors.Is(err, ErrDisallowedRedirect) {
			t.Errorf("Do(%q) = %v; want %v", u, err, ErrDisallowedRedirect)
		}
	}
	if err := CheckRedirect(&http.Request{}, nil); !errors.Is(err, ErrDisallowedRedirect) {
		t.Errorf("CheckRedirect(nil URL) = %v; want %v", err, ErrDisallowedRedirect)
	}
	if err := do("https://example.com/loop"); err == nil || !strings.Contains(err.Error(), "stopped after 10 redirects") {
		t.Errorf("Do(loop) = %v; want hop limit error", err)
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
