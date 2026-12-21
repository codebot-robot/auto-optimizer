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

package session

import (
	"errors"
	"time"

	"github.com/spf13/pflag"
)

// DefaultNamespace names the default Kubernetes namespace for sandbox pods.
const DefaultNamespace = "ao-sandboxes"

// DefaultHomeDir names the default home directory inside a sandbox that
// snapshot and restore operations persist across sandbox restarts.
const DefaultHomeDir = "/home/auto-optimizer"

// SandboxOptions configures the sandbox container environment for CLI and
// server commands.
type SandboxOptions struct {
	// Namespace names the Kubernetes namespace for sandbox pods.
	Namespace string

	// Image overrides the sandbox container image. An empty value lets
	// [SandboxOptions.ResolveImage] fall back to the toolset default or
	// [DefaultImage].
	Image string

	// HomeDir names the home directory inside the sandbox that snapshot and
	// restore operations persist.
	HomeDir string

	// ToolTimeout bounds how long a single tool execution may run before
	// cancellation.
	ToolTimeout time.Duration
}

// InitDefaults populates zero-valued Namespace, HomeDir, and ToolTimeout fields
// with [DefaultNamespace], [DefaultHomeDir], and [DefaultToolTimeout]. It
// leaves Image empty so callers can distinguish an explicit override from a
// fallback. It does nothing when the receiver is nil.
func (o *SandboxOptions) InitDefaults() {
	if o == nil {
		return
	}
	if o.Namespace == "" {
		o.Namespace = DefaultNamespace
	}
	if o.HomeDir == "" {
		o.HomeDir = DefaultHomeDir
	}
	if o.ToolTimeout == 0 {
		o.ToolTimeout = DefaultToolTimeout
	}
}

// AddFlags initializes default values with [SandboxOptions.InitDefaults] and
// registers the --namespace, --image, --homedir, and --tool-timeout flags on
// fs.
func (o *SandboxOptions) AddFlags(fs *pflag.FlagSet) {
	o.InitDefaults()
	fs.StringVar(&o.Namespace, "namespace", o.Namespace, "Kubernetes namespace where sandbox pods are created")
	fs.StringVar(&o.Image, "image", o.Image, "Default sandbox container image (overrides toolset default)")
	fs.StringVar(&o.HomeDir, "homedir", o.HomeDir, "Home directory inside the sandbox persisted via snapshot/restore")
	fs.DurationVar(&o.ToolTimeout, "tool-timeout", o.ToolTimeout, "Maximum duration for a single tool execution")
}

// Validate returns an error when the receiver is nil or HomeDir is empty.
func (o *SandboxOptions) Validate() error {
	if o == nil {
		return errors.New("sandbox options are required")
	}
	if o.HomeDir == "" {
		return errors.New("homedir must not be empty")
	}
	return nil
}

// ResolveImage selects the sandbox container image in precedence order. It
// returns Image when non-empty, then toolsetDefault when non-empty, and
// finally [DefaultImage].
func (o SandboxOptions) ResolveImage(toolsetDefault string) string {
	if o.Image != "" {
		return o.Image
	}
	if toolsetDefault != "" {
		return toolsetDefault
	}
	return DefaultImage
}

// ApplySandbox copies non-zero fields from s onto the receiver. Zero-valued
// fields in s leave the corresponding [RunOptions] fields unchanged.
func (o *RunOptions) ApplySandbox(s SandboxOptions) {
	if s.Namespace != "" {
		o.Namespace = s.Namespace
	}
	if s.HomeDir != "" {
		o.HomeDir = s.HomeDir
	}
	if s.ToolTimeout != 0 {
		o.ToolTimeout = s.ToolTimeout
	}
	if s.Image != "" {
		o.Image = s.Image
	}
}
