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
	"context"
	"errors"
	"fmt"
	"net/mail"

	"github.com/spf13/pflag"

	"github.com/gke-labs/auto-optimizer/pkg/tools"
)

// DefaultGitAuthor is the default RFC 5322 author identity that [GitOptions]
// configures as git user.name and user.email in each run's sandbox.
const DefaultGitAuthor = "auto-optimizer <auto-optimizer@users.noreply.github.com>"

// GitOptions configures git identity settings for sandbox repositories.
type GitOptions struct {
	// Author is the RFC 5322 identity that [Sandbox.ConfigureGitIdentity]
	// writes to git user.name and user.email in each run's sandbox.
	// Call [GitOptions.InitDefaults] to fall back to [DefaultGitAuthor].
	Author string
}

// InitDefaults populates an empty [GitOptions.Author] with [DefaultGitAuthor].
// It is a no-op when o is nil.
func (o *GitOptions) InitDefaults() {
	if o == nil {
		return
	}
	if o.Author == "" {
		o.Author = DefaultGitAuthor
	}
}

// AddFlags calls [GitOptions.InitDefaults] and binds the --git-author flag on
// fs.
func (o *GitOptions) AddFlags(fs *pflag.FlagSet) {
	o.InitDefaults()
	fs.StringVar(&o.Author, "git-author", o.Author, "Identity configured as git user.name and user.email in each run's sandbox, as `Name <email>`")
}

// Validate checks that o is non-nil and that [GitOptions.Author] parses as a
// valid RFC 5322 address with [mail.ParseAddress].
func (o *GitOptions) Validate() error {
	if o == nil {
		return errors.New("git options are required")
	}
	if _, err := mail.ParseAddress(o.Author); err != nil {
		return fmt.Errorf("invalid author %q: %w", o.Author, err)
	}
	return nil
}

// ConfigureGitIdentity sets git user.name and user.email in repoDir inside s
// from the RFC 5322 author string.
// When author omits a display name, it uses the email address for user.name.
// When repoDir is empty, it defaults to /workspace/repo.
func (s *Sandbox) ConfigureGitIdentity(ctx context.Context, repoDir, author string) error {
	addr, err := mail.ParseAddress(author)
	if err != nil {
		return fmt.Errorf("invalid author %q: %w", author, err)
	}
	name := addr.Name
	if name == "" {
		name = addr.Address
	}

	if repoDir == "" {
		repoDir = "/workspace/repo"
	}

	for _, cfg := range [][2]string{
		{"user.name", name},
		{"user.email", addr.Address},
	} {
		res, err := s.ExecCommand(ctx, tools.ExecCommandOptions{
			Command: []string{"git", "-C", repoDir, "config", cfg[0], cfg[1]},
		})
		if err != nil {
			return fmt.Errorf("git config %s: %w", cfg[0], err)
		}
		if res.ExitCode != 0 {
			return fmt.Errorf("git config %s failed with exit code %d: %s", cfg[0], res.ExitCode, res.Stderr)
		}
	}

	return nil
}
