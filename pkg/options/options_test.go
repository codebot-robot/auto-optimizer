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

package options

import (
	"flag"
	"io"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
)

type testOptions struct {
	FromDefault string
	FromMap     string
	FromEnv     string
	FromFlag    string
	Timeout     time.Duration
}

func (o *testOptions) InitDefaults() {
	o.FromDefault = "default"
	o.FromMap = "default"
	o.FromEnv = "default"
	o.FromFlag = "default"
	o.Timeout = 10 * time.Second
}

func mapEnvLookup(values map[string]string) func(string) (string, bool) {
	return func(key string) (string, bool) {
		v, ok := values[key]
		return v, ok
	}
}

func TestPrecedence(t *testing.T) {
	fs := flag.NewFlagSet("test", flag.ContinueOnError)
	fs.SetOutput(io.Discard)

	var got testOptions
	err := Parse(
		fs,
		[]string{"--from-flag=flag", "--timeout=45s"},
		&got,
		WithMap(map[string]string{
			"fromMap":  "map",
			"fromEnv":  "map",
			"fromFlag": "map",
			"timeout":  "20s",
		}),
		WithLookupEnv(mapEnvLookup(map[string]string{
			"AO_FROM_ENV":  "env",
			"AO_FROM_FLAG": "env",
			"AO_TIMEOUT":   "30s",
		})),
	)
	if err != nil {
		t.Fatalf("Parse failed: %v", err)
	}

	want := testOptions{
		FromDefault: "default",
		FromMap:     "map",
		FromEnv:     "env",
		FromFlag:    "flag",
		Timeout:     45 * time.Second,
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("Parse mismatch (-want +got):\n%s", diff)
	}

	// Re-resolve with an updated map while keeping explicit flags from fs.
	err = Resolve(
		&got,
		WithFlagSet(fs),
		WithMap(map[string]string{
			"fromMap":  "map-updated",
			"fromEnv":  "map-updated",
			"fromFlag": "map-updated",
		}),
		WithLookupEnv(mapEnvLookup(map[string]string{
			"AO_FROM_ENV":  "env",
			"AO_FROM_FLAG": "env",
		})),
	)
	if err != nil {
		t.Fatalf("Resolve failed: %v", err)
	}
	want.FromMap = "map-updated"
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("Resolve mismatch (-want +got):\n%s", diff)
	}
}

func TestEnvPrefixAndWithoutEnv(t *testing.T) {
	t.Run("default AO_ prefix", func(t *testing.T) {
		var got testOptions
		err := Resolve(&got, WithLookupEnv(mapEnvLookup(map[string]string{
			"AO_FROM_ENV": "from-ao-prefix",
		})))
		if err != nil {
			t.Fatalf("Resolve failed: %v", err)
		}
		if got.FromEnv != "from-ao-prefix" {
			t.Errorf("FromEnv = %q, want %q", got.FromEnv, "from-ao-prefix")
		}
	})

	t.Run("WithEnvPrefix override", func(t *testing.T) {
		var got testOptions
		err := Resolve(
			&got,
			WithEnvPrefix("CUSTOM_"),
			WithLookupEnv(mapEnvLookup(map[string]string{
				"AO_FROM_ENV":     "ignored-default",
				"CUSTOM_FROM_ENV": "from-custom-prefix",
			})),
		)
		if err != nil {
			t.Fatalf("Resolve failed: %v", err)
		}
		if got.FromEnv != "from-custom-prefix" {
			t.Errorf("FromEnv = %q, want %q", got.FromEnv, "from-custom-prefix")
		}
	})

	t.Run("WithoutEnv disables env loading", func(t *testing.T) {
		var got testOptions
		err := Resolve(
			&got,
			WithoutEnv(),
			WithMap(map[string]string{"fromMap": "from-map"}),
			WithLookupEnv(mapEnvLookup(map[string]string{
				"AO_FROM_ENV": "ignored-env",
				"AO_FROM_MAP": "ignored-env",
			})),
		)
		if err != nil {
			t.Fatalf("Resolve failed: %v", err)
		}
		if got.FromEnv != "default" {
			t.Errorf("FromEnv = %q, want %q", got.FromEnv, "default")
		}
		if got.FromMap != "from-map" {
			t.Errorf("FromMap = %q, want %q", got.FromMap, "from-map")
		}
	})
}

func TestUnknownMapKeys(t *testing.T) {
	var target testOptions
	unknown, err := UnknownMapKeys(&target, map[string]string{
		"fromMap":  "ok",
		"zetaKey":  "bad",
		"alphaKey": "bad",
		"timeout":  "5s",
	})
	if err != nil {
		t.Fatalf("UnknownMapKeys failed: %v", err)
	}
	if diff := cmp.Diff([]string{"alphaKey", "zetaKey"}, unknown); diff != "" {
		t.Errorf("UnknownMapKeys mismatch (-want +got):\n%s", diff)
	}
}
