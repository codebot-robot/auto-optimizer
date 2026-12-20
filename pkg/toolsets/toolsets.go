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

// Package toolsets defines pluggable agent toolsets for sandboxed sessions.
// Each [Toolset] bundles a system prompt, a set of LLM-callable tools, and a
// default sandbox container image. Callers select a toolset by name through
// [Get] so sessions can switch tool surfaces without changing the agent loop.
//
// This package originates from
// kubernetes-sigs/agent-sandbox/examples/sandboxed-tools at commit
// f83f2d87c1aeeb90407d8cfe9a0c1fad74044304.
package toolsets

import (
	"fmt"
	"strings"

	"github.com/gke-labs/auto-optimizer/pkg/tools"
	"github.com/gke-labs/auto-optimizer/pkg/toolsets/basic"
	"github.com/gke-labs/auto-optimizer/pkg/toolsets/geminicli"
)

// Toolset defines the system prompt, tools, and default sandbox image for an
// agent profile.
type Toolset interface {
	// Name returns the unique identifier that callers pass to [Get] to select
	// this toolset.
	Name() string

	// SystemPrompt returns the initial system prompt that seeds each new
	// session.
	SystemPrompt() string

	// RegisterTools adds the tools in this toolset to registry so the session
	// harness can expose them to the model.
	RegisterTools(registry *tools.Registry)

	// DefaultImage returns the default sandbox container image for this
	// toolset. It returns an empty string when any default sandbox image
	// satisfies the toolset.
	DefaultImage() string
}

// Get returns a new [Toolset] matching name. An empty name selects the default
// [basic.Toolset]. Get accepts "basic" for [basic.Toolset] and "geminicli" for
// [geminicli.Toolset]. It returns an error listing the names from [Names] when
// name is unknown.
func Get(name string) (Toolset, error) {
	switch name {
	case "", "basic":
		return basic.New(), nil
	case "geminicli":
		return geminicli.New(), nil
	default:
		return nil, fmt.Errorf("unknown toolset %q (available: %s)", name, strings.Join(Names(), ", "))
	}
}

// Names returns a new slice containing the canonical toolset names. It
// excludes the empty-string default alias that [Get] also accepts. Callers use
// this list to build CLI flag help text and error messages.
func Names() []string {
	return []string{"basic", "geminicli"}
}
